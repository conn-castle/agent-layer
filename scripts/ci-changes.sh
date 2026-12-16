#!/usr/bin/env bash
# Classify changed files for CI fast-path decisions (fail-closed).
#
# Outputs (to --output file if given, and stdout):
#   code=true|false
#   website=true|false
#   reason=<human-readable explanation>
#
# Guarantees:
#   - Strict docs-only allowlist; any unknown, missing, or unfetchable diff fails
#     closed to code=true, website=true.
#   - On same-repo pull requests to main, a docs-only follow-up commit after a
#     prior passing full PR CI run (on the same PR, after any retarget, and
#     after the current main tip was pushed) reuses the prior full code pass
#     by diffing directly from the last full-passing PR head to the current head.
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
    *)
      echo "ERROR: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

emit_result() {
  local code="$1" website="$2" reason="$3"
  printf 'code=%s\nwebsite=%s\nreason=%s\n' "$code" "$website" "$reason"
  if [[ -n "$output_file" ]]; then
    printf 'code=%s\nwebsite=%s\nreason=%s\n' "$code" "$website" "$reason" >>"$output_file"
  fi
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

# Sets list_empty, list_code, list_website from newline-delimited file paths.
classify_files() {
  local files="$1" path
  list_empty=1
  list_code=false
  list_website=false
  while IFS= read -r path; do
    [[ -n "$path" ]] || continue
    list_empty=0
    if ! is_docs_only_path "$path"; then
      list_code=true
    fi
    if is_website_path "$path"; then
      list_website=true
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

if [[ "$event" != "pull_request" && "$event" != "push" ]]; then
  emit_result "true" "true" "unrecognized event '${event:-<empty>}' (fail closed)"
fi

if [[ -z "$head_sha" ]]; then
  head_sha="$(git rev-parse HEAD 2>/dev/null || true)"
fi
if [[ -z "$diff_target" ]]; then
  diff_target="$head_sha"
fi

if ! ensure_commit "$base_sha" || ! ensure_commit "$diff_target"; then
  emit_result "true" "true" "unable to resolve git diff commits (fail closed)"
fi

if ! primary_files="$(git diff --no-renames --name-only "$base_sha" "$diff_target" 2>/dev/null)"; then
  emit_result "true" "true" "git diff failed between base and head (fail closed)"
fi
classify_files "$primary_files"
if [[ "$list_empty" -eq 1 ]]; then
  emit_result "true" "true" "empty diff between base and head (fail closed)"
fi
primary_code="$list_code"
primary_website="$list_website"

if [[ "$event" == "pull_request" ]]; then
  if [[ "$primary_code" == "false" ]]; then
    emit_result "false" "$primary_website" "docs-only pull request"
  fi

  # Follow-up docs-only PR commit optimization (same-repo PRs targeting main only).
  if [[ -z "$repo" || "$pr_base_ref" != "main" || "$pr_head_repo" != "$repo" ||
        -z "$pr_number" || -z "$pr_head_ref" || -z "$pr_created_at" ]] ||
     ! command -v gh >/dev/null 2>&1 || ! command -v jq >/dev/null 2>&1; then
    emit_result "true" "$primary_website" "pull request changes code"
  fi

  if ! ensure_commit "$head_sha"; then
    emit_result "true" "$primary_website" "unable to resolve PR head commit (fail closed)"
  fi

  events_json="$(gh api --paginate "repos/${repo}/issues/${pr_number}/events?per_page=100" 2>/dev/null || true)"
  [[ -n "$events_json" ]] || emit_result "true" "$primary_website" "PR events lookup failed (fail closed)"
  last_retarget_at="$(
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
    ' <<<"$events_json" 2>/dev/null || echo "INVALID"
  )"
  [[ "$last_retarget_at" != "INVALID" ]] || emit_result "true" "$primary_website" "PR retarget check invalid (fail closed)"

  # Verify current main base_sha was pushed before any candidate PR run started.
  base_push_json="$(gh api "repos/${repo}/actions/workflows/ci.yml/runs?event=push&branch=main&head_sha=${base_sha}&per_page=20" 2>/dev/null || true)"
  [[ -n "$base_push_json" ]] || emit_result "true" "$primary_website" "main base push lookup failed (fail closed)"
  base_push_created_at="$(
    jq -r --arg sha "$base_sha" '
      (.workflow_runs // [])
      | map(select(.event == "push" and .head_branch == "main" and .head_sha == $sha and (.created_at | type == "string")) | .created_at)
      | if length > 0 then min else "" end
    ' <<<"$base_push_json" 2>/dev/null || true
  )"
  [[ -n "$base_push_created_at" ]] || emit_result "true" "$primary_website" "main base push timestamp unavailable (fail closed)"

  pr_runs_json="$(gh api "repos/${repo}/actions/workflows/ci.yml/runs?event=pull_request&branch=${pr_head_ref}&per_page=30" 2>/dev/null || true)"
  [[ -n "$pr_runs_json" ]] || emit_result "true" "$primary_website" "prior PR runs lookup failed (fail closed)"
  candidates="$(
    jq -r \
      --arg head_sha "$head_sha" \
      --arg head_branch "$pr_head_ref" \
      --arg repo "$repo" \
      --argjson pr_num "$pr_number" \
      --arg pr_created_at "$pr_created_at" \
      --arg last_retarget_at "$last_retarget_at" \
      --arg base_push_created_at "$base_push_created_at" '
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
          and .created_at > $base_push_created_at
          and ($last_retarget_at == "" or .created_at > $last_retarget_at)
          and (
            ((.pull_requests // []) | length == 0)
            or ([.pull_requests[] | select(.number == $pr_num and (.base.ref == null or .base.ref == "main"))] | length > 0)
          )
        ))
      | sort_by(.created_at) | reverse | .[:5]
      | .[] | "\(.id)\t\(.head_sha)"
    ' <<<"$pr_runs_json" 2>/dev/null || true
  )"

  while IFS=$'\t' read -r cand_id cand_sha; do
    [[ -n "$cand_id" && -n "$cand_sha" ]] || continue
    run_full_code=false
    run_website_built=false
    if ! inspect_run_jobs "$cand_id"; then
      emit_result "true" "$primary_website" "prior PR run ${cand_id} job lookup failed (fail closed)"
    fi
    if [[ "$run_full_code" != "true" ]]; then
      continue
    fi
    if ! ensure_commit "$cand_sha"; then
      emit_result "true" "$primary_website" "unable to fetch prior full-CI commit ${cand_sha} (fail closed)"
    fi
    if ! delta_files="$(git diff --no-renames --name-only "$cand_sha" "$head_sha" 2>/dev/null)"; then
      emit_result "true" "true" "git diff failed against prior PR run ${cand_id} (fail closed)"
    fi
    classify_files "$delta_files"
    if [[ "$list_empty" -eq 1 || "$list_code" == "false" ]]; then
      website_out="$primary_website"
      if [[ "$run_website_built" == "true" ]]; then
        website_out="$list_website"
      fi
      emit_result "false" "$website_out" "docs-only follow-up after passing full PR CI run ${cand_id} (${cand_sha:0:12})"
    fi
    emit_result "true" "$primary_website" "changes since passing full PR CI run ${cand_id} include code"
  done <<<"$candidates"

  emit_result "true" "$primary_website" "pull request changes code (no reusable full PR CI run)"
