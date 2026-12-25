# Policy

The proxy starts in shadow mode with no tools approved. Flags cover the common cases; a JSON policy file (`--policy policy.json`) holds everything, and flags override it.

```json
{
  "mode": "accelerate",
  "threshold": 0.3,
  "max_per_step": 2,
  "budget": 0.2,
  "follow_lists": 0,
  "ttl": "30s",
  "early_timeout": "10s",
  "trust_annotations": false,
  "verify_rate": 1,
  "tools": {
    "lookup_customer": {},
    "list_orders": {"ttl": "10s"},
    "get_shipment": {"ttl": "60s"},
    "search_kb": {"early": false}
  }
}
```

| Key | Default | Meaning |
| --- | --- | --- |
| `mode` | `shadow` | `off` passes everything through; `shadow` predicts and records but changes nothing; `accelerate` calls approved tools early and serves exact matches. |
| `tools` | none | Tools approved for early calls. Listing a tool states that it is read-only and safe to call ahead of time. Any call to a tool that is not listed acts as a write barrier: it discards everything fetched early in that conversation. So list every read-only tool; mark one `"early": false` to declare it read-only without approving early calls to it. Or turn on `trust_annotations`. |
| `threshold` | 0.3 | Minimum predicted probability for an early call. Lower means more calls answered early and more extra calls. |
| `max_per_step` | 2 | Early calls started after one result. |
| `budget` | 0.2 | Net extra calls allowed per real call. An early call that gets used refunds its cost. |
| `follow_lists` | 0 | List following: once a tool is seen taking its one argument from a list in another tool's result (a fetch taking an id from search results), keep this many unread items of the latest list requested ahead. These calls skip the budget, so it is off by default. |
| `ttl` | 30s | How long an early answer stays usable. Set it per tool to match how fast that data changes. |
| `early_timeout` | 10s | Longest an early call may take. |
| `trust_annotations` | false | Also approve tools the server marks `readOnlyHint: true` in `tools/list`. Annotations are hints from the server, so this is off by default. |
| `verify_rate` | 0 | Share of served answers re-checked against a fresh call in the background. Any difference switches that tool off and is logged. Use 1 for a new tool. |

## Conversations

Prediction needs to know which calls belong to one agent run. The proxy uses the first of:

1. A `Fetchahead-Conversation` header set by the agent.
2. The trace id in `params._meta.traceparent` (OpenTelemetry trace context in MCP, SEP-414).
3. The `Mcp-Session-Id` header (MCP versions before 2026-07-28).

Calls with none of these pass through untouched.

## Admin endpoints

Bound to `--admin` (default `127.0.0.1:7071`). Keep it private.

| Endpoint | |
| --- | --- |
| `GET /healthz` | Liveness. |
| `GET /stats` | Mode, approved tools and counters as JSON. |
| `GET /metrics` | The same counters for Prometheus. |
| `POST /off` | Switch to pass-through at once. |
| `POST /on` | Back to the configured mode. |
