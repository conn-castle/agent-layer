# Security contracts for the declarative release and CI pipelines.

release_workflow_job() {
  local workflow="$1"
  local job="$2"
  awk -v job="$job" '
    $0 == "  " job ":" { capture = 1 }
    capture {
      if ($0 != "  " job ":" && /^  [^[:space:]]/) exit
      print
    }
  ' "$workflow"
}

release_workflow_step() {
  local job="$1"
  local step="$2"
  awk -v step="$step" '
    $0 == "      - name: " step { capture = 1 }
    capture {
      if ($0 != "      - name: " step && /^      - /) exit
      print
    }
  ' <<<"$job"
}

release_step_line() {
  local job="$1"
  local step="$2"
  awk -v step="$step" '$0 == "      - name: " step { print NR; exit }' <<<"$job"
}

release_workflow_run_script() {
  release_workflow_step "$1" "$2" | awk '
    /^        run: \|$/ { capture = 1; next }
    capture && /^          / { print substr($0, 11); next }
    capture && /^[[:space:]]*$/ { print ""; next }
    capture { exit }
  '
}

run_release_actor_guard_tests() {
  local workflow="$1" job_name job_body fixture step_script
  fixture=$(mktemp -d "$tmp_dir/actor-guard.XXXXXX")

  for job_name in release-readiness build-release build-website publish; do
    job_body=$(release_workflow_job "$workflow" "$job_name")
    step_script="$fixture/actor-${job_name}.sh"
    release_workflow_run_script "$job_body" "Verify authorized release actor and branch" >"$step_script"

    if [[ ! -s "$step_script" ]]; then
      fail "release-security: actor guard script is missing in $job_name"
      continue
    fi

    local rc=0
    if GITHUB_REF="refs/heads/main" GITHUB_ACTOR="nicholasjconn" GITHUB_TRIGGERING_ACTOR="nicholasjconn" \
       RELEASE_ACTORS="nicholasjconn, other-admin" \
       /bin/bash "$step_script" >"$fixture/ok-${job_name}.out" 2>&1; then
      pass "release-security: $job_name actor guard accepts allowlisted actor and triggering actor on main"
    else
      fail "release-security: $job_name actor guard rejected valid allowlisted actors"
      cat "$fixture/ok-${job_name}.out"
    fi

    local case_name ref actor trig allowed
    for case_name in wrong-branch unlisted-actor unlisted-triggering-actor substring-actor empty-allowlist empty-actor empty-triggering-actor; do
      ref="refs/heads/main"
      actor="nicholasjconn"
      trig="nicholasjconn"
      allowed="nicholasjconn"
      case "$case_name" in
        wrong-branch) ref="refs/heads/feature" ;;
        unlisted-actor) actor="contributor" ;;
        unlisted-triggering-actor) trig="contributor" ;;
        substring-actor) actor="nicholas"; trig="nicholas"; allowed="nicholasjconn" ;;
        empty-allowlist) allowed="" ;;
        empty-actor) actor="" ;;
        empty-triggering-actor) trig="" ;;
      esac
      rc=0
      GITHUB_REF="$ref" GITHUB_ACTOR="$actor" GITHUB_TRIGGERING_ACTOR="$trig" RELEASE_ACTORS="$allowed" \
        /bin/bash "$step_script" >"$fixture/${job_name}-${case_name}.out" 2>&1 || rc=$?
      if [[ "$rc" -ne 0 ]]; then
        pass "release-security: $job_name actor guard rejects $case_name"
      else
        fail "release-security: $job_name actor guard must reject $case_name"
      fi
    done
  done

  rm -rf "$fixture"
}

run_verify_release_ci_tests() {
  local script="$ROOT_DIR/scripts/verify-release-ci.sh"
  if [[ ! -x "$script" ]]; then
    fail "verify-release-ci: script missing or not executable"
    return
  fi

  local fixture repo_dir mock_bin
  fixture=$(mktemp -d "$tmp_dir/verify-ci.XXXXXX")
  repo_dir="$fixture/repo"
  mock_bin="$fixture/bin"
  mkdir -p "$repo_dir" "$mock_bin"

  # Build a real local git repository with:
  #   base -> pr_head -> clean_merge (tree == pr_head, first parent == base, ancestor OK)
  #   base -> extra_main -> skewed_merge (tree != pr_head and first parent not ancestor of pr_head)
  #   base -> squash_commit (tree == pr_head, first parent == base, ancestor OK)
  (
    cd "$repo_dir"
    git init -q --initial-branch=main
    git config user.name "Test"
    git config user.email "test@example.invalid"
    printf 'v1\n' > app.txt
    git add app.txt
    git commit -qm "base"
    base_sha="$(git rev-parse HEAD)"

    git checkout -qb release/v9.8.7
    printf 'v2\n' > app.txt
    git add app.txt
    git commit -qm "pr commit"
    pr_head_sha="$(git rev-parse HEAD)"

    git checkout -q main
    git merge -q --no-ff --no-edit release/v9.8.7
    clean_merge_sha="$(git rev-parse HEAD)"

    # Create a squash commit directly on base with the exact same tree as pr_head.
    git checkout -qb squash-main "$base_sha"
    printf 'v2\n' > app.txt
    git add app.txt
    git commit -qm "squash merge"
    squash_sha="$(git rev-parse HEAD)"

    # Create a skewed merge where main advanced before merging release/v9.8.7.
    git checkout -qb skewed-main "$base_sha"
    printf 'other\n' > other.txt
    git add other.txt
    git commit -qm "main advanced"
    git merge -q --no-ff --no-edit release/v9.8.7
    skewed_merge_sha="$(git rev-parse HEAD)"

    # Create a commit whose tree matches pr_head via revert, but main advanced so base is not ancestor.
    git checkout -qb moved-same-tree "$base_sha"
    printf 'temp\n' > temp.txt
    git add temp.txt
    git commit -qm "advance main"
    git rm -q temp.txt
    printf 'v2\n' > app.txt
    git add app.txt
    git commit -qm "same tree after main moved"
    moved_same_tree_sha="$(git rev-parse HEAD)"

    # Create a docs-only commit on top of clean_merge_sha to verify docs-only push baseline checks.
    git checkout -q main
    printf 'docs update\n' > README.md
    git add README.md
    git commit -qm "docs update on main"
    docs_after_clean_sha="$(git rev-parse HEAD)"

    printf '%s\n' "$base_sha" > "$fixture/base_sha"
    printf '%s\n' "$pr_head_sha" > "$fixture/pr_head_sha"
    printf '%s\n' "$clean_merge_sha" > "$fixture/clean_merge_sha"
    printf '%s\n' "$docs_after_clean_sha" > "$fixture/docs_after_clean_sha"
    printf '%s\n' "$squash_sha" > "$fixture/squash_sha"
    printf '%s\n' "$skewed_merge_sha" > "$fixture/skewed_merge_sha"
    printf '%s\n' "$moved_same_tree_sha" > "$fixture/moved_same_tree_sha"
  )

  local base_sha pr_head_sha clean_merge_sha docs_after_clean_sha squash_sha skewed_merge_sha moved_same_tree_sha
  base_sha="$(<"$fixture/base_sha")"
  pr_head_sha="$(<"$fixture/pr_head_sha")"
  clean_merge_sha="$(<"$fixture/clean_merge_sha")"
  docs_after_clean_sha="$(<"$fixture/docs_after_clean_sha")"
  squash_sha="$(<"$fixture/squash_sha")"
  skewed_merge_sha="$(<"$fixture/skewed_merge_sha")"
  moved_same_tree_sha="$(<"$fixture/moved_same_tree_sha")"
  mkdir -p "$fixture/jobs"

  cat >"$mock_bin/gh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$1 $2" == "run list" ]]; then
  shift 2
  repo="" workflow="" branch="" commit="" event="" status="" limit=20 fields="" jq_expr=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --repo) repo="$2" ;;
      --workflow) workflow="$2" ;;
      --branch) branch="$2" ;;
      --commit) commit="$2" ;;
      --event) event="$2" ;;
      --status) status="$2" ;;
      --limit) limit="$2" ;;
      --json) fields="$2" ;;
      --jq) jq_expr="$2" ;;
      *) echo "unexpected gh run list argument: $1" >&2; exit 2 ;;
    esac
    shift 2
  done
  if [[ -z "$repo" ]]; then
    echo "ERROR: --repo is required on gh run list" >&2
    exit 2
  fi
  if [[ -n "$status" ]]; then
    echo "ERROR: --status must not be used" >&2
    exit 2
  fi
  push_file="$TEST_PUSH_RUNS"
  if [[ -n "${TEST_PUSH_RUNS_AFTER_WATCH:-}" && -s "${TEST_WATCH_LOG}" ]]; then
    push_file="$TEST_PUSH_RUNS_AFTER_WATCH"
  fi
  jq --arg workflow "$workflow" --arg branch "$branch" --arg commit "$commit" \
     --arg event "$event" --argjson limit "$limit" --arg fields "$fields" '
    map(select(
      ($workflow == "" or .workflow == $workflow) and
      ($branch == "" or .headBranch == $branch) and
      ($commit == "" or .headSha == $commit) and
      ($event == "" or .event == $event)
    ))[:$limit]
    | map(if has("responseHeadSha") then .headSha = .responseHeadSha else . end)
    | map(if has("responseEvent") then .event = .responseEvent else . end)
    | map(if has("responseHeadBranch") then .headBranch = .responseHeadBranch else . end)
    | ($fields | split(",")) as $keys
    | map(with_entries(select(.key as $key | $keys | index($key))))
  ' "$push_file" | jq -r "$jq_expr"
  exit 0
