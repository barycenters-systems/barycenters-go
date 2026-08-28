# barycenters (Go)

**Govern any agent, and see what `/admit` would have blocked.** Ships in shadow mode. Zero dependencies (standard library only).

```go
import "github.com/barycenters-systems/barycenters-go"

c := barycenters.New(barycenters.Config{APIKey: "bary_...", Namespace: "acme/eng"}) // shadow by default

d, _ := c.Admit("deploy_prod", map[string]any{"env": "production"})
// shadow: Admit never returns a refusal error. d.WouldBlock tells you what enforce would do.
doTheDeploy()

fmt.Println(c.ShadowReport().Summary)
// → "2 of 17 action(s) would have been blocked by /admit"
```

The `ShadowReport()` is the pitch: you learn exactly which agent actions your policy would have stopped — **before a single one is blocked.**

## When you're ready: enforce

Flipping from shadow to enforce is a deliberate **human** decision (`authority_effect` 0 → 1). The library doesn't decide it.

```go
c := barycenters.New(barycenters.Config{APIKey: "bary_...", Namespace: "acme/eng", Mode: barycenters.Enforce})
if _, err := c.Admit("deploy_prod", nil); err != nil {
    var refused *barycenters.ErrRefused
    if errors.As(err, &refused) { haltCleanly(refused.ReasonCode) }
}
```

In enforce mode an unreachable `/admit` **fails closed**. Retries (default 3, transport failures only, backoff) carry one idempotency key so the service admits **at-most-once**; a decision (ACCEPT/REFUSE) is terminal and never retried.

## Honest by default

No endpoint wired (`ADMIT_ENDPOINT` unset and no `Endpoint`) → the decision is **AWAITING**; it never fabricates a pass or a block it cannot prove.

Authority enters at exactly one point, and it is a human's. This library only ever *asks*.

## MCP side door

Barycenters also exposes a live MCP endpoint — a **side door**, not a wrap of every tool:

- Host: `https://barycenters-admit.fly.dev/mcp/` (never the bare `fly.dev` host)
- Transport: Streamable HTTP
- Tools: `admit`, `check_readiness`
- Spec: <https://barycenters.ai/adapters>

A `GET` without `Accept: text/event-stream` returns **406** (JSON-RPC `-32600`, "Not Acceptable: Client must accept text/event-stream"). That is protocol, not an outage.
