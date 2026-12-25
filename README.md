# Fetchahead

**Your agent's next lookup, already done.**

> **Status: alpha.** We are measuring Fetchahead on real agents now. Results from those live tests will be published here first, with the raw data.

Fetchahead is a light-weight proxy that sits between an AI agent and its MCP tool server. It learns which read-only call usually comes next, makes that call while the model is still thinking, and returns the answer at once if the agent asks for exactly that call. If the guess is wrong, nothing changes: the call goes to the server as usual.

```text
without:  model thinks ──► get_order ──► (wait 500 ms) ──► model thinks ──► get_user ──► (wait 500 ms) ──►
with:     model thinks ──► get_order ──► (wait 500 ms) ──► model thinks ──► get_user ──► answered at once
                                                       └── Fetchahead calls get_user early ──┘
```

It works best where each call takes its arguments from the last result: research agents that search and then fetch what they found, and support or operations agents that look up a customer, then their orders, then a shipment.

## Results

Real-world results will appear here first, from live tests with Claude Code and other agents on a public search-and-fetch server, together with the raw ledgers so anyone can check them. The free offline benchmark and its method are in [docs/BENCHMARK.md](docs/BENCHMARK.md).

## Quick start

There is no tagged release yet. Build from source with Go 1.24 or newer:

```bash
go install github.com/amansuri1995/Fetchahead/cmd/fetchahead@latest
```

Signed release binaries and a Docker image (`ghcr.io/amansuri1995/fetchahead`) come with the first tagged release; npm, PyPI and Homebrew packages follow in v0.2.

### 1. Analyze: is it worth it for your agent?

Point Fetchahead at traces you already have. Nothing leaves your machine, and the report holds tool names and timings only.

```bash
fetchahead analyze --read-only lookup_customer,list_orders,get_shipment traces.jsonl --html report.html
```

It reads Claude Code session logs, tau-bench trajectories and a simple JSONL format ([docs/TRACE_FORMAT.md](docs/TRACE_FORMAT.md)). You get the share of time spent waiting for tools, how predictable the next call is, the projected saving and a one-line verdict.

### 2. Shadow: watch it predict, with no effect

```bash
fetchahead proxy --upstream http://localhost:8000 --mode shadow \
  --tools lookup_customer,list_orders,get_shipment --ledger shadow.jsonl
```

Point your agent at `http://127.0.0.1:7070` with the same path it used for the server (for example `/mcp`). Shadow mode never makes an extra call and never changes an answer; it records what it would have done. Then:

```bash
fetchahead report shadow.jsonl
```

### 3. Accelerate: approved tools only

```bash
fetchahead proxy --upstream http://localhost:8000 --mode accelerate \
  --tools lookup_customer,list_orders,get_shipment --verify-rate 1
```

Only the tools you list are ever called early. `--verify-rate 1` re-checks every early answer against a fresh call in the background and switches a tool off on any difference; lower it once you trust a tool.

Health, counters and the off switch are on a private port: `curl 127.0.0.1:7071/stats`, `curl 127.0.0.1:7071/metrics` (Prometheus), `curl -X POST 127.0.0.1:7071/off`.

## How it decides

The predictor is plain counting, learned from your own traffic: which tool tends to follow the last one or two, and which field of an earlier result or argument each argument usually comes from (an `order_id` taken from the previous result, for instance). Each guess gets a probability; only guesses above the threshold (default 0.3) are made, within a budget of extra calls. Offline accuracy figures are in [docs/BENCHMARK.md](docs/BENCHMARK.md).

**List following** (`--follow-lists 3`) is for agents that search and then read what they found. Once Fetchahead has seen that a tool takes its one argument from a list in another tool's result, such as a fetch taking an id from search results, it keeps the next three unread items of the latest list requested ahead. It is off by default because it makes extra reads: up to that many unread items are requested at a time, and any the agent never opens are wasted calls.

## Safety rules

- **Default deny.** Only tools you approve (or, with `--trust-annotations`, tools the server marks `readOnlyHint`) are ever called early.
- **Exact match.** An early answer is used only for the identical tool and arguments, in the same conversation, for the same caller.
- **Fresh.** Early answers expire after `--ttl` (default 30 s).
- **Write barrier.** Any call to a tool not known to be read-only discards every stored and in-flight early answer of that conversation.
- **Never errors.** Error results, failed calls and "input required" results are never reused.
- **Same credentials.** An early call carries the caller's own headers, held in memory only while the conversation is active.
- **Budget.** Net extra calls are capped at `--budget` per real call (default 0.2).
- **Back-off.** Early calls to a tool pause, with growing delay, when they fail; a 429 or 5xx from the server pauses them all.
- **Fail open.** Any internal problem sends the call to the server untouched.
- **Private by design.** The ledger and reports hold tool names and keyed hashes, never argument values or results. No telemetry leaves your machine.

## Benchmark it yourself, for free

```bash
make tau-bench                       # downloads the public trajectories (about 50 MB)
fetchahead bench predict --data data/tau-bench/historical_trajectories
fetchahead bench replay  --data data/tau-bench/historical_trajectories --scale 1 --concurrency 200
```

See [docs/BENCHMARK.md](docs/BENCHMARK.md) for the method and [docs/PILOT.md](docs/PILOT.md) for a cheap path from here to a live pilot.

## Test it on a real agent

[examples/research-server](examples/research-server) is a small search-and-fetch MCP server over Wikipedia, with a one-command live test: `examples/research-server/live-test.sh ab` has Claude Code answer research questions, sends each at random through Fetchahead or not, and compares the two groups. The server's rank log records which search results agents open, with no queries or ids stored.

## Limits today

- MCP over Streamable HTTP. Local stdio servers and webhook tools (Vapi, Retell) are not supported yet; a wrapper for local servers comes in v0.2.
- Calls need a conversation label: a `Fetchahead-Conversation` header, trace context in `_meta`, or the older MCP spec's `Mcp-Session-Id`. MCP's July 2026 stateless version and ChatGPT's session ID come in v0.2; calls without a label pass through untouched.
- One upstream server per proxy.
- Agents whose arguments are free text (coding agents reading files, for example) are hard to predict exactly; `analyze` tells you before you deploy anything.
- Version 0.x: interfaces and flags may change.

## Project

- Licence: [Apache-2.0](LICENSE). The core stays open source.
- Security: see [SECURITY.md](SECURITY.md) for reporting and for verifying release signatures.
- Contributing: see [CONTRIBUTING.md](CONTRIBUTING.md).
- Changes: [CHANGELOG.md](CHANGELOG.md).
