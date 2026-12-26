package dispatchcontract

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestParseTargets(t *testing.T) {
	validCases := []struct {
		name string
		raw  string
		want []Target
	}{
		{
			name: "trimmed single and multi targets",
			raw:  `[{"agent":" codex ","model":" gpt-5 ","reasoning_effort":" low "},{"agent":"claude","model":"claude-sonnet","reasoning_effort":"medium"}]`,
			want: []Target{
				{Agent: "codex", Model: "gpt-5", ReasoningEffort: "low"},
				{Agent: "claude", Model: "claude-sonnet", ReasoningEffort: "medium"},
			},
		},
	}
	for _, tc := range validCases {
		got, err := ParseTargets(tc.raw)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("%s: ParseTargets() = %#v, %v; want %#v", tc.name, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "   ", "not-json", "[]", `[null]`, `[{"agent":"codex","model":"m"}]`, `[{"agent":"codex","model":" ","reasoning_effort":"low"}]`} {
		if _, err := ParseTargets(bad); err == nil {
			t.Fatalf("ParseTargets(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestRunEvidencePredicates(t *testing.T) {
	target := Target{Agent: "codex", Model: "gpt-5", ReasoningEffort: "high"}
	raw := `{"id":"r1","agent":"codex","model":"gpt-5","reasoning_effort":"high","role":"implementer","mode":"fresh","state":"completed","provider_session_id":"s1"}`
	var rec RunEvidence
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		t.Fatal(err)
	}
	if !rec.IsCompleted() || !rec.IsFreshTopLevel() || rec.IsCallerCancelled() || !rec.MatchesTarget(target) {
		t.Fatalf("unexpected predicates for %#v", rec)
	}
	cancelled := RunEvidence{Mode: ModeResume, ParentRunID: "p1", State: StateCancelled, TerminalReason: TerminalReasonCancelledByCaller}
	if cancelled.IsCompleted() || cancelled.IsFreshTopLevel() || !cancelled.IsCallerCancelled() || cancelled.MatchesTarget(target) {
		t.Fatalf("unexpected predicates for %#v", cancelled)
	}
}

func TestScanCodexRolloutFileAndACPPromptResult(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	line1 := `{"type":"session_meta","payload":{"id":"child-1","source":{"subagent":{"thread_spawn":{"parent_thread_id":"parent-1"}}}}}` + "\n"
	line2 := `{"type":"turn_context","payload":{"model":"gpt-5"}}` + "\n"
	line3 := `{"type":"event_msg","payload":{"type":"task_started"}}` + "\n"
	line4 := `{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10},"total_token_usage":{"input_tokens":10}}}}` + "\n"
	line5 := `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1"}}` + "\n"
	line6 := "{malformed\n"
	if err := os.WriteFile(path, []byte(line1+line2+line3+line4+line5+line6), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotModel, gotParent, gotCheckpoint string
	var gotSubagent bool
	var gotInput int
	offset, err := ScanCodexRolloutFile(path, 0, nil, func(model string, event CodexRolloutEvent) error {
		if sub, parent := event.SubagentParent(); sub {
			gotSubagent, gotParent = sub, parent
		}
		if turnID, ok := event.CheckpointUpdate(); ok {
			gotCheckpoint = turnID
		}
		if info, ok := event.TokenCount(); ok && info != nil && info.Total != nil && info.Total.InputTokens != nil {
			gotModel, gotInput = model, *info.Total.InputTokens
		}
		return nil
	})
	if err != nil || offset == 0 || !gotSubagent || gotParent != "parent-1" || gotModel != "gpt-5" || gotInput != 10 || gotCheckpoint != "turn-1" {
		t.Fatalf("scan got offset=%d sub=%t parent=%q model=%q in=%d cp=%q err=%v", offset, gotSubagent, gotParent, gotModel, gotInput, gotCheckpoint, err)
	}
	sentinel := errors.New("strict")
	if _, err := ScanCodexRolloutFile(path, int64(len(line1+line2+line3+line4+line5)), func([]byte, error) error { return sentinel }, nil); !errors.Is(err, sentinel) {
		t.Fatalf("strict decode err = %v, want sentinel", err)
	}

	for _, tc := range []struct {
		raw           string
		wantDirectHas bool
		wantDirectIn  *int
		wantDirectErr bool
		wantMetaHas   bool
		wantMetaIn    *int
		wantMetaCost  bool
		wantMetaErr   bool
	}{
		{raw: `{"usage":{"inputTokens":12}}`, wantDirectHas: true, wantDirectIn: new(12), wantMetaHas: true, wantMetaIn: new(12)},
		{raw: `{"_meta":{"usage":{"inputTokens":34}}}`, wantDirectHas: true, wantDirectIn: new(34), wantMetaHas: true, wantMetaIn: new(34)},
		{raw: `{"usage":{"inputTokens":1},"_meta":{"usage":{"inputTokens":999,"costUsdTicks":500000000}}}`, wantDirectHas: true, wantDirectIn: new(1), wantMetaHas: true, wantMetaIn: new(999), wantMetaCost: true},
		{raw: `{"usage":{},"_meta":{"usage":{"inputTokens":34}}}`, wantDirectHas: true, wantMetaHas: true, wantMetaIn: new(34)},
		{raw: `{"usage":null,"_meta":{"usage":{"inputTokens":34}}}`, wantDirectHas: true, wantMetaHas: true, wantMetaIn: new(34)},
		{raw: `{"usage":null,"_meta":{"usage":null}}`, wantDirectHas: true, wantMetaHas: false},
		{raw: `{}`, wantDirectHas: false, wantMetaHas: false},
		{raw: `{"usage":"bad"}`, wantDirectHas: true, wantDirectErr: true, wantMetaHas: true, wantMetaErr: true},
	} {
		var res ACPPromptResult
		if err := json.Unmarshal([]byte(tc.raw), &res); err != nil {
			t.Fatal(err)
		}
		direct, hasDirect, directErr := res.ParseDirectUsage()
		if hasDirect != tc.wantDirectHas || (directErr != nil) != tc.wantDirectErr || !equalIntPtr(direct.InputTokens, tc.wantDirectIn) {
			t.Fatalf("ParseDirectUsage(%s) = in=%v has=%t err=%v", tc.raw, direct.InputTokens, hasDirect, directErr)
		}
		meta, hasMeta, metaErr := res.ParseMetaPreferredUsage()
		if hasMeta != tc.wantMetaHas || (metaErr != nil) != tc.wantMetaErr || !equalIntPtr(meta.InputTokens, tc.wantMetaIn) || (meta.ReportedCost() != nil) != tc.wantMetaCost {
			t.Fatalf("ParseMetaPreferredUsage(%s) = in=%v cost=%v has=%t err=%v", tc.raw, meta.InputTokens, meta.ReportedCost(), hasMeta, metaErr)
		}
	}
}

func equalIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
