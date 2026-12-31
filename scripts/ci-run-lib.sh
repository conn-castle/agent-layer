#!/usr/bin/env bash
# Shared GitHub Actions ci.yml run and PR inspection for ci-changes.sh and
# verify-release-ci.sh. Source this file; it requires gh and jq. Every function
# returns non-zero on any API or JSON error so callers can fail closed.

# Jobs and steps that must all succeed for a ci.yml run to count as full code CI.
required_ci_jobs='[
  {"job": "verify (ubuntu-latest)", "steps": ["CI checks", "Scan release binaries for known vulnerable symbols"]},
  {"job": "verify (macos-latest)", "steps": ["CI checks"]},
  {"job": "Native Muse (ubuntu-latest)", "steps": ["Test real Muse with local provider and MCP fixtures"]},
  {"job": "Native Muse (macos-latest)", "steps": ["Test real Muse with local provider and MCP fixtures"]},
  {"job": "Benchmark companion contracts", "steps": ["Test pinned Pier with controlled fixtures"]}
]'

# Inspect a ci.yml run's jobs. Args: repo, run id.
# Sets run_full_code, run_doc_only, and run_website_built to true or false.
inspect_ci_run_jobs() {
  local repo="$1" run_id="$2" jobs_json parsed
  run_full_code=false
  run_doc_only=false
  run_website_built=false
  [[ -n "$run_id" ]] || return 1
  if ! jobs_json="$(gh api --paginate "repos/${repo}/actions/runs/${run_id}/jobs?per_page=100" 2>/dev/null)"; then
    echo "WARN: failed to query jobs for ci.yml run ${run_id}; failing closed" >&2
    return 1
  fi
  parsed="$(
    jq -rs --argjson required "$required_ci_jobs" '
      if all(.[]; type == "object" and (.jobs | type == "array")) then
        [.[].jobs[]] as $jobs
        | def has_job_steps($name; $steps):
            any($jobs[];
              .name == $name
              and .status == "completed"
              and .conclusion == "success"
              and ((.steps // []) as $s | all($steps[]; . as $req | any($s[]; .name == $req and .conclusion == "success")))
            );
          all($required[]; has_job_steps(.job; .steps)) as $full
        | (
            has_job_steps("verify (ubuntu-latest)"; ["Run doc-only verification checks"])
            and all($required[]; has_job_steps(.job; []))
          ) as $doc_only
        | has_job_steps("website-build"; ["Build published website"]) as $web
        | "\($full)|\($doc_only)|\($web)"
      else error("unexpected jobs response") end
    ' <<<"$jobs_json" 2>/dev/null
  )" || return 1
  IFS='|' read -r run_full_code run_doc_only run_website_built <<<"$parsed"
}

# Print when a PR's base branch last changed, or nothing if it never did.
# Args: repo, PR number.
pr_last_retarget_at() {
  local repo="$1" pr_number="$2" events_json
  events_json="$(gh api --paginate "repos/${repo}/issues/${pr_number}/events?per_page=100")" || return 1
  jq -rs '
    if all(.[]; type == "array") then
      [(add // [])[] | select(.event == "base_ref_changed") | .created_at]
      | if any(.[]; type != "string") then error("base_ref_changed event without created_at") else max // "" end
    else error("unexpected issue events response") end
  ' <<<"$events_json"
}

# Print the recent push-event ci.yml runs on main as JSON. Args: repo.
main_push_ci_runs() {
  gh api "repos/$1/actions/workflows/ci.yml/runs?event=push&branch=main&per_page=30" 2>/dev/null
}

# Print the newest five successful main push runs as "run_id<TAB>head_sha"
# lines. Args: main_push_ci_runs JSON, commit to exclude.
main_push_ci_candidates() {
  jq -r --arg exclude_sha "$2" '
    (.workflow_runs // [])
    | map(select(.event == "push" and .head_branch == "main" and .status == "completed" and .conclusion == "success" and .head_sha != $exclude_sha))
    | sort_by(.created_at) | reverse | .[:5]
    | .[] | "\(.id)\t\(.head_sha)"
  ' <<<"$1" 2>/dev/null
}
