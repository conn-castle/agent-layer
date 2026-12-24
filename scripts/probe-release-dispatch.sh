#!/usr/bin/env bash
# Run parallel live Agent Dispatch compatibility probes (host fresh start +
# continue, then isolated start and supported continue/fork) for every locally
# enabled, available provider using a scratch candidate build, then restore
# normal local projections and print structured evidence.
set -euo pipefail

die() {
  echo "ERROR: $*" >&2
  exit 1
}

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
cd "${root_dir}"

command -v python3 >/dev/null 2>&1 || die "python3 is required"
command -v make >/dev/null 2>&1 || die "make is required"

probe_bin_dir="$(mktemp -d "${TMPDIR:-/tmp}/al-release-probe.XXXXXX")" || exit 1
work_dir="$(mktemp -d "${TMPDIR:-/tmp}/al-release-probe-work.XXXXXX")" || {
  rm -rf -- "${probe_bin_dir}"
  exit 1
}

echo "Building scratch release probe executable in ${probe_bin_dir}..."
if ! make al-dev-build AL_DEV_BIN_DIR="${probe_bin_dir}"; then
  echo "Build failed; scratch directory retained: ${probe_bin_dir}" >&2
  rm -rf -- "${work_dir}"
  exit 1
fi

probe_bin="${probe_bin_dir}/al"
if command -v sha256sum >/dev/null 2>&1; then
  probe_sha="$(sha256sum "${probe_bin}" | awk '{print $1}')"
elif command -v shasum >/dev/null 2>&1; then
  probe_sha="$(shasum -a 256 "${probe_bin}" | awk '{print $1}')"
else
  probe_sha="unavailable"
fi

echo "Release probe executable: ${probe_bin} (sha256: ${probe_sha})"
echo "Checkout commit: $(git rev-parse HEAD)"

# Record installed provider CLI versions.
versions_file="${work_dir}/versions.txt"
: > "${versions_file}"
for cli in claude codex agy grok muse; do
  if command -v "${cli}" >/dev/null 2>&1; then
    ver="$("${cli}" --version 2>&1 | head -n 1 || true)"
  else
    ver="not installed"
  fi
  printf '%s: %s\n' "${cli}" "${ver}" >> "${versions_file}"
done

# Isolated continue and fork must repeat this word from the isolated start.
code_word="kestrel-${RANDOM}"

