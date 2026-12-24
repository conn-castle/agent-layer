#!/usr/bin/env bash
# Run parallel live Agent Dispatch compatibility probes (host fresh + continue,
# and isolated start + supported continue/fork) for every locally enabled,
# available provider using a scratch candidate build, then restore normal local
# projections and print structured evidence.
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

  isolated_supported="$(python3 -c 'import json, sys
print("1" if ((json.load(sys.stdin).get("sandboxes") or {}).get("isolated") or {}).get("supported") is True else "0")' < "${work_dir}/options.json")" || exit 20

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

  # Run one dispatch command, save its launch JSON, and wait for termination.
  # Sets last_handle to the returned handle. Returns wait_for_termination status.
  run_step() {
    local launch_file="$1" wait_file="$2" out handle
    shift 2
    out="$(al dispatch "$@")" || return 20
    printf '%s\n' "${out}" > "${launch_file}"
    handle="$(python3 -c 'import json, sys
handle = json.load(sys.stdin)["handle"]
if not isinstance(handle, str) or not handle:
    raise ValueError("missing dispatch handle")
print(handle)' < "${launch_file}")" || return 20
    last_handle="${handle}"
    wait_for_termination "${handle}" "${wait_file}"
  }

  probe_host() {
    local provider="$1" pdir="$2" last_handle="" status=0
    run_step "${pdir}/start.json" "${pdir}/wait-fresh.json" \
      start --agent "${provider}" --prompt 'Reply with exactly release-probe-fresh. Do not use tools or modify files.' || status=$?
    [[ "${status}" -eq 0 ]] || return "${status}"
    run_step "${pdir}/continue.json" "${pdir}/wait-continue.json" \
      continue "${last_handle}" --prompt 'Reply with exactly release-probe-continue. Do not use tools or modify files.'
  }

  probe_isolated() {
    local provider="$1" pdir="$2" can_continue can_fork tok1 tok2 parent_handle last_handle="" status=0
    read -r can_continue can_fork tok1 tok2 < <(python3 -c 'import json, secrets, sys
for agent in json.load(sys.stdin)["agents"]:
    if agent["agent"] == sys.argv[1]:
        iso = agent.get("isolated") or {}
        c = "1" if (iso.get("continue") or {}).get("supported") is True else "0"
        f = "1" if (iso.get("fork") or {}).get("supported") is True else "0"
        print(c, f, f"iso-start-{secrets.token_hex(4)}", f"iso-cont-{secrets.token_hex(4)}")
        sys.exit(0)
sys.exit(1)' "${provider}" < "${work_dir}/options.json") || return 20
    printf '%s %s\n' "${tok1}" "${tok2}" > "${pdir}/isolated-tokens.txt"

    run_step "${pdir}/isolated-start.json" "${pdir}/isolated-wait-fresh.json" \
      start --agent "${provider}" --sandbox isolated \
      --prompt "Remember the exact code word ${tok1}. Reply with exactly release-probe-isolated-fresh. Do not use tools or modify files." || status=$?
    [[ "${status}" -eq 0 ]] || return "${status}"
    parent_handle="${last_handle}"

    if [[ "${can_continue}" == "1" ]]; then
      run_step "${pdir}/isolated-continue.json" "${pdir}/isolated-wait-continue.json" \
        continue "${parent_handle}" --sandbox isolated \
        --prompt "Also remember the exact code word ${tok2}. Reply with release-probe-isolated-continue and the code word from my first message. Do not use tools or modify files." || status=$?
      [[ "${status}" -eq 0 ]] || return "${status}"
    fi

    if [[ "${can_fork}" == "1" ]]; then
      local fork_prompt="Reply with release-probe-isolated-fork and the code word I asked you to remember. Do not use tools or modify files."
      if [[ "${can_continue}" == "1" ]]; then
        fork_prompt="Reply with release-probe-isolated-fork and both code words I asked you to remember. Do not use tools or modify files."
      fi
      run_step "${pdir}/isolated-fork.json" "${pdir}/isolated-wait-fork.json" \
        fork "${parent_handle}" --sandbox isolated --prompt "${fork_prompt}" || status=$?
      [[ "${status}" -eq 0 ]] || return "${status}"
    fi
    return 0
  }

  probe_provider() {
    local provider="$1"
    local pdir="${work_dir}/provider-${provider}"
    mkdir -p "${pdir}"

    local host_status=0 iso_status=0
    probe_host "${provider}" "${pdir}" || host_status=$?
    if [[ "${host_status}" -ne 0 && "${host_status}" -ne 10 ]]; then
      printf '%s\n' "${host_status}" > "${pdir}/status"
      return "${host_status}"
    fi
    if [[ "${isolated_supported}" == "1" ]]; then
      probe_isolated "${provider}" "${pdir}" || iso_status=$?
      if [[ "${iso_status}" -ne 0 && "${iso_status}" -ne 10 ]]; then
        printf '%s\n' "${iso_status}" > "${pdir}/status"
        return "${iso_status}"
      fi
    fi
    local final_status=0
    if [[ "${host_status}" -ne 0 || "${iso_status}" -ne 0 ]]; then
      final_status=10
    fi
    printf '%s\n' "${final_status}" > "${pdir}/status"
    return "${final_status}"
  }

  echo "Probing ${#providers[@]} enabled providers in parallel (host + isolated): ${providers[*]}"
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
        echo "  [OK] ${provider}: probes completed with termination confirmed"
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
python3 - "${root_dir}" "${work_dir}" "${probe_sha}" <<'PY' || eval_status=$?
import json, pathlib, re, subprocess, sys

root = pathlib.Path(sys.argv[1])
work = pathlib.Path(sys.argv[2])
probe_sha = sys.argv[3]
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

def load_step(pdir, launch_file, wait_file):
    lp, wp = pdir / launch_file, pdir / wait_file
    if not (lp.exists() and wp.exists()):
        return None
    launch_j = json.loads(lp.read_text())
    wait_j = json.loads(wp.read_text())
    inv_id = launch_j["invocation_id"]
    rec, rdir = load_dispatch_record(inv_id)
    return {
        "launch": launch_j,
        "wait": wait_j,
        "id": inv_id,
        "handle": launch_j.get("handle", ""),
        "rec": rec,
        "dir": rdir,
        "sid": (rec or {}).get("provider_session_id", ""),
        "ans": load_result_text(rdir),
        "ok": (
            wait_j.get("condition_met") is True
            and wait_j.get("termination_confirmed") is True
            and wait_j.get("state") == "completed"
        ),
    }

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
print("| Provider | Configured target | Fresh invocation | Continue invocation | Provider session ID | Result |")
print("| --- | --- | --- | --- | --- | --- |")

any_failed = False
verbatim_answers = []
for agent in options["agents"]:
    name = agent["agent"]
    model = (agent.get("model") or {}).get("configured") or "default"
    effort = (agent.get("reasoning_effort") or {}).get("configured") or "-"
    target = f"`{model}` / `{effort}`" if effort != "-" else f"`{model}`"
    if not agent.get("available"):
        reason = sanitize_table_cell(agent.get("unavailable_reason") or "unavailable")
        print(f"| `{name}` | {target} | untested | untested | — | untested ({reason}) |")
        continue

    pdir = work / f"provider-{name}"
    fresh = load_step(pdir, "start.json", "wait-fresh.json")
    cont = load_step(pdir, "continue.json", "wait-continue.json")
    fresh_id = fresh["id"] if fresh else "—"
    fresh_sid = fresh["sid"] if fresh else ""
    fresh_ans = fresh["ans"] if fresh else ""
    cont_id = cont["id"] if cont else "—"
    cont_sid = cont["sid"] if cont else ""
    cont_ans = cont["ans"] if cont else ""

    fresh_ok = bool(fresh and fresh["ok"] and "release-probe-fresh" in fresh_ans)
    cont_ok = bool(cont and cont["ok"] and "release-probe-continue" in cont_ans)
    sid_ok = bool(fresh_sid) and fresh_sid == cont_sid

    extra_err = ""
    if name == "antigravity" and fresh_ok and cont_ok and sid_ok:
        # Verify structured ACP session, terminal usage, and complete events in recorded events_path.
        for label, step in (("fresh", fresh), ("continue", cont)):
            extra_err = validate_antigravity_events(step["rec"], step["dir"], fresh_sid, label)
            if extra_err:
                break

    if fresh_ok and cont_ok and sid_ok and not extra_err:
        status_str = "PASS"
    else:
        any_failed = True
        reasons = []
        if not fresh_ok:
            reasons.append(f"fresh={fresh['wait'].get('state') if fresh else 'missing'}")
        if not cont_ok:
            reasons.append(f"continue={cont['wait'].get('state') if cont else 'missing'}")
        if not sid_ok:
            reasons.append(f"session mismatch ({fresh_sid!r} != {cont_sid!r})")
        if extra_err:
            reasons.append(extra_err)
        status_str = "FAIL (" + sanitize_table_cell("; ".join(reasons)) + ")"

    verbatim_answers.append((f"`{name}` fresh (`{fresh_id}`)", fresh_ans))
    verbatim_answers.append((f"`{name}` continue (`{cont_id}`)", cont_ans))
    print(f"| `{name}` | {target} | `{fresh_id}` | `{cont_id}` | `{fresh_sid or '—'}` | {status_str} |")

print("\n### Isolated Sandbox Probes")
print("| Provider | Fresh invocation | Continue invocation | Fork invocation | Provider session IDs | Result |")
print("| --- | --- | --- | --- | --- | --- |")

iso_sandbox = (options.get("sandboxes") or {}).get("isolated") or {}
iso_sandbox_ok = iso_sandbox.get("supported") is True
if not iso_sandbox_ok:
    any_failed = True
    iso_reason = sanitize_table_cell(iso_sandbox.get("reason") or "isolated sandbox unavailable")

for agent in options["agents"]:
    name = agent["agent"]
    if not agent.get("available"):
        reason = sanitize_table_cell(agent.get("unavailable_reason") or "unavailable")
        print(f"| `{name}` | untested | untested | untested | — | untested ({reason}) |")
        continue
    if not iso_sandbox_ok:
        print(f"| `{name}` | — | — | — | — | FAIL ({iso_reason}) |")
        continue

    pdir = work / f"provider-{name}"
    iso_caps = agent.get("isolated") or {}
    want_cont = (iso_caps.get("continue") or {}).get("supported") is True
    want_fork = (iso_caps.get("fork") or {}).get("supported") is True
    tokens_path = pdir / "isolated-tokens.txt"
    toks = tokens_path.read_text().split() if tokens_path.exists() else []
    tok1 = toks[0] if len(toks) > 0 else ""
    tok2 = toks[1] if len(toks) > 1 else ""

    ifresh = load_step(pdir, "isolated-start.json", "isolated-wait-fresh.json")
    icont = load_step(pdir, "isolated-continue.json", "isolated-wait-continue.json") if want_cont else None
    ifork = load_step(pdir, "isolated-fork.json", "isolated-wait-fork.json") if want_fork else None

    reasons = []
    if not ifresh or not ifresh["ok"]:
        reasons.append(f"fresh={ifresh['wait'].get('state') if ifresh else 'missing'}")
    else:
        if (ifresh["rec"] or {}).get("sandbox") != "isolated":
            reasons.append("fresh sandbox != isolated")
        if not ifresh["sid"]:
            reasons.append("fresh missing session ID")
        if "release-probe-isolated-fresh" not in ifresh["ans"]:
            reasons.append("fresh missing token")

    if want_cont:
        if not icont or not icont["ok"]:
            reasons.append(f"continue={icont['wait'].get('state') if icont else 'missing'}")
        else:
            if (icont["rec"] or {}).get("sandbox") != "isolated":
                reasons.append("continue sandbox != isolated")
            if not ifresh or icont["sid"] != ifresh["sid"]:
                reasons.append(f"continue session mismatch ({ifresh['sid'] if ifresh else ''!r} != {icont['sid']!r})")
            if "release-probe-isolated-continue" not in icont["ans"]:
                reasons.append("continue missing token")
            if not tok1 or tok1 not in icont["ans"]:
                reasons.append(f"continue forgot {tok1!r}")

    if want_fork:
        if not ifork or not ifork["ok"]:
            reasons.append(f"fork={ifork['wait'].get('state') if ifork else 'missing'}")
        else:
            if (ifork["rec"] or {}).get("sandbox") != "isolated":
                reasons.append("fork sandbox != isolated")
            if not ifork["sid"] or (ifresh and ifork["sid"] == ifresh["sid"]):
                reasons.append("fork did not get distinct session ID")
            expected_parent_inv = icont["id"] if want_cont and icont else (ifresh["id"] if ifresh else "")
            forked_from = ifork["launch"].get("forked_from") or {}
            if ifresh and (ifork["handle"] == ifresh["handle"] or forked_from.get("handle") != ifresh["handle"] or forked_from.get("invocation_id") != expected_parent_inv):
                reasons.append("fork origin mismatch")
            if "release-probe-isolated-fork" not in ifork["ans"]:
                reasons.append("fork missing token")
            if not tok1 or tok1 not in ifork["ans"]:
                reasons.append(f"fork forgot {tok1!r}")
            if want_cont and (not tok2 or tok2 not in ifork["ans"]):
                reasons.append(f"fork forgot {tok2!r}")

    if name == "antigravity" and not reasons:
        for label, step in (("isolated-fresh", ifresh), ("isolated-continue", icont), ("isolated-fork", ifork)):
            if step:
                extra_err = validate_antigravity_events(step["rec"], step["dir"], step["sid"], label)
                if extra_err:
                    reasons.append(extra_err)
                    break

    if not reasons:
        status_str = "PASS"
    else:
        any_failed = True
        status_str = "FAIL (" + sanitize_table_cell("; ".join(reasons)) + ")"

    f_cell = f"`{ifresh['id']}`" if ifresh else "—"
    c_cell = (f"`{icont['id']}`" if icont else "—") if want_cont else "unsupported"
    k_cell = (f"`{ifork['id']}`" if ifork else "—") if want_fork else "unsupported"
    sids = f"`{ifresh['sid']}`" if ifresh and ifresh["sid"] else "—"
    if ifork and ifork["sid"]:
        sids = f"{sids} -> `{ifork['sid']}`"
    print(f"| `{name}` | {f_cell} | {c_cell} | {k_cell} | {sids} | {status_str} |")

    if ifresh:
        verbatim_answers.append((f"`{name}` isolated fresh (`{ifresh['id']}`, code word `{tok1}`)", ifresh["ans"]))
    if icont:
        verbatim_answers.append((f"`{name}` isolated continue (`{icont['id']}`, expected `{tok1}`, code word `{tok2}`)", icont["ans"]))
    if ifork:
        exp = f"`{tok1}`, `{tok2}`" if want_cont else f"`{tok1}`"
        verbatim_answers.append((f"`{name}` isolated fork (`{ifork['id']}`, expected {exp})", ifork["ans"]))

def markdown_fence(text):
    longest = max((len(m.group(0)) for m in re.finditer(r"~+", str(text))), default=0)
    return "~" * max(4, longest + 1)

if verbatim_answers:
    print("\n### Verbatim Probe Answers")
    for label, ans in verbatim_answers:
        fence = markdown_fence(ans)
        print(f"\n- {label}:")
        print(f"{fence}text")
        print(ans)
        print(fence)

if any_failed:
    sys.exit(1)
PY

rm -rf -- "${work_dir}"
if [[ "${probe_status}" -ne 0 || "${eval_status}" -ne 0 ]]; then
  exit 1
fi
