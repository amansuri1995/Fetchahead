# Contributing

Thank you for helping. A few rules keep Fetchahead safe and simple.

1. **Open an issue first** for anything larger than a small fix, so we can agree on the approach.
2. **Sign off your commits** (`git commit -s`) under the [Developer Certificate of Origin](https://developercertificate.org/). There is no contributor licence agreement.
3. **Tests come with the change.** `make test` must pass. Changes to prediction must keep `make golden` passing; changes to the proxy must keep `make interop` passing.
4. **No new dependencies** without a written reason in the pull request. The core uses the Go standard library only.
5. **Safety code needs two reviews.** Anything in `internal/proxy`, `internal/policy` or `internal/canon` changes what can be served to an agent.
6. **Never log argument values or results.** Logs, the ledger and reports carry tool names, timings and keyed hashes only.

## Layout

| Path | What it holds |
| --- | --- |
| `cmd/fetchahead` | The command line. |
| `internal/proxy` | The MCP proxy: serving, early calls, safety rules. |
| `internal/predict` | The next-call predictor (a Go port of `research/tau_scored.py`). |
| `internal/canon` | Canonical JSON and keyed hashes for exact matching. |
| `internal/mcp` | The bits of MCP the proxy reads: JSON-RPC, tools/call, SSE. |
| `internal/policy` | What may be called early. |
| `internal/trace`, `internal/analyze` | Trace readers and the analysis report. |
| `internal/bench` | The replay benchmark and its mock server. |
| `interop` | A check against the official MCP TypeScript SDK. |
| `research` | The Python studies the predictor came from. |