probe_status=0
(
  unset AL_RUN_DIR AL_RUN_ID AL_DISPATCH_CALLER_AGENT AL_DISPATCH_ACTIVE AL_DISPATCH_MAX_DEPTH AL_SHIM_ACTIVE
  unset AL_INSTALLED_EXECUTABLE
  unset CODEX_HOME CLAUDE_CONFIG_DIR AGY_CLI_DISABLE_AUTO_UPDATE GROK_HOME
  export PATH="${probe_bin_dir}:${PATH}"
  export AL_DEV_BYPASS_VERSION_DISPATCH=1
  export AL_DEV_EXECUTABLE="${probe_bin}"
  export AL_DEV_SOURCE_ROOT="${root_dir}"

  options="$(al dispatch options)" || exit 20
  printf '%s\n' "${options}" > "${work_dir}/options.json"

  isolated_reason=""
  isolated_reason="$(python3 -c 'import json, sys
iso = (json.load(sys.stdin).get("sandboxes") or {}).get("isolated") or {}
if iso.get("supported") is True:
    sys.exit(0)
print(iso.get("reason") or "isolated sandbox unavailable")
sys.exit(1)' < "${work_dir}/options.json")" || {
    echo "ERROR: isolated sandbox is unavailable: ${isolated_reason}" >&2
    exit 2
  }

  if [[ -n "${AL_ISOLATED_BRIDGE_BIN:-}" ]]; then
    if [[ ! -f "${AL_ISOLATED_BRIDGE_BIN}" || ! -x "${AL_ISOLATED_BRIDGE_BIN}" ]]; then
      echo "ERROR: AL_ISOLATED_BRIDGE_BIN=${AL_ISOLATED_BRIDGE_BIN} must name an executable regular file" >&2
      exit 2
    fi
  else
    host_goos="$(go env GOOS)" || exit 2
    host_goarch="$(go env GOARCH)" || exit 2
    docker_arch_raw="$(docker info --format '{{.Architecture}}')" || exit 2
    case "${docker_arch_raw}" in
      x86_64|amd64) docker_arch="amd64" ;;
      aarch64|arm64) docker_arch="arm64" ;;
      *)
        echo "ERROR: unsupported Docker daemon architecture: ${docker_arch_raw}" >&2
        exit 2
        ;;
    esac
    if [[ "${host_goos}" != "linux" || "${host_goarch}" != "${docker_arch}" ]]; then
      bridge_bin="${probe_bin_dir}/al-bridge-linux-${docker_arch}"
      echo "Building scratch linux/${docker_arch} isolated bridge in ${bridge_bin}..."
      CGO_ENABLED=0 GOOS=linux GOARCH="${docker_arch}" go build -o "${bridge_bin}" ./cmd/al || exit 2
      export AL_ISOLATED_BRIDGE_BIN="${bridge_bin}"
    fi
  fi

  providers=()
  while IFS= read -r provider; do
    [[ -n "${provider}" ]] && providers+=("${provider}")
  done < <(python3 -c 'import json, sys
for agent in json.load(sys.stdin)["agents"]:
    if agent["available"]:
        print(agent["agent"])' < "${work_dir}/options.json")

  if [[ "${#providers[@]}" -eq 0 ]]; then
    echo "No available providers to probe; retain scratch until projections are restored." >&2
    exit 20
  fi

  # 0 = completed, 10 = confirmed provider failure, 20 = unsafe to proceed.
  wait_for_termination() {
    local handle="$1" out_file="$2" result
    result="$(al dispatch wait "${handle}" --condition termination_confirmed)" || return 20
    printf '%s\n' "${result}" > "${out_file}"
    python3 -c 'import json, sys
result = json.load(sys.stdin)
confirmed = result.get("condition_met") is True and result.get("termination_confirmed") is True
state = result.get("state")
sys.exit(0 if confirmed and state == "completed" else 10 if confirmed and state in ("failed", "cancelled", "interrupted") else 20)' < "${out_file}"
  }

  launched_handle() {
    python3 -c 'import json, sys
handle = json.load(sys.stdin)["handle"]
if not isinstance(handle, str) or not handle:
    raise ValueError("missing dispatch handle")
print(handle)' < "$1"
  }

  # Isolated start, then continue and fork where options.json reports support.
  probe_isolated() {
    local provider="$1" pdir="$2" step launched handle parent=""
    for step in start continue fork; do
      if [[ "${step}" == start ]]; then
        set -- start --agent "${provider}" --prompt "This is an Agent Layer release check that you remember earlier messages in this conversation. The code word is ${code_word}, and my next message will ask you for it. For now, reply with exactly release-probe-isolated. Do not use tools or modify files."
      else
        local sup_rc=0
        python3 -c 'import json, sys
agent = next(a for a in json.load(sys.stdin)["agents"] if a["agent"] == sys.argv[1])
sup = agent["isolated"][sys.argv[2]]["supported"]
if not isinstance(sup, bool):
    raise ValueError("non-boolean isolated capability")
sys.exit(0 if sup else 10)' "${provider}" "${step}" < "${work_dir}/options.json" || sup_rc=$?
        if [[ "${sup_rc}" -eq 10 ]]; then
          continue
        elif [[ "${sup_rc}" -ne 0 ]]; then
          return 20
        fi
        set -- "${step}" "${parent}" --prompt 'Reply with exactly the code word from my first message. Do not use tools or modify files.'
      fi
      launched="$(al dispatch "$@" --sandbox isolated)" || return 20
      printf '%s\n' "${launched}" > "${pdir}/isolated-${step}.json"
      handle="$(launched_handle "${pdir}/isolated-${step}.json")" || return 20
      parent="${parent:-${handle}}"
      wait_for_termination "${handle}" "${pdir}/wait-isolated-${step}.json" || return "$?"
    done
  }

  probe_provider() {
    local provider="$1"
    local pdir="${work_dir}/provider-${provider}"
    mkdir -p "${pdir}"

    local started handle status
    started="$(al dispatch start --agent "${provider}" --prompt 'Reply with exactly release-probe-fresh. Do not use tools or modify files.')" || return 20
    printf '%s\n' "${started}" > "${pdir}/start.json"

    handle="$(launched_handle "${pdir}/start.json")" || return 20

    status=0
    wait_for_termination "${handle}" "${pdir}/wait-fresh.json" || status=$?
    if [[ "${status}" -ne 0 ]]; then
      printf '%s\n' "${status}" > "${pdir}/status"
      return "${status}"
    fi

    local continued
    continued="$(al dispatch continue "${handle}" --prompt 'Reply with exactly release-probe-continue. Do not use tools or modify files.')" || return 20
    printf '%s\n' "${continued}" > "${pdir}/continue.json"

    status=0
    wait_for_termination "${handle}" "${pdir}/wait-continue.json" || status=$?
    if [[ "${status}" -eq 0 ]]; then
      probe_isolated "${provider}" "${pdir}" || status=$?
    fi
    printf '%s\n' "${status}" > "${pdir}/status"
    return "${status}"
  }

  echo "Probing ${#providers[@]} enabled providers in parallel (host, then isolated): ${providers[*]}"
  pids=()
  for provider in "${providers[@]}"; do
    probe_provider "${provider}" > "${work_dir}/provider-${provider}.log" 2>&1 &
    pids+=("$!")
  done

  probe_failed=0
  unsafe_failure=0
  for i in "${!pids[@]}"; do
    p_rc=0
    wait "${pids[$i]}" || p_rc=$?
    provider="${providers[$i]}"
    case "${p_rc}" in
      0)
        echo "  [OK] ${provider}: host and isolated probes completed with termination confirmed"
        ;;
      10)
        echo "  [FAILED] ${provider}: confirmed provider failure" >&2
        probe_failed=1
        ;;
      *)
        echo "  [UNSAFE] ${provider}: CLI/response/termination error (rc=${p_rc})" >&2
        cat "${work_dir}/provider-${provider}.log" >&2 || true
        unsafe_failure=1
        ;;
    esac
  done

  if [[ "${unsafe_failure}" -ne 0 ]]; then
    exit 20
  fi
  exit "${probe_failed}"
) || probe_status=$?