fi

# Push event (main branch).
if [[ "$primary_code" == "true" ]]; then
  emit_result "true" "$primary_website" "push changes code"
fi

if [[ -z "$repo" ]] || ! command -v gh >/dev/null 2>&1 || ! command -v jq >/dev/null 2>&1; then
  emit_result "true" "$primary_website" "push history verification unavailable (fail closed)"
fi

push_runs_json="$(gh api "repos/${repo}/actions/workflows/ci.yml/runs?event=push&branch=main&per_page=30" 2>/dev/null || true)"
[[ -n "$push_runs_json" ]] || emit_result "true" "$primary_website" "main push runs lookup failed (fail closed)"

parent_ok="$(
  jq -r --arg base_sha "$base_sha" '
    (.workflow_runs // [])
    | any(.event == "push" and .head_branch == "main" and .head_sha == $base_sha and .status == "completed" and .conclusion == "success")
  ' <<<"$push_runs_json" 2>/dev/null || echo "false"
)"
if [[ "$parent_ok" != "true" ]]; then
  emit_result "true" "$primary_website" "parent commit ${base_sha:0:12} has no passing push CI on main (fail closed)"
fi

push_candidates="$(
  jq -r --arg head_sha "$head_sha" '
    (.workflow_runs // [])
    | map(select(.event == "push" and .head_branch == "main" and .status == "completed" and .conclusion == "success" and .head_sha != $head_sha))
    | sort_by(.created_at) | reverse | .[:5]
    | .[] | "\(.id)\t\(.head_sha)"
  ' <<<"$push_runs_json" 2>/dev/null || true
)"

while IFS=$'\t' read -r cand_id cand_sha; do
  [[ -n "$cand_id" && -n "$cand_sha" ]] || continue
  run_full_code=false
  run_website_built=false
  if ! inspect_run_jobs "$cand_id"; then
    emit_result "true" "$primary_website" "prior push run ${cand_id} job lookup failed (fail closed)"
  fi
  if [[ "$run_full_code" != "true" ]]; then
    continue
  fi
  if ! ensure_commit "$cand_sha"; then
    emit_result "true" "$primary_website" "unable to fetch prior full-CI main commit ${cand_sha} (fail closed)"
  fi
  if ! delta_files="$(git diff --no-renames --name-only "$cand_sha" "$head_sha" 2>/dev/null)"; then
    emit_result "true" "true" "git diff failed against prior push run ${cand_id} (fail closed)"
  fi
  classify_files "$delta_files"
  if [[ "$list_empty" -eq 1 || "$list_code" == "false" ]]; then
    emit_result "false" "$primary_website" "docs-only push after passing full main CI run ${cand_id} (${cand_sha:0:12})"
  fi
  emit_result "true" "$primary_website" "changes since passing full main CI run ${cand_id} include code"
done <<<"$push_candidates"

emit_result "true" "$primary_website" "no reusable passing full push CI run on main (fail closed)"