fi

if [[ "$1 $2" == "run watch" ]]; then
  shift 2
  repo="" run_id="" exit_status=0
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --repo) repo="$2"; shift 2 ;;
      --exit-status) exit_status=1; shift ;;
      *) run_id="$1"; shift ;;
    esac
  done
  [[ -n "$repo" && -n "$run_id" && "$exit_status" -eq 1 ]] || { echo "invalid gh run watch args" >&2; exit 2; }
  printf 'watched:%s:%s\n' "$repo" "$run_id" >>"${TEST_WATCH_LOG}"
  if [[ "${TEST_WATCH_RC:-0}" -ne 0 ]]; then
    exit "${TEST_WATCH_RC}"
  fi
  exit 0
fi

if [[ "$1 $2" == "run view" ]]; then
  shift 2
  repo="" run_id=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --repo) repo="$2"; shift 2 ;;
      --json|--jq) shift 2 ;;
      *) run_id="$1"; shift ;;
    esac
  done
  [[ -n "$repo" && -n "$run_id" ]] || { echo "invalid gh run view args" >&2; exit 2; }
  echo "${TEST_WATCH_CONCLUSION:-success}"
  exit 0
fi

if [[ "$1" == "api" ]]; then
  shift
  if [[ "${1:-}" == "--paginate" ]]; then
    shift
  fi
  endpoint="$1"
  case "$endpoint" in
    *"/commits/"*"/pulls"*)
      if [[ "$endpoint" == *"/commits/${TEST_PR_HEAD_SHA}/pulls"* ]]; then
        if [[ "${TEST_FAIL_HEAD_PULLS:-0}" == "1" ]]; then
          echo "mock API failure on head pulls" >&2
          exit 1
        fi
        cat "$TEST_HEAD_PULLS"
      else
        if [[ "${TEST_FAIL_COMMIT_PULLS:-0}" == "1" ]]; then
          echo "mock API failure on commit pulls" >&2
          exit 1
        fi
        cat "$TEST_COMMIT_PULLS"
      fi
      ;;
    *"/issues/"*"/events"*)
      if [[ "${TEST_FAIL_EVENTS:-0}" == "1" ]]; then
        echo "mock API failure on issue events" >&2
        exit 1
      fi
      cat "$TEST_PR_EVENTS"
      ;;
    *"/actions/runs/"*"/jobs"*)
      if [[ "${TEST_FAIL_JOBS:-0}" == "1" ]]; then
        echo "mock API failure on run jobs" >&2
        exit 1
      fi
      run_id="${endpoint#*/actions/runs/}"
      run_id="${run_id%%/jobs*}"
      if [[ -f "${TEST_JOBS_DIR}/${run_id}.json" ]]; then
        cat "${TEST_JOBS_DIR}/${run_id}.json"
      else
        cat "$TEST_DEFAULT_JOBS"
      fi
      ;;
    *"/actions/workflows/ci.yml/runs?event=push"*)
      if [[ "${TEST_FAIL_PUSH_API:-0}" == "1" ]]; then
        echo "mock API failure on push runs" >&2
        exit 1
      fi
      cat "$TEST_PUSH_API_RUNS"
      ;;
    *"/actions/workflows/ci.yml/runs"*)
      if [[ "$endpoint" == *"status="* ]]; then
        echo "ERROR: status query param must not be used" >&2
        exit 2
      fi
      cat "$TEST_PR_RUNS"
      ;;
    *)
      echo "unexpected gh api endpoint: $endpoint" >&2
      exit 2
      ;;
  esac
  exit 0
