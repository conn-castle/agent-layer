#!/usr/bin/env bash
# Shared by ci-changes.sh and verify-release-ci.sh. Both enable pipefail so
# failed GitHub requests invalidate even partially returned pages.

# Set run_full_code, run_doc_only and run_website_built for a ci.yml run.
inspect_ci_run_jobs() {
  local repo="$1" run_id="$2" parsed
  run_full_code=false run_doc_only=false run_website_built=false
  [[ -n "$run_id" ]] || return 1
  if ! parsed="$(
    gh api --paginate "repos/${repo}/actions/runs/${run_id}/jobs?per_page=100" |
      jq -rs '
        if length == 0 or any(.[]; (.jobs | type) != "array") then error("unexpected jobs response") else . end
        | [.[].jobs[] | select(.status == "completed" and .conclusion == "success")] as $jobs
        | def has_job_steps($name; $steps):
            any($jobs[]; .name == $name and
              ([(.steps // [])[] | select(.conclusion == "success") | .name] as $passed
               | ($steps - $passed) == []));
          [
            {job: "verify (ubuntu-latest)", steps: ["CI checks", "Scan release binaries for known vulnerable symbols"],
             docs: ["Run doc-only verification checks"]},
            {job: "verify (macos-latest)", steps: ["CI checks"]},
            {job: "Native Muse (ubuntu-latest)", steps: ["Test real Muse with local provider and MCP fixtures"]},
            {job: "Native Muse (macos-latest)", steps: ["Test real Muse with local provider and MCP fixtures"]},
            {job: "Benchmark companion contracts", steps: ["Test pinned Pier with controlled fixtures"]}
          ] as $required
        | [all($required[]; has_job_steps(.job; .steps)),
           all($required[]; has_job_steps(.job; .docs // [])),
           has_job_steps("website-build"; ["Build published website"])] | @tsv
      '
  )"; then
    echo "WARN: failed to inspect jobs for ci.yml run ${run_id}; failing closed" >&2
    return 1
  fi
  IFS=$'\t' read -r run_full_code run_doc_only run_website_built <<<"$parsed"
}

# Print the last PR base change, or nothing if the base never changed.
pr_last_retarget_at() {
  gh api --paginate "repos/$1/issues/$2/events?per_page=100" |
    jq -rs '
      if length == 0 or any(.[]; type != "array") then error("unexpected issue events response") else . end
      | [.[][] | select(.event == "base_ref_changed") | .created_at]
      | if any(.[]; type != "string") then error("base_ref_changed event without created_at") else max // "" end
    '
}

# List the newest five successful main pushes excluding $2. For push CI, the
# parent ($3) must also have passed somewhere in the full set of recent runs.
main_push_ci_candidates() {
  gh api "repos/$1/actions/workflows/ci.yml/runs?event=push&branch=main&per_page=30" |
    jq -r --arg head "$2" --arg parent "${3:-}" '
      .workflow_runs
      | map(select(.event == "push" and .head_branch == "main" and .status == "completed" and .conclusion == "success"))
      | if $parent != "" and all(.[]; .head_sha != $parent) then
          error("no passing push CI on main for parent " + $parent)
        else . end
      | map(select(.head_sha != $head)) | sort_by(.created_at) | reverse | .[:5][]
      | [.id, .head_sha] | @tsv
    '
}
