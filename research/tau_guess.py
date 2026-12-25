"""Crude test: is an agent's next tool call guessable (exactly) and safe to run early?

Data: τ-bench historical trajectories (Sierra, MIT licence): support agents (GPT-4o and
Claude 3.5 Sonnet) helping simulated customers of a retail shop and an airline.

Method (deliberately simple):
  1. Split by task (the same customer never appears in both halves). Learn from 70% of
     tasks, test on the other 30%.
  2. Learn two things from the training half:
       - which tool usually follows which (e.g. get_user_details -> get_order_details)
       - where each argument's value usually comes from, as a field pattern in an
         earlier result (e.g. get_order_details.order_id <- get_user_details.orders[*])
  3. At each tool call in the test half, before the agent makes it, guess the call:
     take the 2 likeliest read-only next tools, fill arguments from the most recent
     matching result, and if a field is a list (e.g. the customer's 4 orders) try each
     entry. Keep the top K guesses (K = 1 and K = 3).
  4. A hit is an exact match of tool name and every argument value.

Slices:
  back_to_back = the call came straight after a tool result with no customer message in
                 between: the agent is waiting inside its own loop, where speculation helps.
  ceiling      = every argument value already appeared in an earlier tool result or
                 argument, i.e. the information existed before the model decided.
"""

import csv
import itertools
import json
import random
import re
import sys
from collections import Counter, defaultdict
from pathlib import Path

DATA, OUT = Path(sys.argv[1]), Path(sys.argv[2])
READ_ONLY = {
    "retail": {"find_user_id_by_email", "find_user_id_by_name_zip", "get_user_details", "get_order_details",
               "get_product_details", "list_all_product_types", "calculate"},
    "airline": {"get_user_details", "get_reservation_details", "search_direct_flight", "search_onestop_flight",
                "list_all_airports", "calculate"},
}
SKIP = {"think"}  # no-op scratchpad tool


def parse_result(text):
    try:
        v = json.loads(text)
    except (ValueError, TypeError):
        v = text
    return v if isinstance(v, (dict, list)) else {"value": v}


def flatten(obj, prefix="", out=None, depth=0):
    out = [] if out is None else out
    if depth > 6:
        return out
    if isinstance(obj, dict):
        for k, v in obj.items():
            flatten(v, f"{prefix}.{k}" if prefix else str(k), out, depth + 1)
    elif isinstance(obj, list):
        for i, v in enumerate(obj):
            flatten(v, f"{prefix}[{i}]", out, depth + 1)
    elif prefix:
        out.append((prefix, obj))
    return out


def pattern(path):
    """orders[2] -> orders[*];  payment_methods.credit_card_123.id -> payment_methods.*.id"""
    path = re.sub(r"\[\d+\]", "[*]", path)
    return ".".join("*" if sum(ch.isdigit() for ch in seg) >= 4 else seg for seg in path.split("."))


def sources(prev):
    """All (source_pattern, value) pairs visible from earlier calls, most recent call last."""
    seen = {}
    for p in prev:
        for path, v in flatten(p["result"]):
            seen.setdefault(("res", p["tool"], pattern(path)), []).append(v)
        for path, v in flatten(p["args"]):
            seen.setdefault(("arg", p["tool"], pattern(path)), []).append(v)
    return seen


def latest_values(prev, src):
    """Values at a source pattern, taken from the most recent call of that source tool."""
    kind, tool, pat = src
    for p in reversed(prev):
        if p["tool"] == tool:
            obj = p["result"] if kind == "res" else p["args"]
            return [v for path, v in flatten(obj) if pattern(path) == pat]
    return []


def runs_from(path):
    domain = "retail" if "retail" in path.name else "airline"
    model = path.name.split("-" + domain)[0]
    for r in json.load(open(path)):
        calls, user_since_last, pending = [], False, {}
        for m in r["traj"]:
            if m["role"] == "user":
                user_since_last = True
            elif m["role"] == "assistant" and m.get("tool_calls"):
                for tc in m["tool_calls"]:
                    f = tc["function"]
                    if f["name"] in SKIP:
                        continue
                    args = f["arguments"] if isinstance(f["arguments"], dict) else json.loads(f["arguments"] or "{}")
                    c = {"tool": f["name"], "args": args, "result": {},
                         "back_to_back": bool(calls) and not user_since_last}
                    calls.append(c)
                    pending[tc["id"]] = c
                user_since_last = False
            elif m["role"] == "tool" and m.get("tool_call_id") in pending:
                pending.pop(m["tool_call_id"])["result"] = parse_result(m["content"])
        yield {"domain": domain, "model": model, "task_id": r["task_id"], "trial": r.get("trial", 0), "calls": calls}