fi
echo "unexpected gh invocation: $*" >&2
exit 2
EOF
  chmod +x "$mock_bin/gh"

  run_verify_case() {
    local name="$1" commit="$2" expected="$3" expected_out="$4"
    shift 4
    local extra_args=("$@")
    local rc=0
    : >"$fixture/watch.log"
    (
      cd "$repo_dir"
      PATH="$mock_bin:$PATH" \
        TEST_PUSH_RUNS="$fixture/push_runs.json" \
        TEST_PUSH_RUNS_AFTER_WATCH="${TEST_PUSH_RUNS_AFTER_WATCH:-}" \
        TEST_COMMIT_PULLS="$fixture/commit_pulls.json" \
        TEST_HEAD_PULLS="$fixture/head_pulls.json" \
        TEST_PR_EVENTS="$fixture/pr_events.json" \
        TEST_PR_RUNS="$fixture/pr_runs.json" \
        TEST_PUSH_API_RUNS="$fixture/push_api_runs.json" \
        TEST_JOBS_DIR="$fixture/jobs" \
        TEST_DEFAULT_JOBS="$fixture/jobs/default-full.json" \
        TEST_PR_HEAD_SHA="$pr_head_sha" \
        TEST_WATCH_LOG="$fixture/watch.log" \
        TEST_WATCH_RC="${TEST_WATCH_RC:-0}" \
        TEST_FAIL_COMMIT_PULLS="${TEST_FAIL_COMMIT_PULLS:-0}" \
        TEST_FAIL_HEAD_PULLS="${TEST_FAIL_HEAD_PULLS:-0}" \
        TEST_FAIL_EVENTS="${TEST_FAIL_EVENTS:-0}" \
        TEST_FAIL_JOBS="${TEST_FAIL_JOBS:-0}" \
        TEST_FAIL_PUSH_API="${TEST_FAIL_PUSH_API:-0}" \
        TEST_WATCH_CONCLUSION="${TEST_WATCH_CONCLUSION:-success}" \
        /bin/bash "$script" --commit "$commit" --repo "conn-castle/agent-layer" ${extra_args[@]+"${extra_args[@]}"}
    ) >"$fixture/$name.out" 2>"$fixture/$name.err" || rc=$?
    if [[ "$rc" -ne "$expected" ]]; then
      fail "verify-release-ci: $name exited $rc (expected $expected)"
      cat "$fixture/$name.out" "$fixture/$name.err"
    elif [[ -n "$expected_out" ]] && ! grep -Fq "$expected_out" "$fixture/$name.out"; then
      fail "verify-release-ci: $name output missing expected '$expected_out'"
      cat "$fixture/$name.out"
    else
      pass "verify-release-ci: $name"
    fi
  }

  local default_pr_runs default_commit_pulls default_head_pulls
  default_pr_runs=$(jq -cn --arg sha "$pr_head_sha" '{
    workflow_runs: [{
      id: 901, event: "pull_request", status: "completed", conclusion: "success",
      created_at: "2026-11-28T00:45:50Z",
      head_sha: $sha, head_branch: "release/v9.8.7",
      head_repository: { full_name: "conn-castle/agent-layer" },
      pull_requests: [], html_url: "https://example.invalid/runs/901"
    }]
  }')
  default_commit_pulls=$(jq -cn --arg merge "$clean_merge_sha" --arg head "$pr_head_sha" '[{
    number: 580, created_at: "2026-11-28T00:24:27Z", merged_at: "2026-11-28T01:01:48Z", merge_commit_sha: $merge,
    base: { ref: "main", repo: { full_name: "conn-castle/agent-layer" } },
    head: { ref: "release/v9.8.7", sha: $head, repo: { full_name: "conn-castle/agent-layer" } }
  }]')
  default_head_pulls="$default_commit_pulls"
  echo '[]' >"$fixture/pr_events.json"
  echo '{"workflow_runs":[]}' >"$fixture/push_api_runs.json"
  cat >"$fixture/jobs/default-full.json" <<'EOF'
{
  "jobs": [
    {"name": "verify (ubuntu-latest)", "status": "completed", "conclusion": "success", "steps": [
      {"name": "CI checks", "conclusion": "success"},
      {"name": "Scan release binaries for known vulnerable symbols", "conclusion": "success"}
    ]},
    {"name": "verify (macos-latest)", "status": "completed", "conclusion": "success", "steps": [
      {"name": "CI checks", "conclusion": "success"}
    ]},
    {"name": "Native Muse (ubuntu-latest)", "status": "completed", "conclusion": "success", "steps": [
      {"name": "Test real Muse with local provider and MCP fixtures", "conclusion": "success"}
    ]},
    {"name": "Native Muse (macos-latest)", "status": "completed", "conclusion": "success", "steps": [
      {"name": "Test real Muse with local provider and MCP fixtures", "conclusion": "success"}
    ]},
    {"name": "Benchmark companion contracts", "status": "completed", "conclusion": "success", "steps": [
      {"name": "Test pinned Pier with controlled fixtures", "conclusion": "success"}
    ]}
  ]
}
EOF
  cat >"$fixture/jobs/902.json" <<'EOF'
{
  "jobs": [
    {"name": "verify (ubuntu-latest)", "status": "completed", "conclusion": "success", "steps": [
      {"name": "Run doc-only verification checks", "conclusion": "success"},
      {"name": "CI checks", "conclusion": "skipped"}
    ]},
    {"name": "verify (macos-latest)", "status": "completed", "conclusion": "success", "steps": [
      {"name": "CI checks", "conclusion": "skipped"}
    ]},
    {"name": "Native Muse (ubuntu-latest)", "status": "completed", "conclusion": "success", "steps": []},
    {"name": "Native Muse (macos-latest)", "status": "completed", "conclusion": "success", "steps": []},
    {"name": "Benchmark companion contracts", "status": "completed", "conclusion": "success", "steps": []}
  ]
}
EOF
  cp "$fixture/jobs/902.json" "$fixture/jobs/802.json"

  # 1. Exact push CI passes (including after >20 failed runs).
  jq -cn --arg sha "$clean_merge_sha" '
    [range(25) | {databaseId: 1, workflow: "ci.yml", headBranch: "main", headSha: $sha, event: "push", status: "completed", conclusion: "failure", url: "https://example.invalid/fail"}] +
    [{databaseId: 534, workflow: "ci.yml", headBranch: "main", headSha: $sha, event: "push", status: "completed", conclusion: "success", url: "https://example.invalid/runs/534"}]
  ' >"$fixture/push_runs.json"
  echo '[]' >"$fixture/commit_pulls.json"
  echo '[]' >"$fixture/head_pulls.json"
  echo '{"workflow_runs":[]}' >"$fixture/pr_runs.json"
  run_verify_case "push-success-after-20" "$clean_merge_sha" 0 "Using exact-commit push ci.yml: https://example.invalid/runs/534"

  # 2. Push response mismatch rejected when no PR matches.
  jq -cn --arg sha "$clean_merge_sha" '[{
    databaseId: 534, workflow: "ci.yml", headBranch: "main", headSha: $sha, event: "push",
    responseEvent: "pull_request", status: "completed", conclusion: "success", url: "https://example.invalid/runs/534"
  }]' >"$fixture/push_runs.json"
  run_verify_case "push-response-event-mismatch" "$clean_merge_sha" 1 ""

  # 3. Clean merge exact-tree same-repo PR passes when push CI has not finished yet.
  echo '[]' >"$fixture/push_runs.json"
  printf '%s\n' "$default_commit_pulls" >"$fixture/commit_pulls.json"
  printf '%s\n' "$default_head_pulls" >"$fixture/head_pulls.json"
  printf '%s\n' "$default_pr_runs" >"$fixture/pr_runs.json"
  run_verify_case "clean-merge-pr-success" "$clean_merge_sha" 0 "Using exact-tree same-repo PR #580 ci.yml: https://example.invalid/runs/901"

  # 4. Failed post-merge push CI on main is NOT bypassed by green PR CI.
  jq -cn --arg sha "$clean_merge_sha" '[{
    databaseId: 535, workflow: "ci.yml", headBranch: "main", headSha: $sha, event: "push",
    status: "completed", conclusion: "failure", url: "https://example.invalid/runs/535"
  }]' >"$fixture/push_runs.json"
  run_verify_case "reject-failed-push-ci-despite-green-pr" "$clean_merge_sha" 1 ""
  echo '[]' >"$fixture/push_runs.json"

  # 5. Squash merge with identical tree & ancestor requires positive PR attribution when head_pulls omits closed PRs.
  jq -cn --arg merge "$squash_sha" --arg head "$pr_head_sha" '[{
    number: 581, created_at: "2026-11-28T00:24:27Z", merged_at: "2026-11-28T01:01:48Z", merge_commit_sha: $merge,
    base: { ref: "main", repo: { full_name: "conn-castle/agent-layer" } },
    head: { ref: "release/v9.8.7", sha: $head, repo: { full_name: "conn-castle/agent-layer" } }
  }]' >"$fixture/commit_pulls.json"
  echo '[]' >"$fixture/head_pulls.json"
  run_verify_case "reject-unattributed-squash-pr" "$squash_sha" 1 ""
  jq '.workflow_runs[0].pull_requests = [{number: 581, base: {ref: "main"}}]' <<<"$default_pr_runs" >"$fixture/pr_runs.json"
  run_verify_case "clean-squash-pr-attributed-success" "$squash_sha" 0 "Using exact-tree same-repo PR #581 ci.yml: https://example.invalid/runs/901"

  # Restore default head pulls and PR runs for remaining cases.
  printf '%s\n' "$default_head_pulls" >"$fixture/head_pulls.json"
  printf '%s\n' "$default_pr_runs" >"$fixture/pr_runs.json"

  # 6. Fork PR is rejected even with matching tree and green run.
  jq '.[0].head.repo.full_name = "attacker/agent-layer"' <<<"$default_commit_pulls" >"$fixture/commit_pulls.json"
  run_verify_case "reject-fork-pr" "$clean_merge_sha" 1 ""

  # 7. Skewed merge (tree != PR head, main advanced) is rejected.
  jq -cn --arg merge "$skewed_merge_sha" --arg head "$pr_head_sha" '[{
    number: 582, created_at: "2026-11-28T00:24:27Z", merged_at: "2026-11-28T01:01:48Z", merge_commit_sha: $merge,
    base: { ref: "main", repo: { full_name: "conn-castle/agent-layer" } },
    head: { ref: "release/v9.8.7", sha: $head, repo: { full_name: "conn-castle/agent-layer" } }
  }]' >"$fixture/commit_pulls.json"
  run_verify_case "reject-skewed-merge" "$skewed_merge_sha" 1 ""

  # 8. Same tree after main moved (first parent not ancestor of PR head) is rejected (with matching head_pulls to isolate ancestry check).
  jq -cn --arg merge "$moved_same_tree_sha" --arg head "$pr_head_sha" '[{
    number: 583, created_at: "2026-11-28T00:24:27Z", merged_at: "2026-11-28T01:01:48Z", merge_commit_sha: $merge,
    base: { ref: "main", repo: { full_name: "conn-castle/agent-layer" } },
    head: { ref: "release/v9.8.7", sha: $head, repo: { full_name: "conn-castle/agent-layer" } }
  }]' >"$fixture/commit_pulls.json"
  cp "$fixture/commit_pulls.json" "$fixture/head_pulls.json"
  run_verify_case "reject-main-advanced-before-merge" "$moved_same_tree_sha" 1 ""
  printf '%s\n' "$default_head_pulls" >"$fixture/head_pulls.json"

  # 9. Ambiguous PR targeting non-main branch sharing same head_sha is rejected (including on page 2).
  printf '%s\n' "$default_commit_pulls" >"$fixture/commit_pulls.json"
  jq '. + [{number: 599, base: { ref: "other-branch", repo: { full_name: "conn-castle/agent-layer" } }}]' <<<"$default_head_pulls" >"$fixture/head_pulls.json"
  run_verify_case "reject-ambiguous-non-main-pr" "$clean_merge_sha" 1 ""

  printf '%s\n%s\n' "$default_head_pulls" '[{"number":600,"base":{"ref":"other-branch","repo":{"full_name":"conn-castle/agent-layer"}}}]' >"$fixture/head_pulls.json"
  run_verify_case "reject-paginated-non-main-pr" "$clean_merge_sha" 1 ""

  # 10. API failures fail closed (never substitute empty array).
  printf '%s\n' "$default_head_pulls" >"$fixture/head_pulls.json"
  TEST_FAIL_HEAD_PULLS=1 run_verify_case "reject-head-pulls-api-failure" "$clean_merge_sha" 1 ""
  TEST_FAIL_COMMIT_PULLS=1 run_verify_case "reject-commit-pulls-api-failure" "$clean_merge_sha" 1 ""
  TEST_FAIL_EVENTS=1 run_verify_case "reject-events-api-failure" "$clean_merge_sha" 1 ""

  # 11. Retargeted PR: run created before base_ref_changed or malformed event is rejected; run after is accepted.
  echo '[{"event":"base_ref_changed","created_at":"2026-11-28T00:50:00Z"}]' >"$fixture/pr_events.json"
  run_verify_case "reject-retargeted-pr-older-run" "$clean_merge_sha" 1 ""
  echo '[{"event":"base_ref_changed","created_at":null}]' >"$fixture/pr_events.json"
  run_verify_case "reject-malformed-retarget-event" "$clean_merge_sha" 1 ""
  echo '[{"event":"base_ref_changed","created_at":"2026-11-28T00:30:00Z"}]' >"$fixture/pr_events.json"
  run_verify_case "accept-retargeted-pr-newer-run" "$clean_merge_sha" 0 "Using exact-tree same-repo PR #580 ci.yml: https://example.invalid/runs/901"
  echo '[]' >"$fixture/pr_events.json"

  # 12. PR run whose populated pull_requests entry targets another base or ran before PR creation is rejected.
  jq '.workflow_runs[0].pull_requests = [{number: 580, base: {ref: "other"}}]' <<<"$default_pr_runs" >"$fixture/pr_runs.json"
  run_verify_case "reject-pr-run-non-main-base" "$clean_merge_sha" 1 ""
  jq '.workflow_runs[0].created_at = "2026-11-28T00:10:00Z"' <<<"$default_pr_runs" >"$fixture/pr_runs.json"
  run_verify_case "reject-pr-run-before-pr-created" "$clean_merge_sha" 1 ""

  # 13. PR CI run from a fork head_repository or failed conclusion is rejected.
  jq '.workflow_runs[0].head_repository.full_name = "attacker/agent-layer"' <<<"$default_pr_runs" >"$fixture/pr_runs.json"
  run_verify_case "reject-fork-ci-run" "$clean_merge_sha" 1 ""
  jq '.workflow_runs[0].conclusion = "failure"' <<<"$default_pr_runs" >"$fixture/pr_runs.json"
  run_verify_case "reject-failed-pr-ci" "$clean_merge_sha" 1 ""

  # 14. --wait-active waits on active PR CI when push CI is absent; falls back to push CI if PR CI fails.
  jq '.workflow_runs[0].status = "in_progress" | .workflow_runs[0].conclusion = null' <<<"$default_pr_runs" >"$fixture/pr_runs.json"
  run_verify_case "wait-active-pr-ci-success" "$clean_merge_sha" 0 "Using exact-tree same-repo PR #580 ci.yml: https://example.invalid/runs/901" --wait-active
  if grep -Fxq "watched:conn-castle/agent-layer:901" "$fixture/watch.log"; then
    pass "verify-release-ci: --wait-active watched active PR CI run with --repo"
  else
    fail "verify-release-ci: expected --wait-active to watch active PR CI run 901"
    cat "$fixture/watch.log"
  fi

  jq -cn --arg sha "$clean_merge_sha" '[{
    databaseId: 777, workflow: "ci.yml", headBranch: "main", headSha: $sha, event: "push",
    status: "completed", conclusion: "success", url: "https://example.invalid/runs/777"
  }]' >"$fixture/push_runs_after_watch.json"
  TEST_WATCH_RC=1 TEST_WATCH_CONCLUSION="failure" TEST_PUSH_RUNS_AFTER_WATCH="$fixture/push_runs_after_watch.json" \
    run_verify_case "wait-active-pr-fails-fallback-push-success" "$clean_merge_sha" 0 "Using exact-commit push ci.yml: https://example.invalid/runs/777" --wait-active

  # 15. Docs-only PR CI run (skipped full code checks) must NOT certify a release while push CI is pending.
  echo '[]' >"$fixture/push_runs.json"
  printf '%s\n' "$default_commit_pulls" >"$fixture/commit_pulls.json"
  printf '%s\n' "$default_head_pulls" >"$fixture/head_pulls.json"
  jq '.workflow_runs[0].id = 902' <<<"$default_pr_runs" >"$fixture/pr_runs.json"
  run_verify_case "reject-docs-only-pr-ci" "$clean_merge_sha" 1 ""

  # 16. Jobs API failure fails closed on both push and PR CI checks.
  printf '%s\n' "$default_pr_runs" >"$fixture/pr_runs.json"
  TEST_FAIL_JOBS=1 run_verify_case "reject-jobs-api-failure" "$clean_merge_sha" 1 ""

  # 17. Docs-only push CI on main without a full-CI baseline covering all code changes is rejected.
  jq -cn --arg sha "$docs_after_clean_sha" '[{
    databaseId: 802, workflow: "ci.yml", headBranch: "main", headSha: $sha, event: "push",
    status: "completed", conclusion: "success", url: "https://example.invalid/runs/802"
  }]' >"$fixture/push_runs.json"
  echo '[]' >"$fixture/commit_pulls.json"
  echo '[]' >"$fixture/head_pulls.json"
  echo '{"workflow_runs":[]}' >"$fixture/pr_runs.json"
  jq -cn --arg sha "$base_sha" '{workflow_runs:[{
    id: 530, event: "push", status: "completed", conclusion: "success",
    created_at: "2026-11-28T00:10:00Z", head_branch: "main", head_sha: $sha
  }]}' >"$fixture/push_api_runs.json"
  run_verify_case "reject-docs-only-push-with-unverified-code-since-baseline" "$docs_after_clean_sha" 1 ""

  # 18. Docs-only push CI on main whose full-CI ancestor differs only in docs is accepted.
  jq -cn --arg sha "$clean_merge_sha" '{workflow_runs:[{
    id: 534, event: "push", status: "completed", conclusion: "success",
    created_at: "2026-11-28T01:05:00Z", head_branch: "main", head_sha: $sha
  }]}' >"$fixture/push_api_runs.json"
  run_verify_case "accept-docs-only-push-with-verified-full-baseline" "$docs_after_clean_sha" 0 "Using exact-commit push ci.yml: https://example.invalid/runs/802"

  rm -rf "$fixture"
}

