"""Research re-test (not product code): a scored next-call predictor on public tau-bench runs.

Questions it answers:
  1. Exact-match accuracy (tool + every argument) with 1 and 3 guesses, vs tool-name-only accuracy.
  2. Calibration: when the predictor says "70% likely", is it right ~70% of the time?
  3. Decision rule: launch a guess only if its probability clears a bar -> coverage vs wasted calls.
  4. Learning curve: how many past tasks does a new customer need before guesses are useful?
  5. Robustness: train on one model's agent runs, test on another model's.

Algorithm (all plain counting, learned per customer):
  - Next tool: interpolated back-off over the last two tools -> last tool -> start.
  - Argument provenance: for each (tool, argument), which field of an earlier result or argument the
    value usually comes from (field paths with list indexes and ID-like keys wildcarded), how often that
    field turns out right when available (Beta(1,1)-smoothed), and which list position is usually chosen.
  - Score of a guess = P(tool) x product over arguments of P(value). Guesses are ranked by score.
"""

import itertools
import json
import random
import re
import statistics
import sys
from collections import Counter, defaultdict
from pathlib import Path

DATA = Path(sys.argv[1])
READ_ONLY = {
    "retail": {"find_user_id_by_email", "find_user_id_by_name_zip", "get_user_details", "get_order_details",
               "get_product_details", "list_all_product_types", "calculate"},
    "airline": {"get_user_details", "get_reservation_details", "search_direct_flight", "search_onestop_flight",
                "list_all_airports", "calculate"},
}
SKIP = {"think"}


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
    path = re.sub(r"\[\d+\]", "[*]", path)
    return ".".join("*" if sum(ch.isdigit() for ch in seg) >= 4 else seg for seg in path.split("."))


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
                    c = {"tool": f["name"], "args": args, "result": {}, "b2b": bool(calls) and not user_since_last}
                    calls.append(c)
                    pending[tc["id"]] = c
                user_since_last = False
            elif m["role"] == "tool" and m.get("tool_call_id") in pending:
                pending.pop(m["tool_call_id"])["result"] = parse_result(m["content"])
        yield {"domain": domain, "model": model, "task": r["task_id"], "calls": calls}


def latest_sources(prev):
    """source pattern -> values (in order, deduplicated) from the most recent call of each tool."""
    out = {}
    seen_tools = set()
    for p in reversed(prev):
        if p["tool"] in seen_tools:
            continue
        seen_tools.add(p["tool"])
        for kind, obj in (("res", p["result"]), ("arg", p["args"])):
            for path, v in flatten(obj):
                if isinstance(v, (dict, list)):
                    continue
                key = (kind, p["tool"], pattern(path))
                vals = out.setdefault(key, [])
                if v not in vals:
                    vals.append(v)
    return out


