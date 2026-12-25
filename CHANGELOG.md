# Changelog

## v0.1.0 (2026-11-26)

First public release, for pilots.

- `fetchahead analyze`: time split, next-call predictability and projected saving from Claude Code logs, tau-bench trajectories or a simple JSONL format; text, JSON and HTML reports with no argument values.
- `fetchahead proxy`: MCP Streamable HTTP proxy with `shadow` and `accelerate` modes, exact-match serving, write barrier, per-tool time limits, budget, back-off, fail-open, background verification, ledger, `/stats`, Prometheus `/metrics` and an off switch.
- `fetchahead report`: summary of a proxy ledger.
- `fetchahead bench predict` and `bench replay`: free benchmarks on public tau-bench data, with a mock server that returns the recorded answers and detects stale ones.
- Predictor reproduces the research numbers exactly (tau-bench retail: 37.4% exact next call in one guess, 66.8% in three).
- Checked against the official MCP TypeScript SDK client and server (stateful sessions, SSE responses).
