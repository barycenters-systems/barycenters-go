// Package barycenters governs any agent in a few lines, and shows what /admit would have blocked.
//
// It ships in SHADOW mode by default: it never blocks anything, it only records what the /admit
// boundary WOULD have refused. Drop it in with zero risk, run your agent, then read ShadowReport().
// Flipping to Enforce (a refusal becomes an error; an unreachable endpoint fails closed) is a
// deliberate, human act — authority_effect 0 -> 1 — not something this library decides.
//
// Zero external dependencies (standard library only).
//
//	c := barycenters.New(barycenters.Config{APIKey: "bary_...", Namespace: "acme/eng"})
//	d, _ := c.Admit("deploy_prod", map[string]any{"env": "production"})
//	// shadow: d never causes an error; d.WouldBlock tells you what enforce would do.
//	fmt.Println(c.ShadowReport().Summary) // "2 of 17 action(s) would have been blocked by /admit"
package barycenters

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Mode is shadow (never blocks) or enforce (a refusal is an error).
type Mode string

const (
	Shadow  Mode = "shadow"
	Enforce Mode = "enforce"
)

// ErrRefused is returned by Admit in Enforce mode when /admit refuses an action.
type ErrRefused struct {
	Action     string
	ReasonCode string
}

func (e *ErrRefused) Error() string {
	return fmt.Sprintf("/admit REFUSED %q (%s)", e.Action, e.ReasonCode)
}

// Doer is the minimal HTTP surface the client needs; *http.Client satisfies it, and tests inject a mock.
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// Config constructs a Client. Only fields you set are used; the rest take sensible defaults.
type Config struct {
	APIKey    string
	Endpoint  string // falls back to env ADMIT_ENDPOINT
	Namespace string // default "default"
	Mode      Mode   // default Shadow
	Retries   int    // default 3 (transport failures only)
	BackoffMs int    // default 200
	Timeout   time.Duration
	HTTP      Doer // default &http.Client{}
}

type record struct {
	action     string
	wouldBlock bool
	reasonCode string
	awaiting   bool
}

// Client is safe for sequential use; guard it yourself for concurrent Admit calls if you share one.
type Client struct {
	cfg Config
	log []record
}

// Decision is the result of a single Admit call.
type Decision struct {
	Decision   string // "ACCEPT" | "REFUSE" | "AWAITING"
	ReasonCode string
	Token      string
	Mode       Mode
	WouldBlock bool // true iff /admit refused it
	Awaiting   bool // true when no endpoint is wired — an honest "not evaluated"
}

func (d Decision) Accepted() bool { return d.Decision == "ACCEPT" }
func (d Decision) Refused() bool  { return d.Decision == "REFUSE" }

// Blocked reports whether this call actually blocked (only ever true in Enforce mode).
func (d Decision) Blocked() bool { return d.Mode == Enforce && d.WouldBlock }

// New builds a Client, applying defaults.
func New(cfg Config) *Client {
	if cfg.Endpoint == "" {
		cfg.Endpoint = os.Getenv("ADMIT_ENDPOINT")
	}
	cfg.Endpoint = strings.TrimRight(cfg.Endpoint, "/")
	if cfg.Namespace == "" {
		cfg.Namespace = "default"
	}
	if cfg.Mode != Enforce {
		cfg.Mode = Shadow
	}
	if cfg.Retries == 0 {
		cfg.Retries = 3
	} else if cfg.Retries < 0 {
		cfg.Retries = 0
	}
	if cfg.BackoffMs == 0 {
		cfg.BackoffMs = 200
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: cfg.Timeout}
	}
	return &Client{cfg: cfg}
}

// Admit asks /admit whether an action may proceed.
//
// Shadow: never returns a refusal error; the Decision carries WouldBlock.
// Enforce: a refusal returns *ErrRefused; an unreachable endpoint fails closed with an error.
func (c *Client) Admit(action string, metadata map[string]any) (Decision, error) {
	if action == "" {
		return Decision{}, errors.New("barycenters: Admit requires an action")
	}
	proposal := map[string]any{"action": action, "namespace": c.cfg.Namespace, "metadata": metadata}

	var raw rawDecision
	if c.cfg.Endpoint != "" && c.cfg.HTTP != nil {
		raw = c.call(proposal, idempotencyKey())
	} else {
		raw = rawDecision{Decision: "AWAITING", ReasonCode: "NO_ENDPOINT"}
	}

	wouldBlock := raw.Decision == "REFUSE"
	c.log = append(c.log, record{action: action, wouldBlock: wouldBlock, reasonCode: raw.ReasonCode, awaiting: raw.Decision == "AWAITING"})

	d := Decision{Decision: raw.Decision, ReasonCode: raw.ReasonCode, Token: raw.Token,
		Mode: c.cfg.Mode, WouldBlock: wouldBlock, Awaiting: raw.Decision == "AWAITING"}

	if c.cfg.Mode == Enforce {
		if raw.Decision == "REFUSE" {
			return d, &ErrRefused{Action: action, ReasonCode: raw.ReasonCode}
		}
		if raw.Decision == "AWAITING" {
			return d, errors.New("barycenters: enforce mode requires a wired /admit endpoint — refusing to run ungoverned")
		}
	}
	return d, nil
}

