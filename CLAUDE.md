# Notes for AI coding assistants

Read README.md and CONTRIBUTING.md first.

## Rules
- Go standard library only in the product. Ask before adding any dependency.
- Fail open: any error inside the proxy must send the call to the server untouched.
- Never log, store or print argument values or tool results. Use `canon.Short(key)` hashes.
- Imports run one way: `cmd` -> `internal/*`. `internal/canon`, `internal/mcp` and `internal/predict` import nothing else from this module except `canon`.
- Changes to `internal/proxy`, `internal/policy` or `internal/canon` need a test for the safety rule they touch.

## Commands
- `make test` (vet + race tests), `make lint`, `make fuzz`
- `make golden` (predictor vs research numbers, downloads public data)
- `make interop` (official MCP TypeScript SDK through the proxy)
- `make bench` (full replay benchmark)