# Pre-probe failures happen before any provider runs or projections change.
if [[ "${probe_status}" -eq 2 ]]; then
  rm -rf -- "${probe_bin_dir}" "${work_dir}"
  exit 1
fi

# Only success or confirmed failures permit projection restoration and scratch cleanup.
if [[ "${probe_status}" -ne 0 && "${probe_status}" -ne 1 ]]; then
  echo "Unsafe probe stop (exit ${probe_status}); scratch retained at ${probe_bin_dir} and work at ${work_dir}" >&2
  echo "Confirm termination of all started invocations, run 'make al-sync', then remove scratch directories." >&2
  exit "${probe_status}"
fi

echo "Restoring local projections with make al-sync..."
if ! make al-sync; then
  echo "Projection restoration failed; scratch retained at ${probe_bin_dir}" >&2
  exit 30
fi
rm -rf -- "${probe_bin_dir}"

# Validate all probe artifacts against docs/RELEASE.md criteria and print markdown summary.
eval_status=0
python3 - "${root_dir}" "${work_dir}" "${probe_sha}" "${code_word}" <<'PY' || eval_status=$?
import json, pathlib, re, subprocess, sys

root = pathlib.Path(sys.argv[1])
work = pathlib.Path(sys.argv[2])
probe_sha = sys.argv[3]
code_word = sys.argv[4]
options = json.loads((work / "options.json").read_text())
versions = (work / "versions.txt").read_text().strip()

run_bases = [root]
try:
    git_common = subprocess.check_output(
        ["git", "-C", str(root), "rev-parse", "--path-format=absolute", "--git-common-dir"],
        text=True, stderr=subprocess.DEVNULL,
    ).strip()
    if git_common:
        common_root = pathlib.Path(git_common).parent
        if common_root not in run_bases:
            run_bases.append(common_root)
except Exception:
    pass

def load_dispatch_record(inv_id):
    for base_root in run_bases:
        for rel in (".agent-layer/state/runs", ".agent-layer/tmp/runs"):
            p = base_root / rel / inv_id / "dispatch.json"
            if p.exists():
                return json.loads(p.read_text()), base_root / rel / inv_id
    return None, None

def load_result_text(run_dir):
    if not run_dir:
        return ""
    p = run_dir / "result.md"
    return p.read_text().strip() if p.exists() else ""

def resolve_events_path(rec, run_dir):
    if not run_dir:
        return None
    raw = (rec or {}).get("events_path") or ""
    if raw:
        p = pathlib.Path(raw)
        return p if p.is_absolute() else (run_dir / p)
    return run_dir / "provider.events"

