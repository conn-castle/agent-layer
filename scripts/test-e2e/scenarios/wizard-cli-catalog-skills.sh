#!/usr/bin/env bash
# Exercise local skill installation with scripted answers.

run_scenario_wizard_cli_catalog_skills() {
  section "Scripted wizard installs embedded skills"

  local repo_dir
  repo_dir="$(setup_scenario_dir)"

  assert_exit_zero_in "$repo_dir" "al init --no-wizard" al init --no-wizard

  # The catalog skills are NOT seeded automatically by al init.
  for id in dispatch-agent benchmark instruction-sync skill-sync; do
    assert_file_not_exists "$repo_dir/.agent-layer/skills/$id/SKILL.md" \
      "$id catalog skill is not seeded by al init"
  done

  local answers_file="$repo_dir/wizard-answers.json"
  cat > "$answers_file" <<'JSON'
{
  "select": {
    "Approval Mode": "all - Auto-approve shell commands and MCP tool calls (where supported).",
    "Claude Model": "Leave blank (use client default)",
    "Claude Reasoning Effort": "Leave blank (use client default)"
  },
  "multi_select": {
    "Enable Agents": ["claude"],
    "Claude features (checked = keep enabled; uncheck to disable)": [
      "IDE open-file reading",
      "Auto-memory",
      "claude.ai connectors",
      "AskUserQuestion tool",
      "claude.ai plugins and skills"
    ],
    "Enable skills": [
      "Skill sync (import and update skills from Git)"
    ],
    "Enable Default MCP Servers": []
  },
  "confirm": {
    "Isolate Claude settings and caches per repo? (auth remains shared globally — upstream limitation)": false,
    "Enable custom status bars by default? Per-agent settings take precedence.": false,
    "Enable warnings for performance and usage issues?": true,
    "Apply these config, secret, skill, and statusline changes?": true
  }
}
JSON

  local wizard_output rc_wizard=0
  wizard_output=$(cd "$repo_dir" && al wizard --answers "$answers_file" 2>&1) || rc_wizard=$?
  if [[ $rc_wizard -eq 0 ]]; then
    pass "al wizard --answers installs selected catalog skill"
  else
    fail "al wizard --answers should exit zero (rc=$rc_wizard)"
    echo "$wizard_output" | head -20 | sed 's/^/    /'
  fi
  assert_output_contains "$wizard_output" "Running sync" \
    "scripted wizard output says sync ran"
  assert_output_contains "$wizard_output" "Wizard completed" \
    "scripted wizard output says completed"
  assert_file_not_exists "$repo_dir/docs/agent-layer/COMMANDS.md" "wizard leaves project docs alone"
  local skill_sync_dir="$repo_dir/.agent-layer/skills/skill-sync"
  assert_file_exists "$skill_sync_dir/SKILL.md" \
    "scripted wizard installed skill-sync catalog skill"
  assert_file_contains "$skill_sync_dir/SKILL.md" "name: skill-sync" \
    "skill-sync catalog skill preserves its catalog id"
  assert_file_contains "$skill_sync_dir/SKILL.md" "al skills status --all" \
    "skill-sync catalog skill preserves its local status workflow"
  for id in benchmark instruction-sync dispatch-agent; do
    assert_file_not_exists "$repo_dir/.agent-layer/skills/$id/SKILL.md" \
      "$id catalog skill remains absent when unselected"
  done

  cleanup_scenario_dir "$repo_dir"
}
