# Changelog

## Unreleased

- **Module path is now `github.com/amansuri1995/Fetchahead`**, matching the repository name. Install with `go install github.com/amansuri1995/Fetchahead/cmd/fetchahead@latest`. The `v0.1.0` tag kept the old lower-case path, so it is not published here; the next tagged release carries the new path.
- README and benchmark notes now say plainly that all numbers are offline replays, and add the results with recorded τ²-bench step timings.
- Release workflow: container image names are lower-cased, as registries require.
- Website deploys are manual until the landing page is updated.
- `examples/research-server`: a search-and-fetch MCP server over Wikipedia for measuring Fetchahead on real agents, with a rank log (result positions and timings, never queries or ids) and `gate0.py` to read it.
- **List following** (`--follow-lists N`, policy `follow_lists`): once a tool is seen taking its one argument from a list in another tool's result, keep the next N unread items of the latest list requested ahead. Calls skip the budget but obey pauses, back-off, the write barrier and exact-match serving. Off by default. Ledger lines it makes or serves carry `"kind":"follow"`.
- `examples/research-server/live-test.sh`: a live A/B test with Claude Code (each question at random through Fetchahead or not) and `ab.py` to compare the groups. The rank log now keeps Fetchahead's own early calls apart from the agent's.
- README: no replay numbers on the front page; real-world results will be published there first. Offline benchmarks stay in docs/BENCHMARK.md.

## v0.1.0 (2026-11-26)

First release, for pilots. Built and tested; not published as a tagged release.

- `fetchahead analyze`: time split, next-call predictability and projected saving from Claude Code logs, tau-bench trajectories or a simple JSONL format; text, JSON and HTML reports with no argument values.
- `fetchahead proxy`: MCP Streamable HTTP proxy with `shadow` and `accelerate` modes, exact-match serving, write barrier, per-tool time limits, budget, back-off, fail-open, background verification, ledger, `/stats`, Prometheus `/metrics` and an off switch.
- `fetchahead report`: summary of a proxy ledger.
- `fetchahead bench predict` and `bench replay`: free benchmarks on public tau-bench data, with a mock server that returns the recorded answers and detects stale ones.
- Predictor reproduces the research numbers exactly (tau-bench retail: 37.4% exact next call in one guess, 66.8% in three).
- Checked against the official MCP TypeScript SDK client and server (stateful sessions, SSE responses).
