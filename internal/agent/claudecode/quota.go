package claudecode

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tbrockman/rig/internal/agent"
)

// usageEndpoint is where a Claude subscription reports its rate-limit
// windows for an OAuth login, with the OAuth beta header; what `claude`
// itself reads to show the usage bars. An API key has no such thing, which
// is why a quota is the credential's, not the harness's, to have. The
// request is described here and made by the host (cmd/rig): this package
// is in the guest build too, which carries no HTTP client.
const usageEndpoint = "https://api.anthropic.com/api/oauth/usage"

// QuotaRequests names the requests for the credential among vars, best
// first: the access token inside a CLAUDE_CREDENTIALS_B64 snapshot, which
// is a full login; CLAUDE_CODE_OAUTH_TOKEN, which the endpoint refuses when
// it came from `claude setup-token` (that token lacks the user:profile
// scope; DEV_NOTES) but is tried since not every token is one; and then
// this host's own Claude login, assumed to be the same account, which is
// what one mission's overseer read by hand. An API key alone, with no
// login on the host, is no quota and no error. A token goes into its
// request's headers and nowhere else.
func (Harness) QuotaRequests(vars map[string]string) ([]agent.QuotaRequest, error) {
	var reqs []agent.QuotaRequest
	add := func(source, token string) {
		if token != "" {
			reqs = append(reqs, quotaRequest(source, token))
		}
	}
	if snap := vars["CLAUDE_CREDENTIALS_B64"]; snap != "" {
		raw, err := base64.StdEncoding.DecodeString(snap)
		if err != nil {
			return nil, fmt.Errorf("CLAUDE_CREDENTIALS_B64: %w", err)
		}
		token, err := accessToken(raw)
		if err != nil {
			return nil, fmt.Errorf("CLAUDE_CREDENTIALS_B64: %w", err)
		}
		add("the credential file's login snapshot (CLAUDE_CREDENTIALS_B64)", token)
	}
	add("the credential file's CLAUDE_CODE_OAUTH_TOKEN", vars["CLAUDE_CODE_OAUTH_TOKEN"])
	if raw, err := os.ReadFile(hostLoginFile()); err == nil {
		if token, err := accessToken(raw); err == nil {
			add("this host's own Claude login ("+hostLoginFile()+"), assumed to be the same account", token)
		}
	}
	return reqs, nil
}

var _ agent.ReportedQuota = Harness{}

// The headers a subscription's windows come in, on every response of the
// API to an OAuth login: anthropic-ratelimit-unified-<window>-utilization,
// a fraction, and -<window>-reset, Unix seconds, with <window> as 5h, 7d
// and the like. What `claude` itself reads to write the rate_limit_event
// QuotaFromLog parses. Others under the prefix (status, overage-*, grace-*)
// are not windows and are left alone.
const (
	quotaHost   = "api.anthropic.com"
	quotaPrefix = "anthropic-ratelimit-unified-"
)

// QuotaReport names the response headers that carry the windows.
func (Harness) QuotaReport() (host, prefix string) { return quotaHost, quotaPrefix }

// QuotaFromHeaders is the windows in one response's headers.
func (Harness) QuotaFromHeaders(headers map[string]string, now time.Time) (*agent.Quota, bool) {
	q := &agent.Quota{Fetched: now}
	for name, value := range headers {
		short, ok := strings.CutPrefix(strings.ToLower(name), quotaPrefix)
		if !ok {
			continue
		}
		short, ok = strings.CutSuffix(short, "-utilization")
		if !ok {
			continue
		}
		window, ok := windowName(short)
		if !ok {
			continue
		}
		used, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || used < 0 {
			continue
		}
		w := agent.Window{Name: window, Utilization: used}
		if secs, err := strconv.ParseInt(strings.TrimSpace(headers[quotaPrefix+short+"-reset"]), 10, 64); err == nil && secs > 0 {
			w.ResetsAt = time.Unix(secs, 0)
			if !w.ResetsAt.After(now) {
				continue
			}
		}
		q.Windows = append(q.Windows, w)
	}
	return q, len(q.Windows) > 0
}