class Scored:
    def __init__(self):
        self.t2 = defaultdict(Counter)
        self.t1 = defaultdict(Counter)
        self.keysets = defaultdict(Counter)
        self.hit = defaultdict(Counter)      # (tool,arg) -> source -> value found there
        self.avail = defaultdict(Counter)    # (tool,arg) -> source -> source was available
        self.pos = defaultdict(Counter)      # (tool,arg,source) -> index of the chosen value
        self.const = defaultdict(Counter)    # (tool,arg) -> value counts

    def observe_run(self, calls):
        prev = []
        for c in calls:
            l1 = prev[-1]["tool"] if prev else "<S>"
            l2 = (prev[-2]["tool"] if len(prev) > 1 else "<S>") + ">" + l1
            self.t1[l1][c["tool"]] += 1
            self.t2[l2][c["tool"]] += 1
            self.keysets[c["tool"]][tuple(sorted(c["args"]))] += 1
            srcs = latest_sources(prev)
            for a, v in c["args"].items():
                if isinstance(v, (dict, list)):
                    continue
                k = (c["tool"], a)
                self.const[k][json.dumps(v)] += 1
                for s, vals in srcs.items():
                    self.avail[k][s] += 1
                    if v in vals:
                        self.hit[k][s] += 1
                        self.pos[(c["tool"], a, s)][vals.index(v)] += 1
            prev.append(c)

    def next_tools(self, prev, any_tool=False, domain=None):
        l1 = prev[-1]["tool"] if prev else "<S>"
        l2 = (prev[-2]["tool"] if len(prev) > 1 else "<S>") + ">" + l1
        c1, c2 = self.t1[l1], self.t2[l2]
        n1, n2 = sum(c1.values()), sum(c2.values())
        lam = n2 / (n2 + 5) if n2 else 0.0
        tools = set(c1) | set(c2)
        dist = {}
        for t in tools:
            p1 = c1[t] / n1 if n1 else 0.0
            p2 = c2[t] / n2 if n2 else 0.0
            dist[t] = lam * p2 + (1 - lam) * p1
        if not any_tool:
            dist = {t: p for t, p in dist.items() if t in READ_ONLY[domain]}
        return sorted(dist.items(), key=lambda kv: -kv[1])

    def arg_values(self, tool, a, srcs):
        """Candidate values for one argument with probabilities."""
        k = (tool, a)
        cands = {}
        # data-flow sources
        ranked = []
        for s, n in self.avail[k].items():
            if s in srcs and self.hit[k][s]:
                prec = (self.hit[k][s] + 1) / (n + 2)
                ranked.append((prec, s))
        ranked.sort(reverse=True)
        for prec, s in ranked[:2]:
            vals = srcs[s]
            pc = self.pos[(tool, a, s)]
            tot = sum(pc.values())
            for j, v in enumerate(vals[:5]):
                pj = (pc[j] + 1) / (tot + len(vals[:5]))
                p = prec * pj
                key = json.dumps(v)
                if p > cands.get(key, (0, None))[0]:
                    cands[key] = (p, v)
        # constants that recur
        cc = self.const[k]
        tot = sum(cc.values())
        for vj, n in cc.most_common(2):
            if n >= 3:
                p = n / tot
                if p > cands.get(vj, (0, None))[0]:
                    cands[vj] = (p, json.loads(vj))
        return sorted(cands.values(), key=lambda x: -x[0])[:5]

    def guesses(self, prev, domain, k=3, top_tools=3):
        srcs = latest_sources(prev)
        out = []
        for t, pt in self.next_tools(prev, domain=domain)[:top_tools]:
            if not self.keysets[t]:
                continue
            keys = self.keysets[t].most_common(1)[0][0]
            per = []
            ok = True
            for a in keys:
                vals = self.arg_values(t, a, srcs)
                if not vals:
                    ok = False
                    break
                per.append([(a, p, v) for p, v in vals])
            if not ok:
                continue
            for combo in itertools.islice(itertools.product(*per), 10):
                p = pt
                args = {}
                for a, pv, v in combo:
                    p *= pv
                    args[a] = v
                out.append((p, t, args))
        out.sort(key=lambda x: -x[0])
        return out[:k]


def same(t, args, c):
    return t == c["tool"] and json.dumps(args, sort_keys=True) == json.dumps(c["args"], sort_keys=True)


def split(runs, seed=0, frac=0.7):
    tasks = sorted({r["task"] for r in runs})
    random.Random(seed).shuffle(tasks)
    cut = int(len(tasks) * frac)
    return set(tasks[:cut]), set(tasks[cut:])


def evaluate(model, test_runs, domain, k=3):
    rows = []
    for r in test_runs:
        prev = []
        for c in r["calls"]:
            if prev:
                gs = model.guesses(prev, domain, k=k)
                names = model.next_tools(prev, any_tool=True, domain=domain)
                rows.append({
                    "b2b": c["b2b"], "ro": c["tool"] in READ_ONLY[domain],
                    "guesses": [(p, same(t, a, c)) for p, t, a in gs],
                    "name_top1": bool(names) and names[0][0] == c["tool"],
                })
            prev.append(c)
    return rows


