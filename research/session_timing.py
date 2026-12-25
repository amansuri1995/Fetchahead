"""Crude test of claims 1 and 2 on real agent logs: how much of an agent's time is spent
waiting on tools, and how long does the model "think" before each call?

Works on Claude Code session logs (one JSONL file per session). On your own laptop:
    python3 session_timing.py ~/.claude/projects/*/*.jsonl  out_dir

For every task (one user message until the agent's final reply):
  wall      = time from your message to the agent's last output
  tool time = time during which at least one tool was running (parallel calls not
              double counted)
For every tool call:
  tool_s    = tool finished - tool requested
  think_s   = tool requested - previous event (your message or the last tool result);
              this is the window speculation could pre-run the call in
"""

import csv
import glob
import json
import re
import statistics
import sys
from datetime import datetime
from pathlib import Path


def ts(s):
    return datetime.fromisoformat(s.replace("Z", "+00:00")).timestamp()


def union(ivs):
    total, cur = 0.0, None
    for s, e in sorted(ivs):
        if cur is None or s > cur[1]:
            if cur:
                total += cur[1] - cur[0]
            cur = [s, e]
        else:
            cur[1] = max(cur[1], e)
    return total + (cur[1] - cur[0] if cur else 0.0)


def is_user_text(r):
    c = r.get("message", {}).get("content")
    if isinstance(c, str):
        return True
    return isinstance(c, list) and any(x.get("type") == "text" for x in c) and not any(
        x.get("type") == "tool_result" for x in c)


def turns(path):
    rows = [json.loads(l) for l in open(path) if l.strip()]
    rows = [r for r in rows if r.get("type") in ("user", "assistant") and r.get("timestamp")
            and not r.get("isSidechain")]
    cur = None
    for r in rows:
        if r["type"] == "user" and is_user_text(r):
            if cur and cur["events"]:
                yield cur
            text = r["message"]["content"]
            text = text if isinstance(text, str) else " ".join(x.get("text", "") for x in text if x.get("type") == "text")
            text = re.sub(r"<system-reminder>.*?</system-reminder>", "", text, flags=re.S).strip()
            cur = {"start": ts(r["timestamp"]), "prompt": text[:80].replace("\n", " "), "events": []}
        elif cur is not None:
            cur["events"].append(r)
    if cur and cur["events"]:
        yield cur


calls_out, turns_out = [], []
for path in [p for a in sys.argv[1:-1] for p in glob.glob(a)]:
    sid = Path(path).stem[:8]
    for ti, t in enumerate(turns(path), 1):
        if "interrupted" in t["prompt"].lower():
            continue
        req, last_event, calls = {}, t["start"], []
        stamps = {t["start"]}
        end = t["start"]
        for r in t["events"]:
            when = ts(r["timestamp"])
            stamps.add(when)
            end = max(end, when)
            content = r["message"].get("content")
            if not isinstance(content, list):
                continue
            for x in content:
                if r["type"] == "assistant" and x.get("type") == "tool_use":
                    req[x["id"]] = (x["name"], when, when - last_event)
                elif r["type"] == "user" and x.get("type") == "tool_result" and x.get("tool_use_id") in req:
                    name, s, think = req.pop(x["tool_use_id"])
                    calls.append({"session": sid, "task": ti, "tool": name, "tool_s": round(when - s, 3),
                                  "think_s_before": round(max(0.0, think), 3), "start": s, "end": when})
                    last_event = when
        if len(stamps) < 3 or not calls:  # no tools, or timestamps collapsed (written in one batch)
            continue
        wall = end - t["start"]
        busy = union([(c["start"], c["end"]) for c in calls])
        calls_out += calls
        turns_out.append({"session": sid, "task": ti, "prompt": t["prompt"], "wall_s": round(wall, 1),
                          "tool_wait_s": round(busy, 1), "tool_wait_share": round(busy / wall, 3) if wall else 0,
                          "tool_calls": len(calls),
                          "median_think_s": round(statistics.median(c["think_s_before"] for c in calls), 2)})

out = Path(sys.argv[-1])
out.mkdir(parents=True, exist_ok=True)
for name, data in (("session_tool_calls.csv", calls_out), ("session_tasks.csv", turns_out)):
    with open(out / name, "w", newline="") as fh:
        w = csv.DictWriter(fh, fieldnames=list(data[0]))
        w.writeheader()
        w.writerows(data)

wall = sum(t["wall_s"] for t in turns_out)
busy = sum(t["tool_wait_s"] for t in turns_out)
print(f"tasks: {len(turns_out)}  tool calls: {len(calls_out)}")
print(f"tool wait share of total time: {busy / wall:.0%}  ({busy:.0f}s of {wall:.0f}s)")
print(f"median think time before a call: {statistics.median(c['think_s_before'] for c in calls_out):.2f}s")
by = {}
for c in calls_out:
    by.setdefault(c["tool"], []).append(c["tool_s"])
for k, v in sorted(by.items(), key=lambda kv: -sum(kv[1])):
    print(f"  {k:28s} calls={len(v):3d} total={sum(v):6.1f}s median={statistics.median(v):.2f}s")
for t in turns_out:
    print(t)
