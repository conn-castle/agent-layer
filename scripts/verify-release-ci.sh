#!/usr/bin/env bash
# Verify that full CI (ci.yml) passed for a release commit on main.
#
# Accepts either:
#   1. A successful push-event ci.yml run on main for the exact commit SHA, OR
#   2. When push CI has not failed (push state is none or active), a clean-merge
#      exact-tree same-repo PR whose pull_request ci.yml run passed:
#      - The commit's merged PR has base=main and same-repo head (never a fork),
#      - Every PR associated with the PR head SHA (across all pages) targets main
#        (and for true merge commits, includes the candidate PR itself),
#      - git tree(commit) == git tree(pr_head_sha) (computed locally from git),
#      - commit^1 is an ancestor of pr_head_sha (main did not advance past PR),
#      - A successful pull_request ci.yml run exists for exact pr_head_sha,
#        pr_head_branch, same-repo head_repository, within [pr.created_at, pr.merged_at],
#        strictly after any base_ref_changed event on the PR, and targeting main when
#        pull_requests metadata is populated.
#
# Usage:
#   scripts/verify-release-ci.sh --commit <sha> --repo <owner/name> [--wait-active] [--push-wait-seconds N]
set -euo pipefail

die() {
  echo "ERROR: $*" >&2
  exit 1
}

commit=""
repo=""
wait_active=0
push_wait_seconds=0
push_poll_seconds=5