run_ci_changes_tests() {
  local script="$ROOT_DIR/scripts/ci-changes.sh"
  local fixture repo_dir mock_bin
  fixture=$(mktemp -d "$tmp_dir/ci-changes.XXXXXX")
  repo_dir="$fixture/repo"
  mock_bin="$fixture/bin"
  mkdir -p "$repo_dir" "$mock_bin" "$fixture/jobs"

  (
    cd "$repo_dir"
    git init -q --initial-branch=main
    git config user.name "Test"
    git config user.email "test@example.invalid"
    commit() { git add -A && git commit -qm "$1"; }

    mkdir -p docs site/docs site/static/deepswe-planner/app internal/templates/migrations
    printf 'base\n' > app.go
    printf '# Readme\n' > README.md
    printf '# Changelog\n' > CHANGELOG.md
    printf 'init\n' > docs/init.md
    printf 'init\n' > site/docs/init.mdx
    commit "base"

    git checkout -qb pr-docs main
    printf 'guide\n' > docs/guide.md
    printf 'updated\n' >> README.md
    commit "docs only"

    git checkout -qb pr-site main
    printf 'upgrades\n' > site/docs/upgrades.mdx
    commit "website docs"

    # Planner UI assets are covered by Go tests, so they count as code.
    git checkout -qb pr-planner main
    printf 'console.log(1)\n' > site/static/deepswe-planner/app/app.js
    commit "planner change"

    git checkout -qb pr-manifest main
    printf '{}\n' > internal/templates/migrations/1.9.7.json
    commit "migration manifest"

    # Code PR, then a docs-only follow-up, a website follow-up, and a docs
    # follow-up on top of code that no full CI run has covered.
    git checkout -qb pr-followup main
    printf 'code change\n' >> app.go
    printf 'changelog\n' >> CHANGELOG.md
    commit "code and changelog"
    git tag followup-code
    printf 'evidence\n' > docs/evidence.md
    commit "docs evidence followup"
    git tag followup-docs
    printf 'more changelog\n' >> CHANGELOG.md
    commit "changelog followup"
    git tag followup-changelog
    printf 'more code\n' >> app.go
    commit "second code change"
    printf 'doc tweak\n' >> docs/evidence.md
    commit "doc tweak after untested code"

    # Renames must not hide the deleted source path behind a docs destination.
    git checkout -qb pr-rename-go main
    git mv app.go docs/app.md
    commit "rename go file into docs"

    git checkout -qb pr-rename-site main
    git mv site/docs/init.mdx docs/moved-init.md
    commit "rename site file into docs"

    # Source files under docs/ or site/ are not documentation.
    git checkout -qb pr-add-docs-go main
    mkdir -p docs/example
    printf 'package main\nfunc main() {}\n' > docs/example/main.go
    commit "add go file under docs"

    git checkout -qb pr-add-site-go main
    mkdir -p site/tools
    printf 'package tools\n' > site/tools/check_test.go
    commit "add go test under site"

    # Release script changes trigger macOS release dry-run checks.
    git checkout -qb pr-release-script main
    mkdir -p scripts
    printf '#!/usr/bin/env bash\n' > scripts/build-release.sh
    commit "edit release build script"

    # Simulate main advancing after followup-code branched off.
    git checkout -qb main-moved main
    printf 'main moved\n' > other.go
    commit "main advanced"
  )

  sha() { git -C "$repo_dir" rev-parse "$1"; }
  local base_sha code_sha
  base_sha="$(sha main)"
  code_sha="$(sha followup-code)"

  cat >"$mock_bin/gh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$1" == "api" ]]; then
  shift
  if [[ "${1:-}" == "--paginate" ]]; then
    shift
  fi
  endpoint="$1"
  if [[ "${TEST_FAIL_GH:-0}" == "1" ]]; then
    echo "mock API failure" >&2
    exit 1
  fi
  case "$endpoint" in
    *"/issues/"*"/events"*)
      if [[ "${TEST_FAIL_PARTIAL_EVENTS:-0}" == "1" ]]; then
        printf '[]\n'
        echo "mock pagination failure on page 2" >&2
        exit 1
      fi
      cat "$TEST_FIXTURE/pr_events.json"
      ;;
    *"/actions/workflows/ci.yml/runs?event=push"*) cat "$TEST_FIXTURE/push_runs.json" ;;
    *"/actions/workflows/ci.yml/runs?event=pull_request"*)
      if [[ -n "${TEST_EXPECT_PR_BRANCH_QUERY:-}" && "$endpoint" != *"branch=${TEST_EXPECT_PR_BRANCH_QUERY}&"* ]]; then
        echo "expected branch=${TEST_EXPECT_PR_BRANCH_QUERY} in $endpoint" >&2
        exit 2
      fi
      cat "$TEST_FIXTURE/pr_runs.json"
      ;;
    *"/actions/runs/"*"/jobs"*)
      run_id="${endpoint#*/actions/runs/}"
      cat "$TEST_FIXTURE/jobs/${run_id%%/jobs*}.json"
      ;;
    *) echo "unexpected gh api endpoint: $endpoint" >&2; exit 2 ;;
  esac
  exit 0