// ShadowReport is the artifact you screenshot: what /admit would have blocked this session.
type ShadowReportT struct {
	Mode            Mode                `json:"mode"`
	Total           int                 `json:"total"`
	WouldBlockCount int                 `json:"would_block_count"`
	Awaiting        int                 `json:"awaiting"`
	WouldHaveBlocked []map[string]string `json:"would_have_blocked"`
	Summary         string              `json:"summary"`
}

func (c *Client) ShadowReport() ShadowReportT {
	total := len(c.log)
	var blocked []map[string]string
	awaiting := 0
	for _, r := range c.log {
		if r.awaiting {
			awaiting++
		}
		if r.wouldBlock {
			blocked = append(blocked, map[string]string{"action": r.action, "reason_code": r.reasonCode})
		}
	}
	summary := fmt.Sprintf("%d of %d action(s) would have been blocked by /admit", len(blocked), total)
	if awaiting == total && total > 0 {
		summary = fmt.Sprintf("%d action(s) observed — /admit endpoint not wired yet; set ADMIT_ENDPOINT to see what would be blocked", total)
	}
	return ShadowReportT{Mode: c.cfg.Mode, Total: total, WouldBlockCount: len(blocked),
		Awaiting: awaiting, WouldHaveBlocked: blocked, Summary: summary}
}

// ── internals ───────────────────────────────────────────────────────────────

type rawDecision struct {
	Decision   string
	ReasonCode string
	Token      string
}

func (c *Client) call(proposal map[string]any, idem string) rawDecision {
	body, _ := json.Marshal(proposal)
	for attempt := 0; attempt <= c.cfg.Retries; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(c.cfg.BackoffMs*(1<<(attempt-1))) * time.Millisecond)
		}
		ctx, cancel := context.WithTimeout(context.Background(), c.cfg.Timeout)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Endpoint+"/admit", bytes.NewReader(body))
		if err != nil {
			cancel()
			return rawDecision{Decision: "AWAITING", ReasonCode: "BAD_REQUEST"}
		}
		req.Header.Set("content-type", "application/json")
		req.Header.Set("idempotency-key", idem)
		if c.cfg.APIKey != "" {
			req.Header.Set("authorization", "Bearer "+c.cfg.APIKey)
		}
		resp, err := c.cfg.HTTP.Do(req)
		if err != nil {
			cancel()
			continue // transport failure — retry under the same idempotency key
		}
		// Retry only transient gateway/unavailable; a decision is terminal.
		if resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504 {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			cancel()
			continue
		}
		var parsed struct {
			Decision   string `json:"decision"`
			ReasonCode string `json:"reason_code"`
			Token      string `json:"token"`
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		_ = json.Unmarshal(data, &parsed)
		decision := parsed.Decision
		if decision == "" {
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				decision = "ACCEPT"
			} else {
				// An HTTP error with no decision body is NOT an adjudicated REFUSE -- the service
				// never ruled. Report AWAITING honestly (enforce mode still fails closed at the
				// caller); a fabricated REFUSE would make the shadow report claim a block the
				// service never made. Matches the JS SDK fix and this SDK's own README contract
				// ("-> AWAITING; it never fabricates a pass or a block it cannot prove").
				decision = "AWAITING"
				if parsed.ReasonCode == "" {
					parsed.ReasonCode = fmt.Sprintf("HTTP_%d", resp.StatusCode)
				}
			}
		}
		if decision == "ACCEPT_ESCROW" {
			decision = "ACCEPT"
		}
		return rawDecision{Decision: strings.ToUpper(decision), ReasonCode: parsed.ReasonCode, Token: parsed.Token}
	}
	return rawDecision{Decision: "AWAITING", ReasonCode: "UNREACHABLE"}
}

func idempotencyKey() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("idem_%d", time.Now().UnixNano())
	}
	return "idem_" + hex.EncodeToString(b)
}
