# Trace formats

`fetchahead analyze` reads three formats and detects which one a file uses.

| Format | Where it comes from | Timing |
| --- | --- | --- |
| Claude Code session logs | `~/.claude/projects/*/*.jsonl` | Yes |
| tau-bench trajectories | `historical_trajectories/*.json` in the tau-bench repository | No |
| Fetchahead JSONL | Your own logs, converted (below) | Optional |

## Fetchahead JSONL

One tool call per line, in call order within each conversation. Only `tool` is required.

```json
{"conversation":"ticket-17","tool":"lookup_customer","args":{"email":"a@b.com"},"result":{"customer_id":"c-9"},"start":"2026-11-20T10:00:01.200Z","end":"2026-11-20T10:00:02.000Z","user_turn_before":true}
{"conversation":"ticket-17","tool":"list_orders","args":{"customer_id":"c-9"},"result":{"orders":[{"order_id":"o-4"}]},"start":"2026-11-20T10:00:03.000Z","latency_ms":1100}
```

| Field | Meaning |
| --- | --- |
| `conversation` | Groups calls into one agent run. Default `default`. |
| `tool` | Tool name. Required. |
| `args` | Arguments as a JSON object (or a JSON string holding one). |
| `result` | The tool's result: any JSON value, or text. Used to learn where later arguments come from. |
| `is_error` | `true` if the call failed. |
| `start`, `end` | RFC 3339 timestamps. Give `latency_ms` instead of `end` if easier. |
| `user_turn_before` | `true` if a user message came between the previous call and this one. Calls without a user turn in between are "back to back": those are the ones Fetchahead can start early. |
| `conversation_start`, `conversation_end` | Optional bounds of the whole run, for the time split. Without them the first call start and last call end are used. |

Arguments and results are read on your machine to measure predictability. The report contains tool names and numbers only.

Gaps and calls longer than 10 minutes are treated as idle time (a laptop asleep, a user away) and left out of the timing.