fi
echo "unexpected gh invocation: $*" >&2
exit 2
EOF
  # Fails the Nth `git diff` call when TEST_FAIL_GIT_DIFF_CALL=N.
  cat >"$mock_bin/git" <<EOF
#!/usr/bin/env bash
set -euo pipefail
if [[ "\${1:-}" == "diff" && -n "\${TEST_FAIL_GIT_DIFF_CALL:-}" ]]; then
  count_file="\$TEST_FIXTURE/git-diff-count"
  count=\$((\$(cat "\$count_file" 2>/dev/null || echo 0) + 1))
  printf '%s' "\$count" >"\$count_file"
  if [[ "\$count" -eq "\${TEST_FAIL_GIT_DIFF_CALL}" ]]; then
    echo "fatal: simulated git diff failure" >&2
    exit 128
  fi
fi
exec "$(command -v git)" "\$@"
EOF
  chmod +x "$mock_bin/gh" "$mock_bin/git"

  # Run 101 passed full code and website CI; run 102 only ran docs-only checks.
  cat >"$fixture/jobs/101.json" <<'EOF'
{
  "jobs": [
    {"name": "verify (ubuntu-latest)", "status": "completed", "conclusion": "success", "steps": [
      {"name": "CI checks", "conclusion": "success"},
      {"name": "Scan release binaries for known vulnerable symbols", "conclusion": "success"}
    ]},
    {"name": "verify (macos-latest)", "status": "completed", "conclusion": "success", "steps": [
      {"name": "CI checks", "conclusion": "success"}
    ]},
    {"name": "Native Muse (ubuntu-latest)", "status": "completed", "conclusion": "success", "steps": [
      {"name": "Test real Muse with local provider and MCP fixtures", "conclusion": "success"}
    ]},
    {"name": "Native Muse (macos-latest)", "status": "completed", "conclusion": "success", "steps": [
      {"name": "Test real Muse with local provider and MCP fixtures", "conclusion": "success"}
    ]},
    {"name": "Benchmark companion contracts", "status": "completed", "conclusion": "success", "steps": [
      {"name": "Test pinned Pier with controlled fixtures", "conclusion": "success"}
    ]},
    {"name": "website-build", "status": "completed", "conclusion": "success", "steps": [
      {"name": "Build published website", "conclusion": "success"}
    ]}
  ]
}
EOF
  cat >"$fixture/jobs/102.json" <<'EOF'
{
  "jobs": [
    {"name": "verify (ubuntu-latest)", "status": "completed", "conclusion": "success", "steps": [
      {"name": "CI checks", "conclusion": "skipped"},
      {"name": "Run doc-only verification checks", "conclusion": "success"}
    ]},
    {"name": "verify (macos-latest)", "status": "completed", "conclusion": "success", "steps": [
      {"name": "CI checks", "conclusion": "skipped"}
    ]}
  ]
}
EOF

  # Args: conclusion and created_at of the push CI run for the main tip.
  write_push_runs() {
    jq -cn --arg sha "$base_sha" --arg conclusion "$1" --arg created_at "$2" '{workflow_runs:[{
      id: 101, event: "push", status: "completed", conclusion: $conclusion,
      created_at: $created_at, head_branch: "main", head_sha: $sha
    }]}' >"$fixture/push_runs.json"
  }
  # Args: id of the successful PR CI run for the follow-up PR's first commit.
  write_pr_runs() {
    jq -cn --arg sha "$code_sha" --argjson id "$1" '{workflow_runs:[{
      id: $id, event: "pull_request", status: "completed", conclusion: "success",
      created_at: "2026-12-01T01:00:00Z", head_branch: "pr-followup", head_sha: $sha,
      head_repository: { full_name: "conn-castle/agent-layer" },
      pull_requests: [{ number: 700, base: { ref: "main" } }]
    }]}' >"$fixture/pr_runs.json"
  }

  # Args: case name, wanted code, wanted website, then ci-changes.sh arguments.
  run_ci_case() {
    local name="$1" want_code="$2" want_web="$3"
    shift 3
    local out_file="$fixture/${name}.out"
    rm -f "$fixture/git-diff-count"
    (
      cd "$repo_dir"
      PATH="$mock_bin:$PATH" TEST_FIXTURE="$fixture" \
        "$script" --repo conn-castle/agent-layer --base-sha "$base_sha" "$@"
    ) >"$out_file" 2>"$fixture/${name}.err"
    local got_code got_web got_rel
    got_code="$(awk -F= '$1=="code"{print $2}' "$out_file")"
    got_web="$(awk -F= '$1=="website"{print $2}' "$out_file")"
    got_rel="$(awk -F= '$1=="release_script"{print $2}' "$out_file")"
    if [[ "$got_code" == "$want_code" && "$got_web" == "$want_web" && ( -z "${WANT_RELEASE_SCRIPT:-}" || "$got_rel" == "$WANT_RELEASE_SCRIPT" ) ]]; then
      pass "ci-changes: $name (code=$got_code website=$got_web release_script=$got_rel)"
    else
      fail "ci-changes: $name got code=$got_code website=$got_web release_script=$got_rel (want code=$want_code website=$want_web release_script=${WANT_RELEASE_SCRIPT:-any})"
      cat "$out_file" "$fixture/${name}.err"
    fi
  }
  # Args: case name, wanted code, wanted website, PR head ref.
  run_pr_case() {
    run_ci_case "$1" "$2" "$3" --event pull_request --head-sha "$(sha "$4")"
  }
  # Same, for a same-repo follow-up commit on PR 700; extra arguments override.
  run_followup_case() {
    local name="$1" want_code="$2" want_web="$3" ref="$4"
    shift 4
    run_ci_case "$name" "$want_code" "$want_web" --event pull_request --head-sha "$(sha "$ref")" \
      --pr-number 700 --pr-head-ref pr-followup --pr-head-repo conn-castle/agent-layer \
      --pr-base-ref main --pr-created-at "2026-12-01T00:30:00Z" "$@"
  }

  echo '[]' >"$fixture/pr_events.json"
  write_push_runs success "2026-12-01T00:00:00Z"
  write_pr_runs 101

  # Whole-PR classification.
  WANT_RELEASE_SCRIPT=false run_pr_case "pr-pure-docs" false false pr-docs
  run_pr_case "pr-website-docs" false true pr-site
  run_pr_case "pr-planner-asset" true true pr-planner
  WANT_RELEASE_SCRIPT=false run_pr_case "pr-migration-manifest" true false pr-manifest
  WANT_RELEASE_SCRIPT=true run_pr_case "pr-release-script" true false pr-release-script
  run_pr_case "pr-rename-go-into-docs" true false pr-rename-go
  run_pr_case "pr-rename-site-into-docs" false true pr-rename-site
  run_pr_case "pr-add-docs-go" true false pr-add-docs-go
  run_pr_case "pr-add-site-go" true true pr-add-site-go

  # Follow-up commits reuse the passing full PR CI run only for docs-only deltas.
  run_followup_case "pr-followup-docs-only" false false followup-docs
  run_followup_case "pr-followup-changelog" false true followup-changelog
  run_followup_case "pr-followup-after-untested-code" true true pr-followup
  run_followup_case "pr-followup-fork-fail-closed" true true followup-docs --pr-head-repo fork/agent-layer
  TEST_FAIL_GH=1 run_followup_case "pr-followup-api-error" true true followup-docs
  TEST_FAIL_PARTIAL_EVENTS=1 run_followup_case "pr-followup-partial-events-pagination-fail-closed" true true followup-docs

  # Empty pull_requests array cannot prove current-PR/main attribution.
  jq '.workflow_runs[0].pull_requests = []' "$fixture/pr_runs.json" >"$fixture/pr_runs.tmp" && mv "$fixture/pr_runs.tmp" "$fixture/pr_runs.json"
  run_followup_case "pr-followup-empty-pull-requests-fail-closed" true true followup-docs
  write_pr_runs 101

  # Special characters in branch names are URL-encoded in the GitHub API query.
  jq '.workflow_runs[0].head_branch = "feat/docs+fix#1"' "$fixture/pr_runs.json" >"$fixture/pr_runs.tmp" && mv "$fixture/pr_runs.tmp" "$fixture/pr_runs.json"
  TEST_EXPECT_PR_BRANCH_QUERY="feat%2Fdocs%2Bfix%231" run_followup_case "pr-followup-url-encoded-branch" false false followup-docs --pr-head-ref "feat/docs+fix#1"
  write_pr_runs 101

  # Main advanced past prior PR run's ancestry (base_sha not ancestor of cand_sha) fails closed.
  run_followup_case "pr-followup-main-moved" true true followup-docs --base-sha "$(sha main-moved)"

  # Tested merge tree (--diff-target) differs in code from prior run even when raw head delta is docs-only.
  run_followup_case "pr-followup-merge-tree-code-diff-fail-closed" true true followup-docs --diff-target "$(sha pr-followup)"

  echo '[{"event":"base_ref_changed","created_at":"2026-12-01T01:30:00Z"}]' >"$fixture/pr_events.json"
  run_followup_case "pr-followup-retargeted" true true followup-docs
  echo '[]' >"$fixture/pr_events.json"

  write_pr_runs 102
  run_followup_case "pr-followup-skipped-prior-run" true true followup-docs
  write_pr_runs 101

  # Any git diff failure (primary or reuse delta) fails closed.
  TEST_FAIL_GIT_DIFF_CALL=1 run_pr_case "primary-diff-error-fail-closed" true true pr-docs
  TEST_FAIL_GIT_DIFF_CALL=2 run_followup_case "pr-followup-diff-error-fail-closed" true true followup-docs

  # Docs-only pushes to main skip code checks only when the parent passed push CI.
  run_ci_case "push-docs-only-after-green-main" false false --event push --head-sha "$(sha pr-docs)"
  write_push_runs failure "2026-12-01T00:00:00Z"
  run_ci_case "push-docs-only-after-red-main-fail-closed" true false --event push --head-sha "$(sha pr-docs)"

  rm -rf "$fixture"
}

