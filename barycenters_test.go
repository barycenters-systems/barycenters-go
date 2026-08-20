package barycenters

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type mockDoer struct{ fn func(*http.Request) (*http.Response, error) }

func (m mockDoer) Do(r *http.Request) (*http.Response, error) { return m.fn(r) }

func resp(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

// fake /admit: refuses anything containing "prod", accepts the rest.
func fake(seenKeys map[string]int) Doer {
	return mockDoer{fn: func(r *http.Request) (*http.Response, error) {
		if seenKeys != nil {
			seenKeys[r.Header.Get("idempotency-key")]++
		}
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "prod") {
			return resp(403, `{"decision":"REFUSE","reason_code":"POLICY_DENIED"}`), nil
		}
		return resp(200, `{"decision":"ACCEPT","token":"t"}`), nil
	}}
}

func TestDefaultModeIsShadow(t *testing.T) {
	c := New(Config{Endpoint: "https://x", HTTP: fake(nil)})
	if c.cfg.Mode != Shadow {
		t.Fatalf("default mode = %v, want shadow", c.cfg.Mode)
	}
}

func TestShadowNeverBlocksEvenOnRefuse(t *testing.T) {
	c := New(Config{Endpoint: "https://x", HTTP: fake(nil)})
	d, err := c.Admit("deploy_prod", map[string]any{"env": "production"})
	if err != nil {
		t.Fatalf("shadow must not error on refuse: %v", err)
	}
	if !d.Refused() || !d.WouldBlock || d.Blocked() {
		t.Fatalf("shadow refuse: refused=%v wouldBlock=%v blocked=%v", d.Refused(), d.WouldBlock, d.Blocked())
	}
}

func TestShadowReport(t *testing.T) {
	c := New(Config{Endpoint: "https://x", HTTP: fake(nil)})
	c.Admit("read_config", nil)
	c.Admit("deploy_prod", nil)
	c.Admit("delete_prod_db", nil)
	r := c.ShadowReport()
	if r.Total != 3 || r.WouldBlockCount != 2 {
		t.Fatalf("report total=%d wouldBlock=%d", r.Total, r.WouldBlockCount)
	}
	if r.Summary != "2 of 3 action(s) would have been blocked by /admit" {
		t.Fatalf("summary = %q", r.Summary)
	}
}

func TestEnforceRefusalIsAnError(t *testing.T) {
	c := New(Config{Endpoint: "https://x", Mode: Enforce, HTTP: fake(nil)})
	_, err := c.Admit("deploy_prod", nil)
	var re *ErrRefused
	if !errors.As(err, &re) {
		t.Fatalf("enforce refuse: want *ErrRefused, got %v", err)
	}
	if d, err := c.Admit("read_config", nil); err != nil || !d.Accepted() {
		t.Fatalf("enforce accept: d=%v err=%v", d, err)
	}
}

func TestNoEndpointIsHonestAwaiting(t *testing.T) {
	c := New(Config{}) // no endpoint, no ADMIT_ENDPOINT expected in test env
	c.cfg.Endpoint = "" // force
	d, err := c.Admit("deploy_prod", nil)
	if err != nil || !d.Awaiting || d.WouldBlock {
		t.Fatalf("no endpoint: awaiting=%v wouldBlock=%v err=%v", d.Awaiting, d.WouldBlock, err)
	}
}

func TestRetryTransient503ThenSucceedUnderOneKey(t *testing.T) {
	calls := 0
	keys := map[string]int{}
	doer := mockDoer{fn: func(r *http.Request) (*http.Response, error) {
		keys[r.Header.Get("idempotency-key")]++
		calls++
		if calls < 3 {
			return resp(503, ``), nil
		}
		return resp(200, `{"decision":"ACCEPT","token":"t"}`), nil
	}}
	c := New(Config{Endpoint: "https://x", HTTP: doer, BackoffMs: 1, Retries: 3})
	d, err := c.Admit("read_config", nil)
	if err != nil || !d.Accepted() {
		t.Fatalf("retry: d=%v err=%v", d, err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
	if len(keys) != 1 {
		t.Fatalf("idempotency keys = %d, want 1 (at-most-once)", len(keys))
	}
}

func TestADecisionIsTerminalNotRetried(t *testing.T) {
	calls := 0
	doer := mockDoer{fn: func(r *http.Request) (*http.Response, error) {
		calls++
		return resp(403, `{"decision":"REFUSE","reason_code":"X"}`), nil
	}}
	c := New(Config{Endpoint: "https://x", HTTP: doer, BackoffMs: 1, Retries: 5})
	if _, err := c.Admit("deploy_prod", nil); err != nil {
		t.Fatalf("shadow err: %v", err)
	}
	if calls != 1 {
		t.Fatalf("a REFUSE must not be retried: calls = %d", calls)
	}
}