def validate_antigravity_events(rec, run_dir, expected_sid, label):
    ev_path = resolve_events_path(rec, run_dir)
    if not ev_path or not ev_path.exists():
        return f"missing {label} events file ({ev_path.name if ev_path else 'provider.events'})"
    saw_session = False
    saw_usage = False
    saw_complete = False
    for line_no, raw_line in enumerate(ev_path.read_text().splitlines(), start=1):
        line = raw_line.strip()
        if not line:
            continue
        try:
            obj = json.loads(line)
        except json.JSONDecodeError as exc:
            return f"invalid JSONL in {label} {ev_path.name} line {line_no}: {exc.msg}"
        if not isinstance(obj, dict):
            return f"non-object JSONL record in {label} {ev_path.name} line {line_no}"
        kind = obj.get("Kind")
        if kind == "session" and obj.get("SessionID") == expected_sid:
            saw_session = True
        elif kind == "progress" and obj.get("Activity") == "usage":
            usage = obj.get("Usage")
            if isinstance(usage, dict) and len(usage) > 0:
                saw_usage = True
        elif kind == "complete":
            saw_complete = True
    missing = []
    if not saw_session:
        missing.append("session")
    if not saw_usage:
        missing.append("usage")
    if not saw_complete:
        missing.append("complete")
    if missing:
        return f"missing structured ACP {'/'.join(missing)} event in {label} {ev_path.name}"
    return ""

def sanitize_table_cell(text):
    return " ".join(str(text).replace("|", "\\|").splitlines())

print("\n=== Agent Dispatch Release Probe Evidence ===")
print(f"- Executable SHA-256: `{probe_sha}`")
print("```text")
print(versions)
print("```")
print("| Provider | Configured target | Fresh invocation | Continue invocation | Provider session ID | Isolated start / continue / fork | Result |")
print("| --- | --- | --- | --- | --- | --- | --- |")

