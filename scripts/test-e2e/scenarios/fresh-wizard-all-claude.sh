#!/usr/bin/env bash
# Scenario 030: Fresh install, wizard with everything enabled, al claude works.

run_scenario_fresh_wizard_all_claude() {
  section "Fresh install + wizard everything-enabled + al claude"

  local repo_dir
  repo_dir="$(setup_scenario_dir)"
  local XDG_CONFIG_HOME="$repo_dir/native-config"
  export XDG_CONFIG_HOME

  assert_exit_zero_in "$repo_dir" "al init --no-wizard" al init --no-wizard

  # MCP servers reference env vars from .agent-layer/.env (not os.Environ).
  # Write test values so sync can resolve placeholders.
  cat > "$repo_dir/.agent-layer/.env" <<'ENVEOF'
AL_CONTEXT7_API_KEY=e2e-test
AL_GITHUB_PERSONAL_ACCESS_TOKEN=e2e-test
AL_TAVILY_API_KEY=e2e-test
ENVEOF

  # Capture wizard output
  local wizard_output rc=0
  wizard_output=$(cd "$repo_dir" && al wizard --profile "$E2E_FIXTURE_DIR/profiles/everything-enabled.toml" --yes 2>&1) || rc=$?
  if [[ $rc -eq 0 ]]; then
    pass "al wizard --profile everything-enabled.toml --yes"
  else
    fail "al wizard --profile everything-enabled.toml --yes (exit code: $rc)"
    echo "  output (first 5 lines):"
    echo "$wizard_output" | head -5 | sed 's/^/    /'
  fi

  assert_no_crash_markers "$wizard_output" "no crash markers in wizard output"
  assert_output_contains "$wizard_output" "Running sync" \
    "wizard output says sync ran"
  assert_output_contains "$wizard_output" "Wizard completed" \
    "wizard output says completed"

  install_mock_claude "$repo_dir"

  assert_exit_zero_in "$repo_dir" "al claude with mock (all MCP enabled)" al claude

  assert_claude_mock_called "$MOCK_CLAUDE_LOG"
  assert_claude_mock_env_non_empty "$MOCK_CLAUDE_LOG" "AL_RUN_DIR"
  assert_claude_mock_env_non_empty "$MOCK_CLAUDE_LOG" "AL_RUN_ID"

  # Everything-enabled profile sets local_config_dir = true, so
  # CLAUDE_CONFIG_DIR should be set to repo-local .claude-config.
  assert_claude_mock_env "$MOCK_CLAUDE_LOG" "CLAUDE_CONFIG_DIR" "$repo_dir/.claude-config"

  assert_generated_artifacts "$repo_dir"
  assert_full_profile_mcp "$repo_dir"

  assert_file_not_exists "$repo_dir/.muse-config/muse/settings.json" "Wizard does not generate redirected Muse settings"
  assert_file_contains "$repo_dir/.mcp.json" '"streamable-http"' \
    "Muse receives HTTP server in all-enabled configuration"

  cleanup_scenario_dir "$repo_dir"
}
