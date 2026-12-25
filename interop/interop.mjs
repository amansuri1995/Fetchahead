// Interop check: the official MCP TypeScript SDK client talks to the
// official SDK server through the Fetchahead proxy (stateful sessions,
// SSE responses). It checks that every answer is identical to the server's,
// that the predicted call is served early, and that a write in between
// makes Fetchahead go back to the server.
//
// Usage: FETCHAHEAD_BIN=../fetchahead node interop.mjs
import { spawn } from "node:child_process";
import http from "node:http";
import { randomUUID } from "node:crypto";
import { setTimeout as sleep } from "node:timers/promises";
import { z } from "zod";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import { StreamableHTTPServerTransport } from "@modelcontextprotocol/sdk/server/streamableHttp.js";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";

const BIN = process.env.FETCHAHEAD_BIN || "../fetchahead";
const DELAY = 300; // ms per tool call on the server
const counts = { real: {}, early: {} };
const cancelled = new Set();

function makeServer(earlyFlag) {
  const s = new McpServer({ name: "interop-server", version: "1.0.0" });
  const count = (tool) => {
    const bucket = earlyFlag() ? counts.early : counts.real;
    bucket[tool] = (bucket[tool] || 0) + 1;
  };
  s.registerTool("get_order", {
    description: "Look up an order", inputSchema: { order_id: z.string() },
    annotations: { readOnlyHint: true },
  }, async ({ order_id }) => {
    count("get_order");
    await sleep(DELAY);
    const n = order_id.replace("o-", "");
    return { content: [{ type: "text", text: JSON.stringify({ order_id, user_id: `u-${n}`, status: cancelled.has(order_id) ? "cancelled" : "pending" }) }] };
  });
  s.registerTool("get_user", {
    description: "Look up a user", inputSchema: { user_id: z.string() },
    annotations: { readOnlyHint: true },
  }, async ({ user_id }) => {
    count("get_user");
    await sleep(DELAY);
    const n = user_id.replace("u-", "");
    return { content: [{ type: "text", text: JSON.stringify({ user_id, name: `User ${n}`, cancelled: cancelled.has(`o-${n}`) }) }] };
  });
  s.registerTool("cancel_order", {
    description: "Cancel an order", inputSchema: { order_id: z.string() },
    annotations: { readOnlyHint: false, destructiveHint: true },
  }, async ({ order_id }) => {
    count("cancel_order");
    cancelled.add(order_id);
    return { content: [{ type: "text", text: "ok" }] };
  });
  return s;
}

// Stateful Streamable HTTP server, one transport per session.
const transports = new Map();
let currentEarly = false;
const upstream = http.createServer(async (req, res) => {
  const chunks = [];
  for await (const c of req) chunks.push(c);
  const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString()) : undefined;
  const sid = req.headers["mcp-session-id"];
  let t = sid && transports.get(sid);
  if (!t) {
    t = new StreamableHTTPServerTransport({
      sessionIdGenerator: () => randomUUID(),
      onsessioninitialized: (id) => transports.set(id, t),
    });
    await makeServer(() => currentEarly).connect(t);
  }
  currentEarly = !!req.headers["fetchahead-early"];
  await t.handleRequest(req, res, body);
});
await new Promise((r) => upstream.listen(0, "127.0.0.1", r));
const upURL = `http://127.0.0.1:${upstream.address().port}`;

// Start Fetchahead in front of it.
const port = 17000 + Math.floor(Math.random() * 1000);
const px = spawn(BIN, ["proxy", "--upstream", upURL, "--listen", `127.0.0.1:${port}`, "--admin", `127.0.0.1:${port + 1}`,
  "--mode", "accelerate", "--tools", "get_order,get_user", "--quiet"], { stdio: ["ignore", "inherit", "inherit"] });
const proxyURL = `http://127.0.0.1:${port}/mcp`;
for (let i = 0; ; i++) {
  try { const r = await fetch(`http://127.0.0.1:${port + 1}/healthz`); if (r.ok) break; } catch {}
  if (i > 100) throw new Error("proxy did not start");
  await sleep(50);
}

async function session(conv, target) {
  const transport = new StreamableHTTPClientTransport(new URL(target), { requestInit: { headers: { "Fetchahead-Conversation": conv } } });
  const client = new Client({ name: "interop-client", version: "1.0.0" });
  await client.connect(transport);
  return client;
}
const text = (r) => r.content[0].text;
let failures = 0;
const check = (ok, msg) => { console.log(`${ok ? "ok  " : "FAIL"} ${msg}`); if (!ok) failures++; };

try {
  // Learn the pattern get_order -> get_user from a few conversations.
  for (let i = 0; i < 4; i++) {
    const c = await session(`train-${i}`, proxyURL);
    const tools = await c.listTools();
    if (i === 0) check(tools.tools.length === 3, "tools/list passes through");
    const o = await c.callTool({ name: "get_order", arguments: { order_id: `o-${i}` } });
    await sleep(100); // the model "thinks"
    await c.callTool({ name: "get_user", arguments: { user_id: JSON.parse(text(o)).user_id } });
    await c.close();
  }

  // Live conversation through Fetchahead vs the same calls directly.
  const direct = await session("direct-1", `${upURL}/mcp`);
  const wantOrder = text(await direct.callTool({ name: "get_order", arguments: { order_id: "o-77" } }));
  const wantUser = text(await direct.callTool({ name: "get_user", arguments: { user_id: "u-77" } }));
  await direct.close();

  const live = await session("live-1", proxyURL);
  const gotOrder = text(await live.callTool({ name: "get_order", arguments: { order_id: "o-77" } }));
  await sleep(DELAY + 150); // model thinking: long enough for the early call to finish
  const before = counts.real.get_user || 0;
  const t0 = Date.now();
  const gotUser = text(await live.callTool({ name: "get_user", arguments: { user_id: "u-77" } }));
  const ms = Date.now() - t0;
  check(gotOrder === wantOrder, "get_order answer identical to the server's");
  check(gotUser === wantUser, "get_user answer identical to the server's");
  check((counts.early.get_user || 0) >= 1, `server saw an early get_user call (${counts.early.get_user || 0})`);
  check((counts.real.get_user || 0) === before, "the served call did not reach the server again");
  check(ms < DELAY / 2, `get_user answered in ${ms} ms instead of ~${DELAY} ms`);

  // A write between prediction and use must send the call to the server.
  const w = await session("live-2", proxyURL);
  await w.callTool({ name: "get_order", arguments: { order_id: "o-88" } });
  await sleep(DELAY + 150);
  await w.callTool({ name: "cancel_order", arguments: { order_id: "o-88" } });
  const after = text(await w.callTool({ name: "get_user", arguments: { user_id: "u-88" } }));
  check(JSON.parse(after).cancelled === true, "after a write the answer is fresh, not the early one");
  await w.close();
  await live.close();

  const stats = await (await fetch(`http://127.0.0.1:${port + 1}/stats`)).json();
  check(stats.counters.write_barriers >= 1, `write barrier recorded (${stats.counters.write_barriers})`);
  check(stats.counters.fail_open === 0, "no fail-open events");
  console.log(`served early: ${stats.counters.served_early + stats.counters.joined_in_flight}, early calls: ${stats.counters.early_launched}`);
} catch (e) {
  console.error(e);
  failures++;
} finally {
  px.kill("SIGTERM");
  upstream.close();
  for (const t of transports.values()) t.close?.();
}
if (failures) {
  console.error(`${failures} interop check(s) failed`);
  process.exit(1);
}
console.log("interop: all checks passed");
process.exit(0);
