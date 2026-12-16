package claudecode

import (
	"strconv"
	"testing"
	"time"
)

// The event `claude` logs after a response whose rate-limit headers changed
// a window is a quota with no credential needed to read it.
func TestQuotaFromLog(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	later, earlier := now.Add(time.Hour).Unix(), now.Add(-time.Hour).Unix()
	line := func(info string) string {
		return `{"type":"rate_limit_event","rate_limit_info":` + info + `,"uuid":"u"}`
	}

	q, ok := Harness{}.QuotaFromLog(line(`{"status":"allowed","rateLimitType":"seven_day","unifiedWindows":{"seven_day":{"utilization":0.42,"resetsAt":`+itoa(later)+`},"five_hour":{"utilization":0.9,"resetsAt":`+itoa(earlier)+`}}}`)+"\n", now)
	if !ok {
		t.Fatal("an event with a live window is a quota")
	}
	if w, found := q.Window("seven_day"); !found || w.Utilization != 0.42 || w.ResetsAt.Unix() != later {
		t.Errorf("seven_day = %+v, %v; want 0.42 resetting in an hour", w, found)
	}
	if _, found := q.Window("five_hour"); found {
		t.Error("a window whose reset has passed is the window before, and must be dropped")
	}

	// An older shape: only the window that binds, at the top level.
	q, ok = Harness{}.QuotaFromLog(line(`{"rateLimitType":"five_hour","utilization":0.5,"resetsAt":`+itoa(later)+`}`), now)
	if w, found := q.Window("five_hour"); !ok || !found || w.Utilization != 0.5 {
		t.Errorf("top-level window = %+v, %v, %v; want five_hour at 0.5", w, found, ok)
	}

	for name, out := range map[string]string{
		"nothing logged":  "",
		"another event":   `{"type":"result","usage":{}}`,
		"no utilization":  line(`{"status":"allowed","rateLimitType":"seven_day"}`),
		"only a past one": line(`{"unifiedWindows":{"seven_day":{"utilization":0.99,"resetsAt":` + itoa(earlier) + `}}}`),
		"not JSON":        `{"type":"rate_limit_event"`,
	} {
		if q, ok := (Harness{}).QuotaFromLog(out, now); ok {
			t.Errorf("%s: got a quota %+v, want none", name, q)
		}
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestQuotaFromHeaders(t *testing.T) {
	now := time.Unix(1796254128, 0)
	h := map[string]string{
		"anthropic-ratelimit-unified-status":               "allowed",
		"anthropic-ratelimit-unified-5h-utilization":       "0.31",
		"anthropic-ratelimit-unified-5h-reset":             "1796260000",
		"anthropic-ratelimit-unified-7d-utilization":       "0.14",
		"anthropic-ratelimit-unified-7d-reset":             "1796832000",
		"anthropic-ratelimit-unified-7d_opus-utilization":  "0.5",
		"anthropic-ratelimit-unified-overage-utilization":  "0.9",
		"anthropic-ratelimit-unified-grace-5h-utilization": "0.9",
	}
	q, ok := Harness{}.QuotaFromHeaders(h, now)
	if !ok || len(q.Windows) != 3 {
		t.Fatalf("QuotaFromHeaders = %+v, %v; want three windows", q, ok)
	}
	if w, ok := q.Window("seven_day"); !ok || w.Utilization != 0.14 || w.ResetsAt.Unix() != 1796832000 {
		t.Errorf("seven_day = %+v, %v", w, ok)
	}
	if w, ok := q.Window("five_hour"); !ok || w.Utilization != 0.31 {
		t.Errorf("five_hour = %+v, %v", w, ok)
	}
	if _, ok := q.Window("seven_day_opus"); !ok {
		t.Error("seven_day_opus is missing")
	}
	// A window whose reset has passed says nothing of the one after it.
	q, ok = Harness{}.QuotaFromHeaders(h, time.Unix(1796270000, 0))
	if _, has := q.Window("five_hour"); !ok || has {
		t.Errorf("a window past its reset was kept: %+v", q)
	}
	if _, ok := (Harness{}).QuotaFromHeaders(map[string]string{"anthropic-ratelimit-unified-status": "allowed"}, now); ok {
		t.Error("headers with no window gave a quota")
	}
}
