# Helper functions for Go tool tests in scripts/test-release.sh.

run_go_tool_unit_tests() {
  section "Go Tool Tests: unit"

  # Most internal/tools packages (and their tests) are guarded by the `tools`
  # build tag, so `go test ./...` (used by make coverage) skips them. Run them
  # all explicitly here so they actually execute in CI.
  if (cd "$ROOT_DIR" && go test -tags tools ./internal/tools/...); then
    pass "internal/tools unit tests passed"
  else
    fail "internal/tools unit tests failed"
  fi
}

run_go_tool_tests_checktestevents() {
  section "Go Tool Tests: checktestevents recipes"

  # Exercise the real recipes with a successful gotestsum run whose package
  # never finishes.
  local mock_bin="$tmp_dir/checktestevents-mock-bin"
  mkdir -p "$mock_bin"
  cat > "$mock_bin/gotestsum" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
json_file=
while [[ $# -gt 0 ]]; do
  if [[ $1 == --jsonfile ]]; then
    json_file=$2
    break
  fi
  shift
done
printf '%s\n' '{"Action":"start","Package":"example/truncated"}' > "$json_file"
EOF
  cat > "$mock_bin/go" <<'EOF'
#!/usr/bin/env bash
for arg in "$@"; do
  if [[ $arg == ./internal/tools/coverreport ]]; then
    : > "$CHECKTESTEVENTS_COVERREPORT_MARKER"
    exit 70
  fi
done
exec "$CHECKTESTEVENTS_REAL_GO" "$@"
EOF
  chmod +x "$mock_bin/gotestsum" "$mock_bin/go"

  local target run_log_dir output coverreport_marker real_go
  real_go="$(command -v go)"
  for target in test coverage; do
    run_log_dir="$tmp_dir/checktestevents-$target-logs"
    output="$tmp_dir/checktestevents-$target-output.log"
    coverreport_marker="$tmp_dir/checktestevents-coverreport-called"
    rm -f "$coverreport_marker"
    if (cd "$ROOT_DIR" && PATH="$mock_bin:$PATH" \
        CHECKTESTEVENTS_REAL_GO="$real_go" \
        CHECKTESTEVENTS_COVERREPORT_MARKER="$coverreport_marker" \
        make "$target" TOOL_BIN="$mock_bin" TEST_LOG_DIR="$run_log_dir") > "$output" 2>&1; then
      fail "make $target accepts an unfinished package"
    elif ! grep -Fq 'example/truncated' "$output" || \
         ! grep -Fq 'example/truncated' "$run_log_dir"/*/output.log; then
      fail "make $target did not report the unfinished package in both outputs"
    elif [[ $target == coverage && -e $coverreport_marker ]]; then
      fail "make coverage ran coverreport after the checker failed"
    else
      pass "make $target rejects an unfinished package"
    fi
  done
}

run_make_test_recipe_status_tests() {
  section "Make test recipe exit status"

  # The recipes pipe gotestsum through tee. macOS ships GNU Make 3.81, which
  # ignores .SHELLFLAGS, so run the real recipes with whichever make is on PATH
  # and require gotestsum's exit status to survive the pipeline.
  local mock_bin="$tmp_dir/make-status-mock-bin"
  mkdir -p "$mock_bin"
  cat > "$mock_bin/gotestsum" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
json_file=
while [[ $# -gt 0 ]]; do
  if [[ $1 == --jsonfile ]]; then
    json_file=$2
    break
  fi
  shift
done
printf '%s\n' '{"Action":"start","Package":"example/pkg"}' '{"Action":"pass","Package":"example/pkg"}' > "$json_file"
echo "mock gotestsum exit $MAKE_STATUS_GOTESTSUM_EXIT"
exit "$MAKE_STATUS_GOTESTSUM_EXIT"
EOF
  cat > "$mock_bin/go" <<'EOF'
#!/usr/bin/env bash
for arg in "$@"; do
  if [[ $arg == ./internal/tools/coverreport ]]; then
    echo "mock coverreport"
    exit 0
  fi
done
exec "$MAKE_STATUS_REAL_GO" "$@"
EOF
  chmod +x "$mock_bin/gotestsum" "$mock_bin/go"

  local target gotestsum_exit run_log_dir output make_status real_go
  real_go="$(command -v go)"
  for target in test coverage; do
    for gotestsum_exit in 0 1; do
      run_log_dir="$tmp_dir/make-status-$target-$gotestsum_exit-logs"
      output="$tmp_dir/make-status-$target-$gotestsum_exit-output.log"
      make_status=0
      (cd "$ROOT_DIR" && PATH="$mock_bin:$PATH" \
        MAKE_STATUS_REAL_GO="$real_go" \
        MAKE_STATUS_GOTESTSUM_EXIT="$gotestsum_exit" \
        make "$target" TOOL_BIN="$mock_bin" TEST_LOG_DIR="$run_log_dir") > "$output" 2>&1 || make_status=$?
      if [[ $gotestsum_exit -eq 0 && $make_status -ne 0 ]]; then
        fail "make $target failed after gotestsum passed (exit $make_status)"
      elif [[ $gotestsum_exit -ne 0 && $make_status -eq 0 ]]; then
        fail "make $target passed after gotestsum failed"
      elif ! grep -Fq "mock gotestsum exit $gotestsum_exit" "$output" || \
           ! grep -Fq "mock gotestsum exit $gotestsum_exit" "$run_log_dir"/*/output.log || \
           ! grep -Fq 'Full test logs:' "$output"; then
        fail "make $target did not keep gotestsum output in both outputs"
      else
        pass "make $target exit status follows gotestsum exit $gotestsum_exit"
      fi
    done
  done
}