// windowName turns a header's window (5h, 7d, 7d_opus) into the name the
// usage endpoint and the manifest use (five_hour, seven_day,
// seven_day_opus); ok is false for what is not a window.
func windowName(short string) (string, bool) {
	base, rest, _ := strings.Cut(short, "_")
	var name string
	switch base {
	case "5h":
		name = "five_hour"
	case "7d":
		name = "seven_day"
	default:
		return "", false
	}
	if rest != "" {
		name += "_" + rest
	}
	return name, true
}

// hostLoginFile is where `claude` keeps the login on this host.
func hostLoginFile() string {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".claude")
	}
	return filepath.Join(dir, ".credentials.json")
}

// accessToken is the OAuth access token inside a credentials file.
func accessToken(raw []byte) (string, error) {
	var snap struct {
		OAuth struct {
			AccessToken string `json:"accessToken"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		return "", err
	}
	return snap.OAuth.AccessToken, nil
}

func quotaRequest(source, token string) agent.QuotaRequest {
	return agent.QuotaRequest{
		Source: source,
		URL:    usageEndpoint,
		Headers: map[string]string{
			"Authorization":  "Bearer " + token,
			"anthropic-beta": "oauth-2025-04-20",
			"Accept":         "application/json",
			"User-Agent":     "claude-code/2.1.314 (rig)",
		},
		Parse: parseQuota,
	}
}

// parseQuota reads the endpoint's answer: an object per window, each with
// a utilization in percent and a reset time, under whatever names the
// provider uses (five_hour, seven_day, and per-model variants). Anything
// else at the top level is ignored.
func parseQuota(body []byte, now time.Time) (*agent.Quota, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, fmt.Errorf("the usage endpoint's answer is not JSON: %w", err)
	}
	q := &agent.Quota{Fetched: now}
	for name, raw := range top {
		var w struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    string   `json:"resets_at"`
		}
		if json.Unmarshal(raw, &w) != nil || w.Utilization == nil {
			continue
		}
		win := agent.Window{Name: name, Utilization: *w.Utilization / 100}
		if t, err := time.Parse(time.RFC3339, w.ResetsAt); err == nil {
			win.ResetsAt = t
		}
		q.Windows = append(q.Windows, win)
	}
	if len(q.Windows) == 0 {
		return nil, fmt.Errorf("the usage endpoint's answer names no window: %s", agent.Clean(string(body), 200))
	}
	return q, nil
}

var _ agent.LoggedQuota = Harness{}

// quotaEvent is the line `claude` writes to its event stream when a
// response's rate-limit headers changed what it knows of the windows.
const quotaEvent = `{"type":"rate_limit_event"`

// LastQuotaCmd prints the newest rate-limit event in the log, read from the
// end: the events are a few an hour in a log that runs to gigabytes.
func (Harness) LastQuotaCmd() string {
	return fmt.Sprintf(`test -s %[1]s && tac %[1]s | grep -a -m1 -F '%[2]s'; true`, agent.EventsPath, quotaEvent)
}

// QuotaFromLog reads that event: a window per entry of unifiedWindows, or,
// from a `claude` that names only the one that binds, that one. The event
// carries no time of its own, so the quota is as of the agent's last
// response that changed a window.
func (Harness) QuotaFromLog(out string, now time.Time) (*agent.Quota, bool) {
	line := strings.TrimSpace(out)
	if i := strings.LastIndexByte(line, '\n'); i >= 0 {
		line = line[i+1:]
	}
	type window struct {
		Utilization *float64 `json:"utilization"`
		ResetsAt    int64    `json:"resetsAt"`
	}
	var ev struct {
		Info struct {
			window
			Type    string            `json:"rateLimitType"`
			Windows map[string]window `json:"unifiedWindows"`
		} `json:"rate_limit_info"`
	}
	if !strings.HasPrefix(line, quotaEvent) || json.Unmarshal([]byte(line), &ev) != nil {
		return nil, false
	}
	ws := ev.Info.Windows
	if len(ws) == 0 && ev.Info.Type != "" {
		ws = map[string]window{ev.Info.Type: ev.Info.window}
	}
	q := &agent.Quota{Fetched: now}
	for name, w := range ws {
		if w.Utilization == nil {
			continue
		}
		win := agent.Window{Name: name, Utilization: *w.Utilization}
		if w.ResetsAt > 0 {
			if win.ResetsAt = time.Unix(w.ResetsAt, 0); !win.ResetsAt.After(now) {
				continue
			}
		}
		q.Windows = append(q.Windows, win)
	}
	return q, len(q.Windows) > 0
}
