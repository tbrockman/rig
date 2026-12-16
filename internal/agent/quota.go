package agent

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Usage has two kinds, kept apart. Consumption (harness.go) is tokens, from
// the harness's own event log, which every harness has. A quota is a
// subscription's window: a fraction used and a time it resets, read from
// the provider with the credential, and it exists only for some
// credentials: an OAuth login has one, an API key has none. A threshold or
// a budget names which kind it means, and the watch evaluates what exists.

// Quota is what the provider says of a credential's windows.
type Quota struct {
	Windows []Window
	Fetched time.Time
	Source  string // whose credential answered (QuotaRequest.Source)
}

// LoggedQuota is a harness whose own event log carries the provider's
// windows, as its last response reported them: a second source for a quota,
// for when no credential on this host can ask the provider (a setup-token
// lacks the scope, and a host login expires when nobody is logged in to
// refresh it). It is the agent's own credential's number, with no
// credential needed to read it, and it is the guest's word: as trustworthy
// as the token count the same log gives, and no more. LastQuotaCmd is a
// guest command printing the newest such event, or nothing; QuotaFromLog
// parses it, dropping a window whose reset time has passed, since what the
// log says of it is the window before.
type LoggedQuota interface {
	LastQuotaCmd() string
	QuotaFromLog(out string, now time.Time) (*Quota, bool)
}

// ReportedQuota is a harness whose provider states the windows in the
// headers of its ordinary responses: a third source for a quota, and the
// only one that is this host's own observation. When the credential is
// proxied, rig's plugin writes those headers to the proxy's log for every
// response to a request that carried the real value (internal/proxy,
// report.go): the agent cannot write there, and cannot use the credential
// without passing there. QuotaReport names the host that answers and the
// prefix of the header names; QuotaFromHeaders parses one response's,
// dropping a window whose reset time has passed.
type ReportedQuota interface {
	QuotaReport() (host, prefix string)
	QuotaFromHeaders(headers map[string]string, now time.Time) (*Quota, bool)
}

// Window is one rate-limit window: five_hour, seven_day, and whatever else
// the provider reports.
type Window struct {
	Name        string
	Utilization float64 // 0 to 1
	ResetsAt    time.Time
}

// Window finds a window by name; ok is false when the quota has none, or
// there is no quota.
func (q *Quota) Window(name string) (Window, bool) {
	if q == nil {
		return Window{}, false
	}
	for _, w := range q.Windows {
		if w.Name == name {
			return w, true
		}
	}
	return Window{}, false
}

// String is the quota for an operator, one window per line.
func (q *Quota) String() string {
	if q == nil || len(q.Windows) == 0 {
		return "no quota: the credential has no subscription window (an API key), or none was read"
	}
	ws := append([]Window(nil), q.Windows...)
	sort.Slice(ws, func(i, j int) bool { return ws[i].Name < ws[j].Name })
	var lines []string
	for _, w := range ws {
		reset := ""
		if !w.ResetsAt.IsZero() {
			reset = fmt.Sprintf(", resets %s (in %s)", w.ResetsAt.UTC().Format(time.RFC3339), Age(int64(time.Until(w.ResetsAt).Seconds())))
		}
		lines = append(lines, fmt.Sprintf("%-18s %3.0f%%%s", w.Name, w.Utilization*100, reset))
	}
	return strings.Join(lines, "\n")
}
