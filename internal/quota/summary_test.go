package quota

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaSummaryPreservesRoutingSignals(t *testing.T) {
	now := fixedTime()
	reset := now.Add(time.Hour)
	data := Response{
		SchemaVersion: SchemaVersion, Status: ResponsePartial,
		Missing: []MissingReading{{Selector: "other", Agent: agentCodex, Status: statusMismatch, Reason: "unexpected_account"}},
		Results: []Result{
			{
				Selector: "work", Agent: agentCodex, Status: statusOK,
				ObservedAt: &now, Reauth: ptr(false), Retries: 1, AccountCheck: "matched",
				Admission: knownAllowed(),
				Pools: []Pool{
					{ID: "reviews", Scope: scopeOther, Windows: []Window{{UsedPercent: ptr(100.0)}}},
					{ID: "shared", Scope: scopeAll, Windows: []Window{
						{ID: "disabled", UsedPercent: ptr(100.0), Disabled: ptr(true)},
						{ID: "unknown"},
						{ID: weeklyID, UsedPercent: ptr(25.0)},
					}},
					{ID: "specific", Scope: scopeModels, Windows: []Window{
						{ID: fiveHourID, UsedPercent: ptr(75.0), ResetsAt: &reset},
					}},
				},
				Models: []Model{
					{ID: "configured", Coverage: coverageComplete, Admission: knownBlocked(&reset)},
					{ID: "discovered", Coverage: coverageComplete},
					{ID: "requested", Coverage: scopeUnknown, AuthStatus: statusNonSubscription},
				},
			},
			{
				Selector: "other", Agent: agentCodex, Status: statusMismatch, Reason: "unexpected_account",
				AccountCheck: "mismatch", Admission: knownAllowed(),
				Pools:  []Pool{{ID: "shared", Scope: scopeAll, Windows: []Window{{UsedPercent: ptr(99.0)}}}},
				Models: []Model{{ID: "requested", Coverage: coverageComplete, Admission: knownAllowed()}},
			},
		},
	}
	report := data.Summary([]Source{
		{Selector: "other", Models: []string{"requested"}},
		{Selector: "work", ConfiguredModel: "configured", Models: []string{"requested"}},
	})
	assert.Equal(t, data.Status, report.Status)
	assert.Equal(t, data.Missing, report.Missing)
	require.Len(t, report.Results, 2)
	row, mismatch := report.Results[0], report.Results[1]
	assert.Equal(t, "work", row.Selector)
	assert.Equal(t, &now, row.ObservedAt)
	assert.Equal(t, 1, row.Retries)
	assert.Equal(t, "matched", row.AccountCheck)
	assert.Equal(t, &summaryWindow{Pool: "specific", Scope: scopeModels, Window: fiveHourID, UsedPercent: 75, ResetsAt: &reset}, row.HighestUsage)
	assert.Equal(t, []summaryModel{
		{ID: "configured", Coverage: coverageComplete, Admission: knownBlocked(&reset)},
		{ID: "requested", Coverage: scopeUnknown, AuthStatus: statusNonSubscription},
	}, row.Models)
	assert.Nil(t, mismatch.HighestUsage)
	assert.Nil(t, mismatch.Blocked)
	assert.Empty(t, mismatch.Models)

	emptyModelReport := Response{
		SchemaVersion: SchemaVersion, Status: ResponseComplete, Missing: []MissingReading{},
		Results: []Result{{
			Selector: "empty", Agent: agentCodex, Status: statusOK,
			Models: []Model{{ID: "", Coverage: coverageComplete, Admission: knownAllowed()}},
		}},
	}.Summary([]Source{{Selector: "empty"}})
	require.Len(t, emptyModelReport.Results, 1)
	assert.Empty(t, emptyModelReport.Results[0].Models)

	evaluated := Result{Agent: agentCodex, Models: []Model{{ID: ""}, {ID: "valid"}}}
	evaluated.evaluateModels(nil)
	require.Len(t, evaluated.Models, 1)
	assert.Equal(t, "valid", evaluated.Models[0].ID)
}

func TestQuotaLoginExpiresAt(t *testing.T) {
	past, soon, later := fixedTime().Add(-time.Hour), fixedTime().Add(time.Hour), fixedTime().Add(48*time.Hour)
	claude := func(refresh string, expires, limit time.Time, extra string) string {
		return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"a","refreshToken":%q,"expiresAt":%d,"refreshTokenExpiresAt":%d%s}}`,
			refresh, expires.UnixMilli(), limit.UnixMilli(), extra)
	}
	at := soon.Format(time.RFC3339)
	type testCase struct {
		name, agent, login, status string
		want                       *time.Time
	}
	cases := []testCase{
		{"claude renewal limit", agentClaude, claude("r", soon, later, ""), statusOK, &later},
		{"claude unknown limit", agentClaude, claude("r", soon, time.UnixMilli(0), ""), statusOK, nil},
		{"claude fixed lifetime", agentClaude, claude("", soon, time.UnixMilli(0), ""), statusOK, &soon},
		{"claude limit passed", agentClaude, claude("r", past, past, ""), statusLoginExpired, &past},
		{"claude ended", agentClaude, claude("", time.UnixMilli(0), past, `,"loginEnded":"time_limit"`), statusLoginExpired, &past},
	}
	for agent, login := range map[string]string{
		agentCodex:       `{"auth_mode":"chatgpt","tokens":{"access_token":"` + quotaFixtureJWT(soon) + `","refresh_token":%q}}`,
		agentGrok:        `{"https://auth.x.ai::c":{"key":"a","auth_mode":"oidc","refresh_token":%q,"expires_at":"` + at + `"}}`,
		agentAntigravity: `{"auth_method":"consumer","token":{"access_token":"a","refresh_token":%q,"expiry":"` + at + `"}}`,
		agentMuse:        `{"providers":{"meta":{"mechanism":"oauth","access_token":"a","refresh_token":%q,"expires_at":"` + at + `"}}}`,
	} {
		cases = append(cases, testCase{agent + " renewable", agent, fmt.Sprintf(login, "r"), statusOK, nil},
			testCase{agent + " fixed lifetime", agent, fmt.Sprintf(login, ""), statusOK, &soon})
	}
	routes := allFixtureRoutes(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sources := []Source{detachedFixture(t, t.TempDir(), "login", tc.agent, tc.login)}
			out := query(t.Context(), Request{Sources: sources}, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return response(http.StatusOK, routes[req.URL.String()])
			}))
			assert.Equal(t, tc.status, out.Results[0].Status)
			for _, row := range []any{out.Results[0], out.Summary(sources).Results[0]} {
				raw, err := json.Marshal(row)
				require.NoError(t, err)
				var fields map[string]any
				require.NoError(t, json.Unmarshal(raw, &fields))
				if tc.want == nil {
					assert.NotContains(t, fields, "login_expires_at")
				} else {
					assert.Equal(t, tc.want.Format(time.RFC3339), fields["login_expires_at"])
				}
			}
		})
	}
}
