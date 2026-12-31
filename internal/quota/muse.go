package quota

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/jsontime"
	"github.com/conn-castle/agent-layer/internal/providerauth"
)

const museBase = providerauth.MuseBase

type museUsage struct {
	Active *bool  `json:"is_subs_active"`
	Pay    *bool  `json:"require_payment"`
	Email  string `json:"user_email"`
	Tier   string `json:"subs_tier_name"`
	Usage  *struct {
		Short  *museWindow `json:"window"`
		Weekly *museWindow `json:"weekly"`
		Tier   string      `json:"tier"`
	} `json:"subs_usage"`
}

type museWindow struct {
	Used    *float64        `json:"used_percent"`
	Minutes json.RawMessage `json:"window_duration_mins"`
	Reset   json.RawMessage `json:"resets_at"`
	State   string          `json:"window_state"`
}

func readMuse(ctx context.Context, h *httpReader, auth providerauth.Credential, r *Result) failure {
	// Only Keychain-backed logins delegate token access to Muse.
	if auth.Token() == "" {
		return readMuseCLI(ctx, h, auth, r)
	}
	headers := http.Header{userAgentHeader: {"muse-build/0.1.0"}}
	headers.Set("x-api-version", "1.0.0")
	// The enrolled-account lookup returns the existing API key. The
	// response struct intentionally excludes it and all payment details.
	var data museUsage
	at, fail := h.fetch(ctx, auth, http.MethodPost, museBase+"/muse-code/key", `{"onboard":false}`, headers, &data)
	r.ObservedAt = at
	if fail.Status != "" {
		return fail
	}
	if data.Email != "" {
		tier := data.Tier
		if data.Usage != nil {
			tier = cmp.Or(tier, data.Usage.Tier)
		}
		r.Subscription = subscription(r.Agent, strings.ToLower(data.Email), tier, true, data.Email)
	}
	if data.Pay != nil && *data.Pay {
		r.Admission = knownBlocked(nil)
	}
	if data.Active != nil && !*data.Active {
		return nonSubscription("subscription_inactive")
	}
	if data.Usage == nil {
		return unavailable(reasonNoUsage)
	}
	return setMuseWindows(r, data.Usage.Short.window(fiveHourID, hours5), data.Usage.Weekly.window(weeklyID, week))
}

func readMuseCLI(ctx context.Context, h *httpReader, auth providerauth.Credential, r *Result) failure {
	raw, exitCode, err := auth.RunNative(ctx, agentMuse, "usage", "--json")
	switch {
	case ctx.Err() != nil:
		return contextFailure(ctx)
	case errors.Is(err, exec.ErrNotFound):
		return unsupportedAuth("muse_cli_unavailable")
	case err != nil:
		return unavailable("muse_usage_failed")
	}
	return parseMuseUsage(h, raw, exitCode != 0, r)
}

type museCLIWindow struct {
	Used    *float64        `json:"usedPercent"`
	Minutes json.RawMessage `json:"windowDurationMins"`
	Reset   int64           `json:"resetsAtMs"`
}

func parseMuseUsage(h *httpReader, raw []byte, exitedNonZero bool, r *Result) failure {
	var data struct {
		Version   int    `json:"schemaVersion"`
		Reason    string `json:"reason"`
		Allowance *struct {
			Short    *museCLIWindow `json:"window"`
			Weekly   *museCLIWindow `json:"weekly"`
			Tier     string         `json:"tier"`
			Observed int64          `json:"observedAtMs"`
		} `json:"allowance"`
	}
	// Muse can report a structured reason even on a non-zero exit.
	decodeErr := json.Unmarshal(raw, &data)
	if exitedNonZero && (decodeErr != nil || data.Version != 1 || data.Allowance != nil || data.Reason == "") {
		return unavailable("muse_usage_failed")
	}
	if decodeErr != nil {
		return unavailable("muse_usage_invalid")
	}
	if data.Version != 1 {
		return unsupportedAuth("muse_usage_schema_unsupported")
	}
	a := data.Allowance
	if a == nil {
		switch data.Reason {
		case reasonAPIKey, "no_allowance":
			return nonSubscription(data.Reason)
		case "server_sent_no_usage":
			return unavailable(reasonNoUsage)
		default:
			return unavailable("muse_usage_unavailable")
		}
	}
	r.Subscription.Tier = a.Tier
	r.ObservedAt = jsontime.UnixMillis(a.Observed)
	if r.ObservedAt == nil {
		r.ObservedAt = ptr(h.now())
	}
	return setMuseWindows(r, a.Short.window(fiveHourID, hours5), a.Weekly.window(weeklyID, week))
}

func setMuseWindows(r *Result, short, weekly Window) failure {
	pool := Pool{ID: agentMuse, Scope: scopeAll, Windows: []Window{short, weekly}}
	pool.Admission = windowAdmission(pool.Windows)
	r.Pools = append(r.Pools, pool)
	if r.Blocked == nil {
		r.Admission = pool.Admission
	}
	r.ModelCoverage = coverageComplete
	return failure{}
}

func (raw *museCLIWindow) window(id string, length time.Duration) Window {
	if raw == nil {
		return newWindow(id, nil, length, nil, windowUnknown)
	}
	return makeMuseWindow(id, length, raw.Used, optionalInt64(raw.Minutes), jsontime.UnixMillis(raw.Reset), windowFixed)
}

func (raw *museWindow) window(id string, length time.Duration) Window {
	if raw == nil {
		return newWindow(id, nil, length, nil, windowUnknown)
	}
	return makeMuseWindow(id, length, raw.Used, optionalInt64(raw.Minutes), jsontime.OptionalTime(raw.Reset), raw.State)
}

func makeMuseWindow(id string, length time.Duration, used *float64, minutes int64, reset *time.Time, state string) Window {
	if reported := durationSeconds(minutes); reported > 0 && reported <= time.Duration(1<<63-1)/60 {
		length = reported * 60
	}
	if state != windowPending && state != windowRolling {
		state = windowFixed
	}
	w := newWindow(id, used, length, reset, state)
	switch {
	case state == windowPending:
		w.Admission = knownAllowed()
	case full(w.UsedPercent):
		// The subscription key has both hard allowances. Pay-as-you-go
		// uses a separate key rather than bypassing them on this login.
		w.Admission = knownBlocked(w.ResetsAt)
	case w.UsedPercent != nil:
		w.Admission = knownAllowed()
	}
	return w
}
