#!/usr/bin/env bash
# Classify changed files for CI fast-path decisions (fail-closed).
#
# Outputs (to --output file if given, and stdout):
#   code=true|false
#   website=true|false
#   release_script=true|false
#   reason=<human-readable explanation>
#
# Guarantees:
#   - Strict docs-only extension allowlist; any unknown, missing, or unfetchable
#     diff fails closed to code=true, website=true, release_script=true.
#   - Uses --no-renames and checks every git diff and gh api exit status explicitly.
#   - On same-repo pull requests to main, a docs-only follow-up commit reuses a
#     prior passing full PR CI run only when:
#       1. The prior run explicitly attributes this PR number targeting main,
#       2. All PR events paginated cleanly and the run is after any base_ref_changed,
#       3. All required full code jobs succeeded in the prior run,
#       4. Current base_sha (HEAD^1) is an ancestor of the prior run's head_sha
#          (proving the prior run's synthetic merge tree equaled tree(cand_sha)),
#       5. The diff from cand_sha to the current tested merge tree (diff_target)
#          touches only docs-only files.
#   - On pushes to main, a docs-only push skips full code checks only when the
#     parent commit passed push CI on main and the diff from the most recent
#     full-passing push CI commit on main to HEAD is docs-only.
#   - Fork PRs never reuse prior runs; they only skip code checks when the entire
#     PR diff against main is docs-only.
set -euo pipefail

event=""
repo=""
base_sha=""
head_sha=""
diff_target=""
pr_number=""
pr_head_ref=""
pr_head_repo=""
pr_base_ref=""
pr_created_at=""
output_file=""
check_docs_only_diff=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --event) event="$2"; shift 2 ;;
    --repo) repo="$2"; shift 2 ;;
    --base-sha) base_sha="$2"; shift 2 ;;
    --head-sha) head_sha="$2"; shift 2 ;;
    --diff-target) diff_target="$2"; shift 2 ;;
    --pr-number) pr_number="$2"; shift 2 ;;
    --pr-head-ref) pr_head_ref="$2"; shift 2 ;;
    --pr-head-repo) pr_head_repo="$2"; shift 2 ;;
    --pr-base-ref) pr_base_ref="$2"; shift 2 ;;
    --pr-created-at) pr_created_at="$2"; shift 2 ;;
    --output) output_file="$2"; shift 2 ;;
    --check-docs-only-diff) check_docs_only_diff=1; shift ;;
    *)
      echo "ERROR: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

# Args: code, website, release_script, reason. Never returns.
emit_result() {
  printf 'code=%s\nwebsite=%s\nrelease_script=%s\nreason=%s\n' "$1" "$2" "$3" "$4" | tee -a "${output_file:-/dev/null}"
  exit 0
}

