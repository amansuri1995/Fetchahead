# Research server

A small MCP server with two read-only tools over Wikipedia: `search` and `fetch`. It has the shape ChatGPT deep research and company-knowledge connectors expect: `search` returns results with an `id`, a `title` and a `url`, and `fetch` takes one of those ids. It is here to measure Fetchahead on real agents and is not part of the product.

## Run it behind Fetchahead

```bash
go build -o fetchahead ./cmd/fetchahead
go run ./examples/research-server -rank-log ranks.jsonl      # serves http://127.0.0.1:8787/mcp

./fetchahead proxy --upstream http://127.0.0.1:8787 --mode shadow \
  --tools search,fetch --ledger shadow.jsonl                  # agents connect to http://127.0.0.1:7070/mcp
```

Shadow mode makes no extra calls and changes no answers; it records what Fetchahead would have done.

## Connect a real agent

- **Claude Code:** `claude mcp add --transport http wiki-research http://127.0.0.1:7070/mcp`
- **Cursor:** add `{"mcpServers": {"wiki-research": {"url": "http://127.0.0.1:7070/mcp"}}}` to `~/.cursor/mcp.json`.
- **ChatGPT developer mode:** needs a public HTTPS address, for example `cloudflared tunnel --url http://127.0.0.1:7070`; add `https://<tunnel address>/mcp` as a connector with no authentication.
- **Your own agent:** send a `Fetchahead-Conversation: <conversation id>` header on every request.

Then ask questions that need several articles to answer.

## Read the numbers

```bash
python3 -I examples/research-server/gate0.py ranks.jsonl shadow.jsonl
./fetchahead report shadow.jsonl
```

`gate0.py` prints the Gate 0 measures: the share of fetches that open one of the top 3 results of the latest search (need 60% or more), fetches per search (2 or more), the median fetch time (300 ms or more) and the median time from a search answer to the next fetch (at least the fetch time). The rank log holds result positions and timings only, never queries, ids or text.

## Good to know

- **Conversation labels.** The server hands out an `Mcp-Session-Id` on `initialize`. Clients on MCP's 2025 versions send it back, and Fetchahead v0.1 uses it as the conversation label. Clients on the July 2026 stateless version send none, so their calls pass through until v0.2.
- **v0.1 under-predicts this workload.** In a scripted run of 60 conversations where every fetch opened result 1 or 2, v0.1 predicted 20% of first fetches and none of the second: its budget throttled most guesses, and it does not track which results were already read. v0.2's list-to-detail prefetch is aimed at this. The rank log measures the agent's side on its own, so Gate 0 does not depend on the predictor.
- **Slower sources.** `-extra-latency 500ms` adds a fixed delay to every call; say so whenever you report numbers measured with it.
- **Wikipedia etiquette.** The server identifies itself with a User-Agent naming this project. Keep request rates modest.
