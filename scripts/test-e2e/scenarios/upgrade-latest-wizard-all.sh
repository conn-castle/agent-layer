#!/usr/bin/env bash
# Upgrade from the latest published release, wizard with everything enabled,
# al claude works. Tests the most common real-world upgrade path with the
# maximal configuration.

run_scenario_upgrade_latest_wizard_all() {
  section "Upgrade from latest release + wizard all + al claude"

  if skip_if_no_latest_binary; then return; fi
  E2E_UPGRADE_SCENARIO_COUNT=$((E2E_UPGRADE_SCENARIO_COUNT + 1))

  local repo_dir
  repo_dir="$(setup_scenario_dir)"
  local XDG_CONFIG_HOME="$repo_dir/native-config"
  export XDG_CONFIG_HOME

  setup_old_version_via_binary "$repo_dir" "$E2E_LATEST_BINARY"
  assert_al_version_content "$repo_dir" "$E2E_LATEST_VERSION"

  local upgrade_output upgrade_rc=0
  upgrade_output=$(cd "$repo_dir" && al upgrade --yes --apply-managed-updates --apply-memory-updates --apply-deletions 2>&1) || upgrade_rc=$?
  if [[ $upgrade_rc -eq 0 ]]; then
    pass "al upgrade from $E2E_LATEST_VERSION (latest)"
  else
    fail "al upgrade from $E2E_LATEST_VERSION (latest) (exit code: $upgrade_rc)"
    echo "  output (first 10 lines):"
    echo "$upgrade_output" | head -10 | sed 's/^/    /'
  fi
  assert_no_crash_markers "$upgrade_output" "no crash markers in latest wizard-all upgrade output"
  assert_output_contains "$upgrade_output" "Created upgrade snapshot" \
    "latest wizard-all upgrade output mentions snapshot creation"
  assert_output_contains "$upgrade_output" "Running sync" \
    "latest wizard-all upgrade output says sync ran"
  assert_output_contains "$upgrade_output" "Upgrade successful." \
    "latest wizard-all upgrade output says successful"

  assert_al_version_content "$repo_dir" "$AL_E2E_VERSION_NO_V"

  # MCP servers reference secrets from .agent-layer/.env
  cat > "$repo_dir/.agent-layer/.env" <<'ENVEOF'
AL_CONTEXT7_API_KEY=e2e-test
AL_GITHUB_PERSONAL_ACCESS_TOKEN=e2e-test
AL_TAVILY_API_KEY=e2e-test
ENVEOF

  # Apply everything-enabled profile
  local wizard_output wizard_rc=0
  wizard_output=$(cd "$repo_dir" && al wizard --profile "$E2E_FIXTURE_DIR/profiles/everything-enabled.toml" --yes 2>&1) || wizard_rc=$?
  if [[ $wizard_rc -eq 0 ]]; then
    pass "al wizard everything-enabled after latest release upgrade"
  else
    fail "al wizard everything-enabled after latest release upgrade (exit code: $wizard_rc)"
    echo "  output (first 10 lines):"
    echo "$wizard_output" | head -10 | sed 's/^/    /'
  fi

  assert_no_crash_markers "$wizard_output" "no crash markers in wizard output after latest upgrade"
  assert_output_contains "$wizard_output" "Running sync" \
    "wizard output says sync ran after latest release upgrade"
  assert_output_contains "$wizard_output" "Wizard completed" \
    "wizard output says completed after latest release upgrade"

  assert_full_profile_mcp "$repo_dir" "latest upgrade+wizard"

  install_mock_claude "$repo_dir"

  local claude_output claude_rc=0
  claude_output=$(cd "$repo_dir" && al claude 2>&1) || claude_rc=$?
  if [[ $claude_rc -eq 0 ]]; then
    pass "al claude after latest release upgrade + wizard all"
  else
    fail "al claude after latest release upgrade + wizard all (exit code: $claude_rc)"
    echo "  output (first 10 lines):"
    echo "$claude_output" | head -10 | sed 's/^/    /'
  fi

  assert_claude_mock_called "$MOCK_CLAUDE_LOG"
  assert_claude_mock_env_non_empty "$MOCK_CLAUDE_LOG" "AL_RUN_DIR"
  assert_claude_mock_env_non_empty "$MOCK_CLAUDE_LOG" "AL_RUN_ID"
  assert_generated_artifacts "$repo_dir"

  cleanup_scenario_dir "$repo_dir"
}