def learn(train_runs):
    trans = defaultdict(Counter)
    keysets = defaultdict(Counter)
    src_count = defaultdict(Counter)  # (tool, arg) -> Counter(source)
    for r in train_runs:
        last = "<START>"
        for i, c in enumerate(r["calls"]):
            trans[last][c["tool"]] += 1
            last = c["tool"]
            keysets[c["tool"]][tuple(sorted(c["args"]))] += 1
            vis = sources(r["calls"][:i])
            for a, v in c["args"].items():
                if isinstance(v, (dict, list)):
                    continue
                for src, vals in vis.items():
                    if v in vals:
                        src_count[(c["tool"], a)][src] += 1
    return trans, keysets, src_count


def guesses(model, domain, prev, k):
    trans, keysets, src_count = model
    last = prev[-1]["tool"] if prev else "<START>"
    nxt = [t for t, _ in trans[last].most_common() if t in READ_ONLY[domain]][:2]
    out = []
    for t in nxt:
        if not keysets[t]:
            continue
        keys = keysets[t].most_common(1)[0][0]
        per_arg = []
        for a in keys:
            vals = []
            for src, _ in src_count[(t, a)].most_common(3):
                vals = latest_values(prev, src)
                if vals:
                    break
            if not vals:
                per_arg = None
                break
            per_arg.append([(a, v) for v in dict.fromkeys(vals)])  # dedupe, keep order
        if per_arg is None:
            continue
        for combo in itertools.islice(itertools.product(*per_arg), k):
            out.append((t, dict(combo)))
    return out[:k]


def same(g, c):
    return g[0] == c["tool"] and json.dumps(g[1], sort_keys=True) == json.dumps(c["args"], sort_keys=True)


runs = [run for p in sorted(DATA.glob("*.json")) for run in runs_from(p)]
rows, S = [], defaultdict(Counter)
for domain in ("retail", "airline"):
    dr = [r for r in runs if r["domain"] == domain]
    tasks = sorted({r["task_id"] for r in dr})
    random.Random(0).shuffle(tasks)
    test_tasks = set(tasks[int(len(tasks) * 0.7):])
    model = learn([r for r in dr if r["task_id"] not in test_tasks])
    for r in dr:
        if r["task_id"] not in test_tasks:
            continue
        for i, c in enumerate(r["calls"]):
            prev = r["calls"][:i]
            ro = c["tool"] in READ_ONLY[domain]
            g3 = guesses(model, domain, prev, 3) if prev else []
            hit1 = bool(g3) and same(g3[0], c)
            hit3 = any(same(g, c) for g in g3)
            vis = {v for vals in sources(prev).values() for v in vals if not isinstance(v, (dict, list))}
            scalar_args = [v for v in c["args"].values() if not isinstance(v, (dict, list))]
            ceiling = ro and bool(prev) and all(v in vis for v in scalar_args) and len(scalar_args) == len(c["args"])
            rows.append({"domain": domain, "model": r["model"], "task_id": r["task_id"], "trial": r["trial"],
                         "step": i + 1, "tool": c["tool"], "args": json.dumps(c["args"], sort_keys=True),
                         "read_only": ro, "back_to_back": c["back_to_back"], "info_already_seen": ceiling,
                         "guess_1": f"{g3[0][0]} {json.dumps(g3[0][1])}" if g3 else "",
                         "guess_2": f"{g3[1][0]} {json.dumps(g3[1][1])}" if len(g3) > 1 else "",
                         "guess_3": f"{g3[2][0]} {json.dumps(g3[2][1])}" if len(g3) > 2 else "",
                         "hit_top1": hit1, "hit_top3": hit3})
            for key in (f"{domain} | {r['model']}", f"{domain} | both models", "ALL"):
                for sl, cond in (("all calls", True), ("back-to-back", c["back_to_back"])):
                    if not cond:
                        continue
                    s = S[(key, sl)]
                    s["calls"] += 1
                    s["read_only"] += ro
                    s["ceiling"] += ceiling
                    s["hit1"] += hit1
                    s["hit3"] += hit3
                    s["guesses"] += len(g3)

OUT.mkdir(parents=True, exist_ok=True)
with open(OUT / "tau_bench_steps.csv", "w", newline="") as fh:
    w = csv.DictWriter(fh, fieldnames=list(rows[0]))
    w.writeheader()
    w.writerows(rows)

summ = []
for (key, sl) in sorted(S, key=lambda x: (x[0] == "ALL", x[0], x[1])):
    s = S[(key, sl)]
    n = s["calls"]
    summ.append({"slice": key, "calls": sl, "n": n,
                 "read_only_share": round(s["read_only"] / n, 3),
                 "ceiling_info_already_seen": round(s["ceiling"] / n, 3),
                 "hit_rate_1_guess": round(s["hit1"] / n, 3),
                 "hit_rate_3_guesses": round(s["hit3"] / n, 3),
                 "wasted_calls_per_step_at_3": round((s["guesses"] - s["hit3"]) / n, 2)})
with open(OUT / "tau_bench_summary.csv", "w", newline="") as fh:
    w = csv.DictWriter(fh, fieldnames=list(summ[0]))
    w.writeheader()
    w.writerows(summ)
for x in summ:
    print(x)
print("runs:", len(runs), "test steps:", len(rows))
