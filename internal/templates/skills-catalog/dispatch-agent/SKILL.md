---
name: dispatch-agent
description: >-
  Use a named external agent (e.g., Codex, Claude) or Agent Dispatch when a
  skill requires it. Use built-in subagents for generic or fresh-context work.
compatibility: Requires the built-in `agent-layer` MCP server and a configured provider.
allowed-tools: mcp__agent-layer__dispatch_options mcp__agent-layer__dispatch_start mcp__agent-layer__dispatch_wait mcp__agent-layer__dispatch_continue mcp__agent-layer__dispatch_fork mcp__agent-layer__dispatch_steer mcp__agent-layer__dispatch_cancel mcp__agent-layer__dispatch_inspect mcp__agent-layer__dispatch_output
---

<!-- agent-layer-catalog-skill: dispatch-agent -->

# Dispatch Agent

If the MCP tools are unavailable, report the missing server; do not substitute
command-line calls.

1. Call `dispatch_options`; map the requested target to `agent`, `model`, and
   `reasoning_effort`. Ask if ambiguous.
2. Call `dispatch_start` once with exactly one prompt source and retain its
   `handle` and `invocation_id`. Do not replace active work.
3. Call `dispatch_wait` with exactly one of `handle` or `invocation_id`. If it
   returns `running` or is interrupted, call it again with the same selector.
   An old `invocation_id` never follows a later continuation. On `completed`,
	call `dispatch_output` with artifact `final_answer` (wait also returns
	`result_path`). On `failed` or `cancelled`, call `dispatch_inspect` and
	`dispatch_output` with artifact `events` for available partial output; cancelled is not
   termination proof.

For complete output, use the same `invocation_id` and artifact, repeating with
`offset: next_offset` while `next_offset < size_bytes`. Join page `content` in
order; event records may span pages. `tail: true` returns only the last page.

For parallel work, call `dispatch_start` once per independent conversation and
retain each handle and invocation_id. Call `dispatch_wait` for those selectors
in parallel when supported.

## Forking a conversation

When asked to branch, check `fork.supported` in `dispatch_options`. Use
`dispatch_fork` with the source handle and one prompt source. For siblings
that need identical history, pass the same completed `from_invocation_id`
to every call. Otherwise each call selects the latest completed turn, even
while the parent is busy. Settings are inherited. Keep each child's new
handle and invocation ID and wait for it independently.

## Continuing a conversation

After a terminal result, use `dispatch_continue` only for useful follow-up,
requested information, or corrective action within the current scope. It
preserves the provider conversation context and creates a new `invocation_id`.
Pass the same handle and exactly one prompt source, then call `dispatch_wait`
again.

Use `dispatch_start` when fresh context is required, not `dispatch_continue`.
Do not continue while `termination_confirmed` is false for the active
invocation.

## Steering running work

Use `dispatch_steer` to correct or redirect an invocation that is still
running. Pass exactly one of `handle` or `invocation_id` and one prompt source,
then wait on the returned `invocation_id`. With `delivery: "native"` the
invocation is unchanged. With `delivery: "continuation"` it was stopped and a
new one continues with the prompt, so state any unfinished work that still
matters. If steering is refused, follow the error; do not start replacement work.

## Cancelling a conversation

`dispatch_cancel` requests that provider work stop. Call it only when the
user explicitly requests cancellation or an active skill explicitly instructs
you to abandon the dispatch. Inspect `termination_confirmed` before treating
the invocation as unable to execute. Repeated cancel retries an unconfirmed
stop.