run_publish_website_update_tests() {
  local fixture="$tmp_dir/publish-website" expected
  local web="$fixture/agent-layer-web"
  mkdir -p "$fixture/scripts" "$fixture/bin" "$fixture/website-update"
  release_workflow_run_script "$1" "Stage website update for publication" >"$fixture/stage.sh"
  release_workflow_run_script "$1" "Commit and push website update" >"$fixture/push.sh"
  cp "$ROOT_DIR/scripts/publish-website-update.sh" "$fixture/scripts/"
  printf 'import os, sys\nsys.exit("WEB_PUSH_TOKEN" in os.environ)\n' >"$fixture/scripts/check-website-assets.py"
  printf '#!/bin/sh\n[ -z "${WEB_PUSH_TOKEN+set}" ] || exit 1\n' | tee "$fixture/bin/npm" >"$fixture/bin/go"
  echo 'echo "$*" > agent-layer-web/published' >>"$fixture/bin/go"

  # Move main past a no-changes build with an existing newer release.
  git init -q --initial-branch=main "$web"
  git -C "$web" config user.name "Test"
  git -C "$web" config user.email "test@example.invalid"
  echo '["1.2.4"]' >"$web/versions.json"
  git -C "$web" add versions.json
  git -C "$web" commit -qm base
  git -C "$web" rev-parse HEAD >"$fixture/website-update/base_sha.txt"
  touch "$fixture/website-update/no-changes"
  git -C "$web" commit -qm moved --allow-empty
  git clone -q --bare "$web" "$fixture/origin.git"
  git -C "$web" remote add origin "$fixture/origin.git"
  printf '#!/bin/sh\nexit 1\n' >"$web/.git/hooks/pre-commit"
  printf '#!/bin/sh\ncat\n' >"$fixture/bin/base64" # macOS base64 lacks -w.
  chmod +x "$fixture/bin/"* "$web/.git/hooks/pre-commit"

  run_website_step() (
    cd "$fixture" || exit 1
    PATH="$fixture/bin:$PATH" RUNNER_TEMP="$fixture" WEB_PUSH_TOKEN=secret RELEASE_TAG=v1.2.3 bash "$1" >out 2>&1
  )
  for expected in ready no-changes; do
    if run_website_step stage.sh && grep -Fxq "$expected" "$fixture/website-stage-state" &&
       [[ -z "$(git -C "$web" status --porcelain)" ]]; then
      pass "publish-website: staged $expected without exposing the push token or running hooks"
    else
      fail "publish-website: expected $expected with a clean checkout"
      cat "$fixture/out"
    fi
  done

  # Website build code can rewrite the helper before the push step uses it.
  { echo '#!/usr/bin/env bash'
    echo '[[ -z "${WEB_PUSH_TOKEN+set}${auth_b64+set}" ]] || touch "$RUNNER_TEMP/leaked"'
    cat "$ROOT_DIR/scripts/publish-website-update.sh"; } >"$fixture/scripts/publish-website-update.sh"
  if run_website_step push.sh && [[ ! -e "$fixture/leaked" ]] &&
     git -C "$fixture/origin.git" cat-file -e main:published; then
    pass "publish-website: push step regenerates and pushes without giving the helper push credentials"
  else
    fail "publish-website: push step must publish without giving the helper push credentials"
    cat "$fixture/out"
  fi

  echo '["1.3.0", "1.2.4"]' >"$web/versions.json"
  if ! run_website_step stage.sh && grep -Fq "['1.3.0']" "$fixture/out"; then
    pass "publish-website: rejects only newer releases added since the base commit"
  else
    fail "publish-website: expected rejection of newly added 1.3.0"
    cat "$fixture/out"
  fi
}

