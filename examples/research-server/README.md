# Research server and live test

A small MCP server with two read-only tools over Wikipedia: `search` and `fetch`. It has the shape ChatGPT deep research and company-knowledge connectors expect: `search` returns results with an `id`, a `title` and a `url`, and `fetch` takes one of those ids. It is here to measure Fetchahead on real agents and is not part of the product.

## One-command live test with Claude Code

On a machine with internet access, Go and Claude Code (installed and signed in):

```bash
examples/research-server/live-test.sh ab
```

The script builds Fetchahead and the server, starts them, and has Claude Code answer the 40 questions in [questions.txt](questions.txt) headlessly. Each question goes at random to one of two groups:

- **on:** through Fetchahead in accelerate mode with list following (`--follow-lists 3`);
- **off:** through a second Fetchahead that approves no tools, so it only measures.

At the end, `ab.py` compares the groups: tool waiting per conversation, answer time, reads answered early, upstream calls and model cost, with 95% intervals. It also prints the Gate 0 numbers from the group with Fetchahead off, whose reads all reached the server. Everything, including each answer, lands in `runs/`.

`examples/research-server/live-test.sh shadow` sends every question through Fetchahead in shadow mode instead, which makes no extra calls and changes no answers, and prints the Gate 0 numbers with `gate0.py`.

Options: a different question file as the second argument, a Claude model name as the third (for example `sonnet`), `FOLLOW_LISTS=2`, and `RESEARCH_SERVER_FLAGS="-extra-latency 500ms"` to mimic a slower source (say so when you report results measured with it).

## Run the pieces yourself

```bash
go build -o fetchahead ./cmd/fetchahead
go run ./examples/research-server -rank-log ranks.jsonl       # serves http://127.0.0.1:8787/mcp
./fetchahead proxy --upstream http://127.0.0.1:8787 --mode shadow \
  --tools search,fetch --follow-lists 3 --ledger ledger.jsonl  # agents connect to http://127.0.0.1:7070/mcp
```

Then connect an agent:

- **Claude Code:** `claude mcp add --transport http wiki http://127.0.0.1:7070/mcp`
- **Cursor:** add `{"mcpServers": {"wiki": {"url": "http://127.0.0.1:7070/mcp"}}}` to `~/.cursor/mcp.json`.
- **ChatGPT developer mode:** needs a public HTTPS address, for example `cloudflared tunnel --url http://127.0.0.1:7070`; add `https://<tunnel address>/mcp` as a connector with no authentication.
- **Your own agent:** send a `Fetchahead-Conversation: <conversation id>` header on every request.

Read the numbers with `python3 -I examples/research-server/gate0.py ranks.jsonl ledger.jsonl` and `./fetchahead report ledger.jsonl`.

## What Gate 0 checks

The share of fetches that open one of the top 3 results of the latest search (need 60% or more), fetches per search (2 or more), the median fetch time (300 ms or more) and the median time from a search answer to the next fetch (at least the fetch time). The rank log holds result positions and timings only, never queries, ids or text, and it keeps Fetchahead's own early calls apart from the agent's.

## Good to know

- **Conversation labels.** `live-test.sh` gives every question its own `Fetchahead-Conversation` header. With other clients, the server hands out an `Mcp-Session-Id`, which clients on MCP's 2025 versions send back and Fetchahead uses as the label; clients on the July 2026 stateless version send none, so their calls pass through until v0.2.
- **List following costs extra reads**: up to `--follow-lists` unread results of the latest search are requested at a time, and any the agent never opens are wasted calls. That is why it is off by default; `ab.py` reports the upstream calls for both groups.
- **Wikipedia etiquette.** The server identifies itself with a User-Agent naming this project. Keep request rates modest.