def summarize(rows, label):
    b2b = [r for r in rows if r["b2b"]]
    out = {"label": label}
    for name, sel in (("all", rows), ("b2b", b2b)):
        n = len(sel)
        out[f"{name}_n"] = n
        out[f"{name}_hit1"] = round(sum(1 for r in sel if r["guesses"][:1] and r["guesses"][0][1]) / n, 3)
        out[f"{name}_hit3"] = round(sum(1 for r in sel if any(h for _, h in r["guesses"][:3])) / n, 3)
        out[f"{name}_name1"] = round(sum(r["name_top1"] for r in sel) / n, 3)
    return out


def calibration(rows):
    bins = defaultdict(lambda: [0, 0])
    for r in rows:
        for p, h in r["guesses"]:
            b = min(int(p * 10), 9)
            bins[b][0] += 1
            bins[b][1] += h
    table, ece, n_all = [], 0.0, sum(v[0] for v in bins.values())
    for b in range(10):
        n, h = bins[b]
        if n:
            ps = [p for r in rows for p, _ in r["guesses"] if min(int(p * 10), 9) == b]
            mean_p = statistics.mean(ps)
            table.append((f"{b/10:.1f}-{(b+1)/10:.1f}", n, round(mean_p, 3), round(h / n, 3)))
            ece += n / n_all * abs(mean_p - h / n)
    return table, round(ece, 3)


def thresholds(rows, taus=(0.0, 0.05, 0.1, 0.2, 0.3, 0.5, 0.7)):
    out = []
    sel = [r for r in rows if r["b2b"]]
    n = len(sel)
    for tau in taus:
        launched = hits = covered = 0
        for r in sel:
            g = [(p, h) for p, h in r["guesses"] if p >= tau]
            launched += len(g)
            hh = sum(h for _, h in g)
            hits += hh
            covered += 1 if hh else 0
        out.append({"tau": tau, "coverage_b2b": round(covered / n, 3),
                    "precision": round(hits / launched, 3) if launched else None,
                    "launched_per_step": round(launched / n, 2),
                    "wasted_per_step": round((launched - hits) / n, 2)})
    return out


if __name__ == "__main__":
    runs = [x for p in sorted(DATA.glob("*.json")) for x in runs_from(p)]
    report = {"headline": [], "calibration": {}, "thresholds": {}, "learning_curve": {}, "transfer": []}
    for domain in ("retail", "airline"):
        dr = [r for r in runs if r["domain"] == domain]
        train_t, test_t = split(dr)
        train = [r for r in dr if r["task"] in train_t]
        test = [r for r in dr if r["task"] in test_t]
        m = Scored()
        for r in train:
            m.observe_run(r["calls"])
        rows = evaluate(m, test, domain)
        report["headline"].append(summarize(rows, domain))
        report["calibration"][domain] = calibration(rows)
        report["thresholds"][domain] = thresholds(rows)
        # learning curve: number of training tasks (each task has several runs)
        curve = []
        tasks = sorted(train_t)
        for n_tasks in (2, 5, 10, 20, 40, len(tasks)):
            vals = []
            for seed in range(3):
                pick = set(random.Random(seed).sample(tasks, min(n_tasks, len(tasks))))
                mm = Scored()
                n_runs = 0
                for r in train:
                    if r["task"] in pick:
                        mm.observe_run(r["calls"])
                        n_runs += 1
                s = summarize(evaluate(mm, test, domain), "")
                vals.append((s["b2b_hit3"], s["b2b_hit1"], n_runs))
            curve.append({"train_tasks": n_tasks, "train_runs_avg": round(statistics.mean(v[2] for v in vals)),
                          "b2b_hit1": round(statistics.mean(v[1] for v in vals), 3),
                          "b2b_hit3": round(statistics.mean(v[0] for v in vals), 3)})
        report["learning_curve"][domain] = curve
        # cross-model transfer
        models = sorted({r["model"] for r in dr})
        for a_m in models:
            for b_m in models:
                mm = Scored()
                for r in train:
                    if r["model"] == a_m:
                        mm.observe_run(r["calls"])
                s = summarize(evaluate(mm, [r for r in test if r["model"] == b_m], domain), "")
                report["transfer"].append({"domain": domain, "train": a_m, "test": b_m,
                                           "b2b_hit1": s["b2b_hit1"], "b2b_hit3": s["b2b_hit3"]})
    print(json.dumps(report, indent=1))