while [[ $# -gt 0 ]]; do
  case "$1" in
    --commit)
      [[ $# -ge 2 ]] || die "--commit requires a value"
      commit="$2"
      shift 2
      ;;
    --repo)
      [[ $# -ge 2 ]] || die "--repo requires a value"
      repo="$2"
      shift 2
      ;;
    --wait-active)
      wait_active=1
      shift
      ;;
    --push-wait-seconds)
      [[ $# -ge 2 ]] || die "--push-wait-seconds requires a value"
      push_wait_seconds="$2"
      shift 2
      ;;
    --push-poll-seconds)
      [[ $# -ge 2 ]] || die "--push-poll-seconds requires a value"
      push_poll_seconds="$2"
      shift 2
      ;;
    *)
      die "unknown argument: $1"
      ;;
  esac
done

[[ -n "${commit}" ]] || die "--commit is required"
[[ -n "${repo}" ]] || die "--repo is required"

command -v git >/dev/null 2>&1 || die "git is required"
command -v gh >/dev/null 2>&1 || die "gh is required"
command -v jq >/dev/null 2>&1 || die "jq is required"

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Inspect a completed ci.yml run's jobs and set run_full_code / run_doc_only.
# Fails closed on any API or JSON error.
inspect_ci_run_jobs() {
  local run_id="$1" jobs_json parsed
  run_full_code=false
  run_doc_only=false
  [[ -n "${run_id}" ]] || return 1
  if ! jobs_json="$(gh api --paginate "repos/${repo}/actions/runs/${run_id}/jobs?per_page=100" 2>/dev/null)"; then
    echo "WARN: failed to query jobs for ci.yml run ${run_id}; failing closed" >&2
    return 1
  fi
  if ! parsed="$(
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
        | (
            has_job_steps("verify (ubuntu-latest)"; ["Run doc-only verification checks"])
            and has_job_steps("verify (macos-latest)"; [])
            and has_job_steps("Native Muse (ubuntu-latest)"; [])
            and has_job_steps("Native Muse (macos-latest)"; [])
            and has_job_steps("Benchmark companion contracts"; [])
          ) as $doc_only
        | "\($full)|\($doc_only)"
      else "error" end
    ' <<<"${jobs_json}" 2>/dev/null
  )"; then
    return 1
  fi
  [[ "${parsed}" != "error" ]] || return 1
  IFS='|' read -r run_full_code run_doc_only <<<"${parsed}"
}

run_has_full_code_checks() {
  inspect_ci_run_jobs "$1" || return 1
  [[ "${run_full_code}" == "true" ]]
}

# Independently verify that a docs-only push on main sits on top of a prior
# main commit whose push CI executed all required full code checks, and that
# every file changed since that verified baseline is strictly docs-only.
verify_docs_only_push_baseline() {
  local target_commit="$1" push_runs_json candidates base_run_id base_sha
  if ! push_runs_json="$(gh api "repos/${repo}/actions/workflows/ci.yml/runs?event=push&branch=main&per_page=30" 2>/dev/null)"; then
    echo "WARN: failed to query main push CI history while verifying docs-only baseline; failing closed" >&2
    return 1
  fi
  if ! candidates="$(
    jq -r --arg target "${target_commit}" '
      (.workflow_runs // [])
      | map(select(
          .event == "push"
          and .head_branch == "main"
          and .status == "completed"
          and .conclusion == "success"
          and .head_sha != $target
        ))
      | sort_by(.created_at) | reverse | .[:5]
      | .[] | "\(.id)\t\(.head_sha)"
    ' <<<"${push_runs_json}" 2>/dev/null
  )"; then
    return 1
  fi
  while IFS=$'\t' read -r base_run_id base_sha; do
    [[ -n "${base_run_id}" && -n "${base_sha}" ]] || continue
    git cat-file -e "${base_sha}^{commit}" 2>/dev/null || continue
    git merge-base --is-ancestor "${base_sha}" "${target_commit}" 2>/dev/null || continue
    if run_has_full_code_checks "${base_run_id}" && \
       "${script_dir}/ci-changes.sh" --check-docs-only-diff --base-sha "${base_sha}" --head-sha "${target_commit}"; then
      return 0
    fi
  done <<<"${candidates}"
  return 1
}

push_run_certifies_release() {
  local run_id="$1"
  inspect_ci_run_jobs "${run_id}" || return 1
  if [[ "${run_full_code}" == "true" ]]; then
    return 0
  fi
  if [[ "${run_doc_only}" == "true" ]] && verify_docs_only_push_baseline "${commit}"; then
    return 0
  fi
  return 1
}

# Query push-event ci.yml runs on main for exact commit without --status
# (avoids GitHub's lagging server-side status index).
# Sets push_state to "success", "active", "completed", or "none",
# push_id to databaseId, and push_url to run URL.
check_push_ci() {
  local raw kind r_id r_url
  push_state="none"
  push_id=""
  push_url=""
  raw="$(
    gh run list \
      --repo "${repo}" \
      --workflow ci.yml \
      --event push \
      --branch main \
      --commit "${commit}" \
      --limit 100 \
      --json databaseId,status,conclusion,event,headBranch,headSha,url \
      --jq "
        map(select(.event == \"push\" and .headBranch == \"main\" and .headSha == \"${commit}\"))
        | ([.[] | select(.conclusion == \"success\") | \"success|\(.databaseId)|\(.url)\"]
          + [.[] | select(.status != \"completed\") | \"active|\(.databaseId)|\(.url)\"]
          + [.[] | select(.status == \"completed\" and .conclusion != \"success\") | \"failed|\(.databaseId)|\(.url)\"])
        | .[]"
  )"
  local has_active=0 active_id="" active_url="" has_failed=0
  while IFS='|' read -r kind r_id r_url; do
    [[ -n "${kind}" ]] || continue
    case "${kind}" in
      success)
        if push_run_certifies_release "${r_id}"; then
          push_state="success"
          push_id="${r_id}"
          push_url="${r_url}"
          return 0
        fi
        ;;
      active)
        if [[ "${has_active}" -eq 0 ]]; then
          has_active=1
          active_id="${r_id}"
          active_url="${r_url}"
        fi
        ;;
      failed)
        has_failed=1
        ;;
    esac
  done <<<"${raw}"
  if [[ "${has_active}" -eq 1 ]]; then
    push_state="active"
    push_id="${active_id}"
    push_url="${active_url}"
  elif [[ "${has_failed}" -eq 1 ]]; then
    push_state="completed"
  fi
}

# Check clean-merge exact-tree same-repo PR CI for commit.
# Sets pr_state to "success", "active", or "none", pr_number, pr_run_id, pr_run_url.
# Fails closed on any GitHub API lookup error (never substitutes empty arrays).
check_clean_merge_pr_ci() {
  pr_state="none"
  pr_number=""
  pr_run_id=""
  pr_run_url=""

  # Commit must have a parent on main (cannot verify first-parent ancestry on root commit).
  local first_parent release_tree
  first_parent="$(git rev-parse --verify "${commit}^1" 2>/dev/null || true)"
  [[ -n "${first_parent}" ]] || return 0
  release_tree="$(git rev-parse --verify "${commit}^{tree}" 2>/dev/null || true)"
  [[ -n "${release_tree}" ]] || return 0

  local pulls_json candidate_lines
  if ! pulls_json="$(gh api --paginate "repos/${repo}/commits/${commit}/pulls?per_page=100")"; then
    echo "WARN: failed to query associated PRs for commit ${commit}; skipping PR CI fast path" >&2
    return 0
  fi
  if ! candidate_lines="$(
    jq -rs --arg commit "${commit}" --arg repo "${repo}" '
      if all(.[]; type == "array") then
        (add // [])
        | .[]
        | select(
            .merged_at != null
            and .created_at != null
            and .merge_commit_sha == $commit
            and .base.ref == "main"
            and .base.repo.full_name == $repo
            and .head.repo.full_name == $repo
          )
        | "\(.number)\t\(.head.sha)\t\(.head.ref)\t\(.created_at)\t\(.merged_at)"
      else empty end
    ' <<<"${pulls_json}"
  )"; then
    return 0
  fi
  [[ -n "${candidate_lines}" ]] || return 0

  local cand_num cand_sha cand_branch cand_created_at cand_merged_at
  local pr_tree is_true_merge head_pulls_json head_pulls_ok events_json last_retarget_at runs_json run_match
  local r_state r_id r_url
  while IFS=$'\t' read -r cand_num cand_sha cand_branch cand_created_at cand_merged_at; do
    [[ -n "${cand_num}" && -n "${cand_sha}" && -n "${cand_branch}" && -n "${cand_created_at}" && -n "${cand_merged_at}" ]] || continue

    # Ensure PR head commit is locally available via standard refs/pull/<num>/head
    # so tree and ancestry are computed from local git.
    if ! git cat-file -e "${cand_sha}^{commit}" 2>/dev/null; then
      git fetch --no-tags --quiet origin "refs/pull/${cand_num}/head" 2>/dev/null || continue
      git cat-file -e "${cand_sha}^{commit}" 2>/dev/null || continue
    fi

    pr_tree="$(git rev-parse --verify "${cand_sha}^{tree}" 2>/dev/null || true)"
    [[ -n "${pr_tree}" && "${release_tree}" == "${pr_tree}" ]] || continue

    # Verify main did not advance past the PR head before merge.
    git merge-base --is-ancestor "${first_parent}" "${cand_sha}" 2>/dev/null || continue

    # Fail closed: fetch all pages of PRs sharing this head SHA and verify zero
    # target any branch other than main. For true merges (where cand_sha is on
    # main), GitHub includes all associated PRs (including closed/merged ones),
    # so require cand_num presence and allow empty workflow_runs[].pull_requests
    # (which GitHub clears after merge). For squash/rebase merges, GitHub's
    # commits/<cand_sha>/pulls omits closed PRs, so require positive PR
    # attribution in workflow_runs[].pull_requests (otherwise fall back to push CI).
    is_true_merge="false"
    if git merge-base --is-ancestor "${cand_sha}" "${commit}" 2>/dev/null; then
      is_true_merge="true"
    fi

    if ! head_pulls_json="$(gh api --paginate "repos/${repo}/commits/${cand_sha}/pulls?per_page=100")"; then
      echo "WARN: failed to query PRs for head commit ${cand_sha}; rejecting PR #${cand_num} candidate" >&2
      continue
    fi
    if ! head_pulls_ok="$(
      jq -rs --arg repo "${repo}" --argjson pr_num "${cand_num}" --argjson is_true_merge "${is_true_merge}" '
        if all(.[]; type == "array") then
          (add // []) as $all
          | (if $is_true_merge then
               ([$all[] | select(.number == $pr_num and .base.repo.full_name == $repo and .base.ref == "main")] | length) >= 1
             else true end)
          and (([$all[] | select(.base.repo.full_name == $repo and .base.ref != "main")] | length) == 0)
        else false end
      ' <<<"${head_pulls_json}"
    )"; then
      continue
    fi
    [[ "${head_pulls_ok}" == "true" ]] || continue

    # Fail closed: check all pages of PR issue events for base_ref_changed so an
    # older run created before a PR was retargeted to main cannot certify main's tree.
    if ! events_json="$(gh api --paginate "repos/${repo}/issues/${cand_num}/events?per_page=100")"; then
      echo "WARN: failed to query issue events for PR #${cand_num}; rejecting PR candidate" >&2
      continue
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
      ' <<<"${events_json}"
    )"; then
      continue
    fi
    [[ "${last_retarget_at}" != "INVALID" ]] || continue

    # Query pull_request ci.yml runs without server-side status filter (fail closed).
    if ! runs_json="$(gh api "repos/${repo}/actions/workflows/ci.yml/runs?event=pull_request&head_sha=${cand_sha}&per_page=100")"; then
      echo "WARN: failed to query pull_request ci.yml runs for ${cand_sha}; rejecting PR #${cand_num} candidate" >&2
      continue
    fi
    if ! run_match="$(
      jq -r \
        --arg head_sha "${cand_sha}" \
        --arg head_branch "${cand_branch}" \
        --arg repo "${repo}" \
        --argjson pr_num "${cand_num}" \
        --argjson is_true_merge "${is_true_merge}" \
        --arg pr_created_at "${cand_created_at}" \
        --arg pr_merged_at "${cand_merged_at}" \
        --arg last_retarget_at "${last_retarget_at}" '
        (.workflow_runs // [])
        | map(select(
            .event == "pull_request"
            and .head_sha == $head_sha
            and .head_branch == $head_branch
            and .head_repository.full_name == $repo
            and (.created_at | type == "string")
            and .created_at >= $pr_created_at
            and .created_at <= $pr_merged_at
            and ($last_retarget_at == "" or .created_at > $last_retarget_at)
            and (
              ([.pull_requests[] | select(.number == $pr_num and (.base.ref == null or .base.ref == "main"))] | length > 0)
              or ($is_true_merge and (.pull_requests | length == 0))
            )
          ))
        | ([.[] | select(.conclusion == "success") | "success|\(.id)|\(.html_url)"]
          + [.[] | select(.status != "completed") | "active|\(.id)|\(.html_url)"])
        | .[]
      ' <<<"${runs_json}"
    )"; then
      continue
    fi
    while IFS='|' read -r r_state r_id r_url; do
      [[ -n "${r_state}" ]] || continue
      if [[ "${r_state}" == "success" ]]; then
        if run_has_full_code_checks "${r_id}"; then
          pr_state="success"
          pr_number="${cand_num}"
          pr_run_id="${r_id}"
          pr_run_url="${r_url}"
          return 0
        fi
      elif [[ "${r_state}" == "active" && "${pr_state}" == "none" ]]; then
        pr_state="active"
        pr_number="${cand_num}"
        pr_run_id="${r_id}"
        pr_run_url="${r_url}"
      fi
    done <<<"${run_match}"
  done <<<"${candidate_lines}"
}

push_state=""
push_id=""
push_url=""
check_push_ci
if [[ "${push_state}" == "success" ]]; then
  echo "Using exact-commit push ci.yml: ${push_url}"
  exit 0
fi

# Never bypass a completed non-successful push CI run on main with older PR CI.
if [[ "${push_state}" == "completed" ]]; then
  die "Push-event ci.yml on main for commit ${commit} completed without succeeding; refusing to bypass failed push CI with PR CI."
fi

pr_state=""
pr_number=""
pr_run_id=""
pr_run_url=""
check_clean_merge_pr_ci
if [[ "${pr_state}" == "success" ]]; then
  # Re-check push CI so a push failure that finished during PR queries is never bypassed.
  check_push_ci
  if [[ "${push_state}" == "success" ]]; then
    echo "Using exact-commit push ci.yml: ${push_url}"
    exit 0
  fi
  if [[ "${push_state}" == "completed" ]]; then
    die "Push-event ci.yml on main for commit ${commit} completed without succeeding; refusing to bypass failed push CI with PR CI."
  fi
  echo "Using exact-tree same-repo PR #${pr_number} ci.yml: ${pr_run_url}"
  exit 0
fi

if [[ "${wait_active}" == "1" ]]; then
  if [[ "${push_state}" == "none" && "${pr_state}" == "active" ]]; then
    echo "Waiting for active exact-tree PR #${pr_number} CI run ${pr_run_id} for ${commit}."
    pr_watch_rc=0
    gh run watch --repo "${repo}" "${pr_run_id}" --exit-status || pr_watch_rc=$?
    conclusion="$(gh run view --repo "${repo}" "${pr_run_id}" --json conclusion --jq '.conclusion' 2>/dev/null || true)"
    check_push_ci
    if [[ "${push_state}" == "success" ]]; then
      echo "Using exact-commit push ci.yml: ${push_url}"
      exit 0
    fi
    if [[ "${push_state}" == "completed" ]]; then
      die "Push-event ci.yml on main for commit ${commit} completed without succeeding while waiting on PR CI."
    fi
    if [[ "${pr_watch_rc}" -eq 0 && "${conclusion}" == "success" ]] && run_has_full_code_checks "${pr_run_id}"; then
      echo "Using exact-tree same-repo PR #${pr_number} ci.yml: ${pr_run_url}"
      exit 0
    fi
    echo "PR CI run ${pr_run_id} concluded ${conclusion:-unknown} (rc=${pr_watch_rc}); falling back to push-event ci.yml." >&2
    pr_state="failed"
  fi

  if [[ "${push_state}" == "none" && "${push_wait_seconds}" -gt 0 ]]; then
    echo "Waiting up to ${push_wait_seconds}s for push-triggered ci.yml run for ${commit}."
    waited=0
    while [[ "${waited}" -lt "${push_wait_seconds}" ]]; do
      sleep "${push_poll_seconds}"
      waited=$((waited + push_poll_seconds))
      check_push_ci
      if [[ "${push_state}" == "success" ]]; then
        echo "Using exact-commit push ci.yml: ${push_url}"
        exit 0
      fi
      [[ "${push_state}" == "none" ]] || break
    done
  fi

  if [[ "${push_state}" == "active" ]]; then
    echo "Waiting for full push CI run ${push_id} for ${commit}."
    gh run watch --repo "${repo}" "${push_id}" --exit-status || true
    conclusion="$(gh run view --repo "${repo}" "${push_id}" --json conclusion --jq '.conclusion')"
    [[ "${conclusion}" == "success" ]] || die "CI verification ${push_id} concluded ${conclusion}"
    push_run_certifies_release "${push_id}" || die "CI verification ${push_id} did not run required full code checks (and no verified docs-only full-CI baseline was found)"
    echo "Using exact-commit push ci.yml: ${push_url}"
    exit 0
  fi
fi

die "No successful push-event ci.yml run on main (nor clean-merge exact-tree same-repo PR ci.yml run) exists for commit ${commit} (push=${push_state}, pr=${pr_state})."