run_release_workflow_security_tests() {
  section "Release Workflow Security Tests"

  local workflow="$ROOT_DIR/.github/workflows/release.yml"
  local ci_workflow="$ROOT_DIR/.github/workflows/ci.yml"
  if [[ ! -f "$workflow" ]]; then
    fail "release-security: release workflow is missing"
    return
  fi

  if [[ ! -f "$ROOT_DIR/.github/workflows/release-catalog-certification.yml" ]] &&
     ! grep -Eq 'release-catalog|benchmark readiness|public\.ecr\.aws|docker pull' "$workflow" "$ci_workflow" &&
     grep -q 'run: make benchmark-contract-check' "$ci_workflow"; then
    pass "release-security: core workflows exclude live catalog pulls and retain companion fixture contracts"
  else
    fail "release-security: live catalog access returned or companion contracts are missing"
  fi

  if grep -q 'cancel-in-progress: \${{ github\.event_name == '\''pull_request'\'' }}' "$ci_workflow" &&
     grep -q '|| github\.sha }}' "$ci_workflow" &&
     grep -q 'run: make release-vuln-check DIST_DIR=dist' "$ci_workflow"; then
    pass "ci-security: ci.yml cancels superseded PR runs, isolates push runs by SHA, and runs govulncheck on Linux"
  else
    fail "ci-security: ci.yml must cancel superseded PR runs, isolate push runs by SHA, and run govulncheck"
  fi

  local ci_job ci_job_body ci_jobs_ok=1
  for ci_job in verify benchmark-contracts native-muse website-build; do
    ci_job_body=$(release_workflow_job "$ci_workflow" "$ci_job")
    if ! grep -q '^    needs: changes$' <<<"$ci_job_body" || grep -q '^    if:' <<<"$ci_job_body"; then
      ci_jobs_ok=0
    fi
  done
  if [[ "$ci_jobs_ok" -eq 1 ]] && ! grep -q 'cache: true' "$ci_workflow"; then
    pass "ci-security: ci.yml keeps all check job names active on docs-only fast paths and avoids shared setup-go cache poisoning"
  else
    fail "ci-security: ci.yml must gate steps (not jobs) via needs: changes and disable setup-go shared cache"
  fi

  local ci_verify_job ci_deps_line ci_doc_line ci_dryrun_step
  ci_verify_job=$(release_workflow_job "$ci_workflow" "verify")
  ci_deps_line=$(release_step_line "$ci_verify_job" "Install system dependencies")
  ci_doc_line=$(release_step_line "$ci_verify_job" "Run doc-only verification checks")
  ci_dryrun_step=$(release_workflow_step "$ci_verify_job" "Build release artifacts (dry run)")
  if [[ -n "$ci_deps_line" && -n "$ci_doc_line" ]] && (( ci_deps_line < ci_doc_line )) &&
     grep -q "matrix\.os == 'ubuntu-latest'" <<<"$(release_workflow_step "$ci_verify_job" "Install system dependencies")" &&
     grep -q "needs\.changes\.outputs\.release_script == 'true'" <<<"$ci_dryrun_step"; then
    pass "ci-security: ci.yml installs rg before docs-only checks on ubuntu-latest and dry-runs build-release.sh on macOS when release scripts change"
  else
    fail "ci-security: ci.yml must install rg before docs-only checks and enable macOS dry-run on release script changes"
  fi

  if grep -q '^  workflow_dispatch:$' "$workflow" &&
     ! grep -q '^  push:$' "$workflow" &&
     grep -q 'default: true' <<<"$(sed -n '/      rehearsal:/,/      expected_commit:/p' "$workflow")" &&
     grep -q '^      expected_commit:$' "$workflow"; then
    pass "release-security: workflow_dispatch-only trigger with safe rehearsal default and expected_commit binding"
  else
    fail "release-security: release.yml must use workflow_dispatch only with rehearsal defaulting to true and expected_commit input"
  fi

  local readiness_job build_job website_job publish_job
  readiness_job=$(release_workflow_job "$workflow" "release-readiness")
  build_job=$(release_workflow_job "$workflow" "build-release")
  website_job=$(release_workflow_job "$workflow" "build-website")
  publish_job=$(release_workflow_job "$workflow" "publish")

  if [[ -z "$readiness_job" || -z "$build_job" || -z "$website_job" || -z "$publish_job" ]]; then
    fail "release-security: one or more required jobs (release-readiness, build-release, build-website, publish) are missing"
    return
  fi

  local job_name job_body
  for job_name in release-readiness build-release build-website publish; do
    job_body=$(release_workflow_job "$workflow" "$job_name")
    if grep -q '^    environment: release$' <<<"$job_body" &&
       grep -q '^      - name: Verify authorized release actor and branch$' <<<"$job_body" &&
       ! grep -Eq '^[[:space:]]+contents: write$' <<<"$job_body"; then
      pass "release-security: $job_name uses release environment, actor guard, and least-privilege token"
    else
      fail "release-security: $job_name must use release environment, actor guard, and read-only GITHUB_TOKEN contents"
    fi
  done

  if grep -q '^    needs: release-readiness$' <<<"$build_job" &&
     grep -q '^    needs: release-readiness$' <<<"$website_job" &&
     grep -q '      - release-readiness' <<<"$publish_job" &&
     grep -q '      - build-release' <<<"$publish_job" &&
     grep -q '      - build-website' <<<"$publish_job"; then
    pass "release-security: build-release and build-website run in parallel after readiness and both gate publish"
  else
    fail "release-security: job dependency graph is invalid"
  fi

  if grep -q 'permission-contents: read' <<<"$(release_workflow_step "$website_job" "Create GitHub App token for website repo")" &&
     ! grep -q 'permission-contents: write' <<<"$(release_workflow_step "$website_job" "Create GitHub App token for website repo")"; then
    pass "release-security: build-website requests read-only token for agent-layer-web"
  else
    fail "release-security: build-website must use permission-contents: read"
  fi

  if grep -q 'key: release-website-node-modules-' <<<"$(release_workflow_step "$website_job" "Cache website node_modules")" &&
     grep -q 'rm -rf node_modules/\.cache' <<<"$(release_workflow_step "$website_job" "Build website")"; then
    pass "release-security: build-website isolates its node_modules cache from CI and clears node_modules/.cache"
  else
    fail "release-security: build-website must isolate node_modules cache from CI and clear node_modules/.cache"
  fi

  if ! grep -q 'run: make ci' <<<"$build_job"; then
    pass "release-security: build-release omits redundant make ci"
  else
    fail "release-security: build-release must not re-run redundant make ci"
  fi

  if grep -q './scripts/verify-release-ci.sh' <<<"$readiness_job" &&
     ! grep -v '^[[:space:]]*#' "$ROOT_DIR/scripts/verify-release-ci.sh" | grep -q -- '--status'; then
    pass "release-security: readiness delegates exact-commit/exact-tree CI check without lagging --status"
  else
    fail "release-security: readiness must use verify-release-ci.sh without --status"
  fi

  local step
  for step in "Create annotated tag and publish release" \
              "Commit and push website update" "Verify release assets are available" "Create PR in tap repo"; do
    if grep -q "^        if: env.REHEARSAL != 'true'$" <<<"$(release_workflow_step "$publish_job" "$step")"; then
      pass "release-rehearsal: $step is disabled in rehearsal"
    else
      fail "release-rehearsal: $step must be disabled in rehearsal"
    fi
  done

  if grep -q 'persist-credentials: false' <<<"$(release_workflow_step "$publish_job" "Checkout agent-layer-web")" &&
     grep -q 'persist-credentials: false' <<<"$(release_workflow_step "$publish_job" "Checkout homebrew tap")"; then
    pass "release-security: publish checkouts never persist write-scoped credentials to disk"
  else
    fail "release-security: publish checkouts must set persist-credentials: false"
  fi

  local certificate_step build_step scan_step
  certificate_step=$(release_workflow_step "$build_job" "Import Developer ID cert")
  build_step=$(release_workflow_step "$build_job" "Build release artifacts")
  scan_step=$(release_workflow_step "$build_job" "Scan release binaries for known vulnerable symbols")

  if grep -Eq '^        uses: Apple-Actions/import-codesign-certs@[0-9a-f]{40}([[:space:]]+#.*)?$' <<<"$certificate_step" &&
     grep -Eq '^          p12-file-base64: \$\{\{ secrets\.MACOS_CERT_P12_BASE64 \}\}$' <<<"$certificate_step" &&
     grep -Eq '^          p12-password: \$\{\{ secrets\.MACOS_CERT_P12_PASSWORD \}\}$' <<<"$certificate_step"; then
    pass "release-security: certificate import is commit-pinned and secret-backed"
  else
    fail "release-security: certificate import must be commit-pinned and secret-backed"
  fi

  if grep -Eq '^          AL_REQUIRE_CODESIGN: "1"$' <<<"$build_step" &&
     grep -Eq '^          AL_CODESIGN_IDENTITY: ".+"$' <<<"$build_step" &&
     grep -Eq '^        run: \./scripts/build-release\.sh$' <<<"$build_step"; then
    pass "release-security: release artifacts require code signing"
  else
    fail "release-security: release artifacts must require a signing identity"
  fi

  local validate_line build_line scan_line notarize_line upload_line
  validate_line=$(release_step_line "$build_job" "Validate stable release tag format")
  build_line=$(release_step_line "$build_job" "Build release artifacts")
  scan_line=$(release_step_line "$build_job" "Scan release binaries for known vulnerable symbols")
  notarize_line=$(release_step_line "$build_job" "Notarize darwin binaries")
  upload_line=$(release_step_line "$build_job" "Upload dist artifacts for downstream jobs")

  if [[ -n "$validate_line" && -n "$build_line" && -n "$scan_line" && -n "$notarize_line" && -n "$upload_line" ]] &&
     (( validate_line < build_line && build_line < scan_line && scan_line < notarize_line && notarize_line < upload_line )) &&
     grep -Eq '^[[:space:]]+run: make release-vuln-check DIST_DIR=dist[[:space:]]*$' <<<"$scan_step" &&
     grep -q 'retention-days: 7' <<<"$(release_workflow_step "$build_job" "Upload dist artifacts for downstream jobs")" &&
     grep -q 'retention-days: 7' <<<"$(release_workflow_step "$website_job" "Upload staged website bundle")"; then
    pass "release-security: vulnerability scan gates notarization and 7-day artifact uploads"
  else
    fail "release-security: build/scan/notarize/upload ordering or artifact retention is invalid"
  fi

  local verify_line pairing_line stage_web_line formula_line tag_publish_line
  verify_line=$(release_step_line "$publish_job" "Verify dist integrity and Linux smoke test")
  pairing_line=$(release_step_line "$publish_job" "Validate release App secret pairing")
  stage_web_line=$(release_step_line "$publish_job" "Stage website update for publication")
  formula_line=$(release_step_line "$publish_job" "Validate rendered formula syntax and checksums")
  tag_publish_line=$(release_step_line "$publish_job" "Create annotated tag and publish release")

  if [[ -n "$verify_line" && -n "$pairing_line" && -n "$stage_web_line" && -n "$formula_line" && -n "$tag_publish_line" ]] &&
     (( verify_line < tag_publish_line && pairing_line < tag_publish_line && stage_web_line < tag_publish_line && formula_line < tag_publish_line )); then
    pass "release-security: smoke test, App secret pairing, website staging, and formula validation precede tag creation"
  else
    fail "release-security: smoke test, App secret pairing, website staging, and formula validation must precede tag creation"
  fi

  run_release_actor_guard_tests "$workflow"
  run_verify_release_ci_tests
  run_ci_changes_tests
  run_publish_website_update_tests "$publish_job"
}