any_failed = False
verbatim_answers = []
for agent in options["agents"]:
    name = agent["agent"]
    model = (agent.get("model") or {}).get("configured") or "default"
    effort = (agent.get("reasoning_effort") or {}).get("configured") or "-"
    target = f"`{model}` / `{effort}`" if effort != "-" else f"`{model}`"
    if not agent.get("available"):
        reason = sanitize_table_cell(agent.get("unavailable_reason") or "unavailable")
        print(f"| `{name}` | {target} | untested | untested | — | untested | untested ({reason}) |")
        continue

    pdir = work / f"provider-{name}"
    start_j = json.loads((pdir / "start.json").read_text())
    fresh_wait = json.loads((pdir / "wait-fresh.json").read_text())
    fresh_id = start_j["invocation_id"]
    fresh_rec, fresh_dir = load_dispatch_record(fresh_id)
    fresh_sid = (fresh_rec or {}).get("provider_session_id", "")
    fresh_ans = load_result_text(fresh_dir)

    cont_path = pdir / "continue.json"
    cont_wait_path = pdir / "wait-continue.json"
    cont_id = "—"
    cont_sid = ""
    cont_ans = ""
    cont_ok = False
    cont_rec = None
    cont_dir = None
    if cont_path.exists() and cont_wait_path.exists():
        cont_j = json.loads(cont_path.read_text())
        cont_wait = json.loads(cont_wait_path.read_text())
        cont_id = cont_j["invocation_id"]
        cont_rec, cont_dir = load_dispatch_record(cont_id)
        cont_sid = (cont_rec or {}).get("provider_session_id", "")
        cont_ans = load_result_text(cont_dir)
        cont_ok = (
            cont_wait.get("condition_met") is True
            and cont_wait.get("termination_confirmed") is True
            and cont_wait.get("state") == "completed"
            and "release-probe-continue" in cont_ans
        )

    fresh_ok = (
        fresh_wait.get("condition_met") is True
        and fresh_wait.get("termination_confirmed") is True
        and fresh_wait.get("state") == "completed"
        and "release-probe-fresh" in fresh_ans
    )
    sid_ok = bool(fresh_sid) and fresh_sid == cont_sid

    extra_err = ""
    if name == "antigravity" and fresh_ok and cont_ok and sid_ok:
        # Verify structured ACP session, terminal usage, and complete events in recorded events_path.
        for label, rec, rdir in (("fresh", fresh_rec, fresh_dir), ("continue", cont_rec, cont_dir)):
            extra_err = validate_antigravity_events(rec, rdir, fresh_sid, label)
            if extra_err:
                break

    # Isolated steps: the start returns its token; continue and fork return the
    # code word only the start prompt contained, which shows they remembered it.
    iso_cells, iso_errs, iso_answers = [], [], []
    iso_start_sid = ""
    for step in ("start", "continue", "fork"):
        if step != "start":
            sup = ((agent.get("isolated") or {}).get(step) or {}).get("supported")
            if sup is False:
                iso_cells.append("unsupported")
                continue
            if sup is not True:
                iso_cells.append("—")
                iso_errs.append(f"isolated {step} capability missing")
                continue
        launch_path, wait_path = pdir / f"isolated-{step}.json", pdir / f"wait-isolated-{step}.json"
        if not (launch_path.exists() and wait_path.exists()):
            iso_cells.append("—")
            iso_errs.append(f"isolated {step} missing")
            continue
        iso_id = json.loads(launch_path.read_text())["invocation_id"]
        iso_wait = json.loads(wait_path.read_text())
        iso_rec, iso_dir = load_dispatch_record(iso_id)
        iso_sid = (iso_rec or {}).get("provider_session_id", "")
        iso_ans = load_result_text(iso_dir)
        iso_done = (
            iso_wait.get("condition_met") is True
            and iso_wait.get("termination_confirmed") is True
            and iso_wait.get("state") == "completed"
        )
        if step == "start":
            iso_start_sid = iso_sid
        if not iso_done:
            iso_errs.append(f"isolated {step} did not complete with termination confirmed")
        elif not iso_sid:
            iso_errs.append(f"isolated {step} missing provider session ID")
        elif step == "continue" and iso_start_sid and iso_sid != iso_start_sid:
            iso_errs.append(f"isolated continue session mismatch ({iso_start_sid!r} != {iso_sid!r})")
        elif step == "fork" and iso_start_sid and iso_sid == iso_start_sid:
            iso_errs.append("isolated fork reused parent session ID")
        elif ("release-probe-isolated" if step == "start" else code_word) not in iso_ans:
            iso_errs.append(f"isolated {step} answer lacks " + ("its token" if step == "start" else f"code word {code_word}"))
        elif name == "antigravity":
            ev_err = validate_antigravity_events(iso_rec, iso_dir, iso_sid, f"isolated {step}")
            if ev_err:
                iso_errs.append(ev_err)
        iso_cells.append(f"`{iso_id}`")
        iso_answers.append((f"isolated {step}", iso_id, iso_ans))

    if fresh_ok and cont_ok and sid_ok and not extra_err and not iso_errs:
        status_str = "PASS"
    else:
        any_failed = True
        reasons = []
        if not fresh_ok:
            reasons.append(f"fresh={fresh_wait.get('state')}")
        if not cont_ok:
            reasons.append("continue failed/missing")
        if not sid_ok:
            reasons.append(f"session mismatch ({fresh_sid!r} != {cont_sid!r})")
        if extra_err:
            reasons.append(extra_err)
        reasons.extend(iso_errs)
        status_str = "FAIL (" + sanitize_table_cell("; ".join(reasons)) + ")"

    verbatim_answers += [(name, *answer) for answer in [("fresh", fresh_id, fresh_ans), ("continue", cont_id, cont_ans), *iso_answers]]
    print(f"| `{name}` | {target} | `{fresh_id}` | `{cont_id}` | `{fresh_sid or '—'}` | {' / '.join(iso_cells)} | {status_str} |")

def markdown_fence(text):
    longest = max((len(m.group(0)) for m in re.finditer(r"~+", str(text))), default=0)
    return "~" * max(4, longest + 1)

if verbatim_answers:
    print("\n### Verbatim Probe Answers")
    for name, step, inv_id, answer in verbatim_answers:
        fence = markdown_fence(answer)
        print(f"\n- `{name}` {step} (`{inv_id}`):")
        print(f"{fence}text")
        print(answer)
        print(fence)

if any_failed:
    sys.exit(1)
PY

rm -rf -- "${work_dir}"
if [[ "${probe_status}" -ne 0 || "${eval_status}" -ne 0 ]]; then
  exit 1
fi