is_docs_only_path() {
  local path="$1"
  case "$path" in
    # Planner UI assets are validated by Go tests in internal/benchmark as well as JS tests.
    site/static/deepswe-planner/*)
      return 1
      ;;
    docs/*.md|docs/*.mdx|docs/*.txt|docs/*.png|docs/*.jpg|docs/*.jpeg|docs/*.webp|docs/*.gif|docs/*.svg)
      return 0
      ;;
    site/*.md|site/*.mdx|site/*.txt|site/*.png|site/*.jpg|site/*.jpeg|site/*.webp|site/*.gif|site/*.svg|site/*.ico|site/*.css)
      return 0
      ;;
    README.md|CHANGELOG.md|LICENSE.md|context7.json)
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

is_website_path() {
  local path="$1"
  case "$path" in
    site/*|CHANGELOG.md|docs/SKILL-DESIGN.md|docs/CLI-SKILL-DESIGN.md|docs/INSTRUCTION-DESIGN.md|cmd/publish-site/*|scripts/check-website-assets.py|scripts/test-check-website-assets.py|Makefile|.github/workflows/ci.yml|go.mod|go.sum)
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

is_release_script_path() {
  local path="$1"
  case "$path" in
    scripts/build-release.sh|scripts/codesign-release.sh|scripts/notarize-release.sh|al-install.sh|.github/workflows/release.yml|.github/workflows/ci.yml)
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

# Sets list_empty, list_code, list_website, list_release_script from newline-delimited file paths.
classify_files() {
  local files="$1" path
  list_empty=1
  list_code=false
  list_website=false
  list_release_script=false
  while IFS= read -r path; do
    [[ -n "$path" ]] || continue
    list_empty=0
    if ! is_docs_only_path "$path"; then
      list_code=true
    fi
    if is_website_path "$path"; then
      list_website=true
    fi
    if is_release_script_path "$path"; then
      list_release_script=true
    fi
  done <<<"$files"
}

ensure_commit() {
  local sha="$1"
  [[ -n "$sha" && "$sha" != "0000000000000000000000000000000000000000" ]] || return 1
  if git cat-file -e "${sha}^{commit}" 2>/dev/null; then
    return 0
  fi
  git fetch --no-tags --quiet --depth=1 origin "$sha" 2>/dev/null || return 1
  git cat-file -e "${sha}^{commit}" 2>/dev/null
}

# Ensure full ancestry history is available so git merge-base --is-ancestor is exact.
ensure_full_commit() {
  local sha="$1"
  [[ -n "$sha" && "$sha" != "0000000000000000000000000000000000000000" ]] || return 1
  if [[ "$(git rev-parse --is-shallow-repository 2>/dev/null || echo false)" == "true" ]]; then
    git fetch --no-tags --quiet --unshallow origin "$sha" 2>/dev/null || return 1
    [[ "$(git rev-parse --is-shallow-repository 2>/dev/null || echo true)" == "false" ]] || return 1
  elif ! git cat-file -e "${sha}^{commit}" 2>/dev/null; then
    git fetch --no-tags --quiet origin "$sha" 2>/dev/null || return 1
  fi
  git cat-file -e "${sha}^{commit}" 2>/dev/null
}

# Inspect a workflow run's jobs and set run_full_code / run_website_built.
inspect_run_jobs() {
  local run_id="$1" jobs_json parsed
  run_full_code=false
  run_website_built=false
  jobs_json="$(gh api --paginate "repos/${repo}/actions/runs/${run_id}/jobs?per_page=100" 2>/dev/null)" || return 1
  parsed="$(
    jq -rs '
      if all(.[]; type == "object" and (.jobs | type == "array")) then
        [.[].jobs[]] as $jobs
        | def has_job_steps($name; $steps):
            any($jobs[];
              .name == $name
              and .status == "completed"
              and .conclusion == "success"
              and ((.steps // []) as $s | all($steps[]; . as $req | any($s[]; .name == $req and .conclusion == "success")))
            );
          (
            has_job_steps("verify (ubuntu-latest)"; ["CI checks", "Scan release binaries for known vulnerable symbols"])
            and has_job_steps("verify (macos-latest)"; ["CI checks"])
            and has_job_steps("Native Muse (ubuntu-latest)"; ["Test real Muse with local provider and MCP fixtures"])
            and has_job_steps("Native Muse (macos-latest)"; ["Test real Muse with local provider and MCP fixtures"])
            and has_job_steps("Benchmark companion contracts"; ["Test pinned Pier with controlled fixtures"])
          ) as $full
        | has_job_steps("website-build"; ["Build published website"]) as $web
        | "\($full)|\($web)"
      else
        "error"
      end
    ' <<<"$jobs_json" 2>/dev/null
  )" || return 1
  [[ "$parsed" != "error" ]] || return 1
  IFS='|' read -r run_full_code run_website_built <<<"$parsed"
}

# Decides from the newest candidate run that passed full code CI: code checks
# are skipped only when everything between that run's verified tested tree and
# diff_target is docs-only. Never returns.
# Args: kind ("PR" or "main push"), newline-delimited "run_id<TAB>head_sha" lines.
reuse_prior_full_run() {
  local kind="$1" candidates="$2" cand_id cand_sha delta_files website_out
  while IFS=$'\t' read -r cand_id cand_sha; do
    [[ -n "$cand_id" && -n "$cand_sha" ]] || continue
    if ! inspect_run_jobs "$cand_id"; then
      emit_result "true" "$primary_website" "$primary_release_script" "prior ${kind} run ${cand_id} job lookup failed (fail closed)"
    fi
    [[ "$run_full_code" == "true" ]] || continue
    if [[ "$kind" == "PR" ]]; then
      if ! ensure_full_commit "$base_sha" || ! ensure_full_commit "$cand_sha"; then
        emit_result "true" "$primary_website" "$primary_release_script" "unable to fetch full ancestry for prior full-CI ${kind} commit ${cand_sha} (fail closed)"
      fi
      # Require base_sha (current main) to be an ancestor of cand_sha so the prior
      # run's synthetic merge tree provably equaled tree(cand_sha).
      if ! git merge-base --is-ancestor "$base_sha" "$cand_sha" 2>/dev/null; then
        emit_result "true" "$primary_website" "$primary_release_script" "prior full-CI PR commit ${cand_sha:0:12} does not contain current base ${base_sha:0:12} (fail closed)"
      fi
    else
      if ! ensure_commit "$cand_sha"; then
        emit_result "true" "$primary_website" "$primary_release_script" "unable to fetch prior full-CI ${kind} commit ${cand_sha} (fail closed)"
      fi
    fi
    # Compare the prior run's verified tested tree against the exact tree under test (diff_target).
    if ! delta_files="$(git diff --no-renames --name-only "$cand_sha" "$diff_target" 2>/dev/null)"; then
      emit_result "true" "true" "true" "git diff failed against prior ${kind} run ${cand_id} (fail closed)"
    fi
    classify_files "$delta_files"
    if [[ "$list_code" == "true" ]]; then
      emit_result "true" "$primary_website" "$primary_release_script" "changes since passing full ${kind} CI run ${cand_id} include code"
    fi
    website_out="$primary_website"
    # A prior PR run that built the website already covers website inputs up to its commit.
    if [[ "$kind" == "PR" && "$run_website_built" == "true" ]]; then
      website_out="$list_website"
    fi
    emit_result "false" "$website_out" "false" "docs-only change after passing full ${kind} CI run ${cand_id} (${cand_sha:0:12})"
  done <<<"$candidates"
  emit_result "true" "$primary_website" "$primary_release_script" "no reusable passing full ${kind} CI run (fail closed)"
}

if [[ "$check_docs_only_diff" -eq 1 ]]; then
  ensure_commit "$base_sha" && ensure_commit "$head_sha" || exit 1
  diff_files="$(git diff --no-renames --name-only "$base_sha" "$head_sha" 2>/dev/null)" || exit 1
  classify_files "$diff_files"
  [[ "$list_empty" -eq 0 && "$list_code" == "false" ]] && exit 0
  exit 1
fi

if [[ "$event" != "pull_request" && "$event" != "push" ]]; then
  emit_result "true" "true" "true" "unrecognized event '${event:-<empty>}' (fail closed)"
fi

diff_target="${diff_target:-$head_sha}"

if ! ensure_commit "$base_sha" || ! ensure_commit "$diff_target"; then
  emit_result "true" "true" "true" "unable to resolve git diff commits (fail closed)"
fi

if ! primary_files="$(git diff --no-renames --name-only "$base_sha" "$diff_target" 2>/dev/null)"; then
  emit_result "true" "true" "true" "git diff failed between base and head (fail closed)"
fi
classify_files "$primary_files"
if [[ "$list_empty" -eq 1 ]]; then
  emit_result "true" "true" "true" "empty diff between base and head (fail closed)"
fi
primary_code="$list_code"
primary_website="$list_website"
primary_release_script="$list_release_script"

if [[ "$event" == "pull_request" ]]; then
  if [[ "$primary_code" == "false" ]]; then
    emit_result "false" "$primary_website" "false" "docs-only pull request"
  fi

  # Follow-up docs-only PR commit optimization (same-repo PRs targeting main only).
  if [[ -z "$repo" || "$pr_base_ref" != "main" || "$pr_head_repo" != "$repo" ||
        -z "$pr_number" || -z "$pr_head_ref" || -z "$pr_created_at" ]]; then
    emit_result "true" "$primary_website" "$primary_release_script" "pull request changes code"
  fi

  if ! ensure_commit "$head_sha"; then
    emit_result "true" "$primary_website" "$primary_release_script" "unable to resolve PR head commit (fail closed)"
  fi

  if ! events_json="$(gh api --paginate "repos/${repo}/issues/${pr_number}/events?per_page=100" 2>/dev/null)"; then
    emit_result "true" "$primary_website" "$primary_release_script" "PR events lookup failed (fail closed)"
  fi
  if ! last_retarget_at="$(
    jq -rs '
      if all(.[]; type == "array") then
        (add // []) as $all
        | if any($all[]; .event == "base_ref_changed" and (.created_at | type != "string")) then
            "INVALID"
          else
            [$all[] | select(.event == "base_ref_changed") | .created_at]
            | if length > 0 then max else "" end
          end
      else "INVALID" end
    ' <<<"$events_json" 2>/dev/null
  )"; then
    emit_result "true" "$primary_website" "$primary_release_script" "PR retarget check failed (fail closed)"
  fi
  [[ "$last_retarget_at" != "INVALID" ]] || emit_result "true" "$primary_website" "$primary_release_script" "PR retarget check invalid (fail closed)"

  if ! encoded_branch="$(jq -rn --arg b "$pr_head_ref" '$b | @uri' 2>/dev/null)"; then
    emit_result "true" "$primary_website" "$primary_release_script" "branch name encoding failed (fail closed)"
  fi
  if ! pr_runs_json="$(gh api "repos/${repo}/actions/workflows/ci.yml/runs?event=pull_request&branch=${encoded_branch}&per_page=30" 2>/dev/null)"; then
    emit_result "true" "$primary_website" "$primary_release_script" "prior PR runs lookup failed (fail closed)"
  fi
  if ! candidates="$(
    jq -r \
      --arg head_sha "$head_sha" \
      --arg head_branch "$pr_head_ref" \
      --arg repo "$repo" \
      --argjson pr_num "$pr_number" \
      --arg pr_created_at "$pr_created_at" \
      --arg last_retarget_at "$last_retarget_at" '
      (.workflow_runs // [])
      | map(select(
          .event == "pull_request"
          and .status == "completed"
          and .conclusion == "success"
          and .head_branch == $head_branch
          and .head_repository.full_name == $repo
          and .head_sha != $head_sha
          and (.created_at | type == "string")
          and .created_at >= $pr_created_at
          and ($last_retarget_at == "" or .created_at > $last_retarget_at)
          and ([.pull_requests[]? | select(.number == $pr_num and .base.ref == "main")] | length > 0)
        ))
      | sort_by(.created_at) | reverse | .[:5]
      | .[] | "\(.id)\t\(.head_sha)"
    ' <<<"$pr_runs_json" 2>/dev/null
  )"; then
    emit_result "true" "$primary_website" "$primary_release_script" "prior PR runs parse failed (fail closed)"
  fi

  reuse_prior_full_run "PR" "$candidates"
fi

# Push event (main branch).
if [[ "$primary_code" == "true" ]]; then
  emit_result "true" "$primary_website" "$primary_release_script" "push changes code"
fi

if [[ -z "$repo" ]]; then
  emit_result "true" "$primary_website" "$primary_release_script" "push history verification unavailable (fail closed)"
fi

if ! push_runs_json="$(gh api "repos/${repo}/actions/workflows/ci.yml/runs?event=push&branch=main&per_page=30" 2>/dev/null)"; then
  emit_result "true" "$primary_website" "$primary_release_script" "main push runs lookup failed (fail closed)"
fi

if ! parent_ok="$(
  jq -r --arg base_sha "$base_sha" '
    (.workflow_runs // [])
    | any(.event == "push" and .head_branch == "main" and .head_sha == $base_sha and .status == "completed" and .conclusion == "success")
  ' <<<"$push_runs_json" 2>/dev/null
)"; then
  emit_result "true" "$primary_website" "$primary_release_script" "main parent run parse failed (fail closed)"
fi
if [[ "$parent_ok" != "true" ]]; then
  emit_result "true" "$primary_website" "$primary_release_script" "parent commit ${base_sha:0:12} has no passing push CI on main (fail closed)"
fi

if ! push_candidates="$(
  jq -r --arg head_sha "$head_sha" '
    (.workflow_runs // [])
    | map(select(.event == "push" and .head_branch == "main" and .status == "completed" and .conclusion == "success" and .head_sha != $head_sha))
    | sort_by(.created_at) | reverse | .[:5]
    | .[] | "\(.id)\t\(.head_sha)"
  ' <<<"$push_runs_json" 2>/dev/null
)"; then
  emit_result "true" "$primary_website" "$primary_release_script" "main push candidates parse failed (fail closed)"
fi

reuse_prior_full_run "main push" "$push_candidates"
