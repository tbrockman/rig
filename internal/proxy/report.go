package proxy

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// A report is what a provider answered about a credential, as the plugin
// saw it: the response headers a rule asked for (Rule.Report), written to
// the proxy's log for a response to a request that carried the real value.
// The guest cannot write that log, holds no value to make such a request
// with except through this proxy, and cannot use the credential any other
// way; so a report is this host's own observation of every use of it, and
// what it says (a subscription's rate-limit windows) is not the guest's
// word. See docs/DESIGN.md, "The proxy's reports".

// ReportMark opens a report in the plugin's log message (plugin/src/rules.rs,
// REPORT_MARK).
const ReportMark = "rig-report"

// Report is one response's headers, as logged.
type Report struct {
	At      time.Time
	Host    string
	Status  int
	Headers map[string]string
}

// reportLine is a whole log line carrying a report: witmproxy's timestamp,
// INFO, the spans it was logged in, the target the plugin logger alone
// writes under, the mark and the JSON. Anchored at both ends, and a span's
// fields may hold no brace, because other lines of the log quote what a
// guest sent (an authority, a URL): text a guest chose can appear after a
// line's own start, never as one, and never as a span that closes early.
// witmproxy escapes control characters in a plugin's message, so the JSON
// is on the line it started on.
var reportLine = regexp.MustCompile(`^(\S+)\s+INFO (?:\w+\{[^{}]*\}:)* plugins::guest: ` + ReportMark + ` (\{.*\})$`)

// ParseReport reads one log line; ok is false for any other line.
func ParseReport(line string) (Report, bool) {
	m := reportLine.FindStringSubmatch(strings.TrimRight(line, "\r\n"))
	if m == nil {
		return Report{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, m[1])
	if err != nil {
		return Report{}, false
	}
	var body struct {
		Host    string            `json:"host"`
		Status  int               `json:"status"`
		Headers map[string]string `json:"headers"`
	}
	if err := json.Unmarshal([]byte(m[2]), &body); err != nil || body.Host == "" || len(body.Headers) == 0 {
		return Report{}, false
	}
	return Report{At: at, Host: body.Host, Status: body.Status, Headers: body.Headers}, true
}

// LastReportIn is the newest report about host among a log's lines whose
// headers keep says count (nil keeps any): a provider's error may carry
// some of the headers and not the ones wanted.
func LastReportIn(log []byte, host string, keep func(Report) bool) (Report, bool) {
	mark := []byte("plugins::guest: " + ReportMark + " ")
	for end := len(log); end > 0; {
		at := bytes.LastIndex(log[:end], mark)
		if at < 0 {
			break
		}
		start := bytes.LastIndexByte(log[:at], '\n') + 1
		stop := bytes.IndexByte(log[at:], '\n')
		if stop < 0 {
			stop = len(log) - at
		}
		if r, ok := ParseReport(string(log[start : at+stop])); ok && r.Host == host && (keep == nil || keep(r)) {
			return r, true
		}
		end = start
	}
	return Report{}, false
}

// reportLogs is how many of an instance's daily logs are searched, newest
// first: today's, and yesterday's for an agent quiet since before midnight.
const reportLogs = 2

// LastReport is the newest report about host in the instance's log, which
// witmproxy keeps in the instance's root as witmproxy.<date>.log.
func (i Instance) LastReport(host string, keep func(Report) bool) (Report, bool) {
	root, err := i.Root()
	if err != nil {
		return Report{}, false
	}
	logs, _ := filepath.Glob(filepath.Join(root, "witmproxy.*.log"))
	sort.Sort(sort.Reverse(sort.StringSlice(logs)))
	if len(logs) > reportLogs {
		logs = logs[:reportLogs]
	}
	for _, path := range logs {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if r, ok := LastReportIn(data, host, keep); ok {
			return r, true
		}
	}
	return Report{}, false
}
