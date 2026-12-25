#!/usr/bin/env python3
"""Compare the two groups of a live A/B run made by live-test.sh.

Usage:
    python3 -I ab.py RUN_DIR

RUN_DIR holds manifest.csv, answer-N.json (Claude Code's JSON output),
ledger-on.jsonl (Fetchahead on), ledger-off.jsonl (Fetchahead measuring
only) and ranks.jsonl (the research server's rank log). Ledgers and the rank
log hold timings and outcomes only, never queries, ids or results.
Python standard library only.
"""
import csv
import hashlib
import json
import os
import random
import statistics
import sys
from collections import defaultdict

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import gate0  # noqa: E402


def load_jsonl(path):
    if not os.path.exists(path):
        return []
    with open(path) as f:
        return [json.loads(line) for line in f if line.strip()]


def per_conversation(ledger):
    """Tool waiting (ms), calls and early answers per conversation."""
    convs = defaultdict(lambda: {"wait_ms": 0.0, "calls": 0, "early": 0, "fetches": 0, "fetch_early": 0})
    early_calls = 0
    for e in ledger:
        if e.get("event") == "early":
            early_calls += 1
            continue
        if e.get("event") != "call" or not e.get("conv"):
            continue
        c = convs[e["conv"]]
        c["calls"] += 1
        c["wait_ms"] += e.get("latency_ms", 0.0)
        answered = e.get("outcome") in ("served", "joined")
        c["early"] += answered
        if e.get("tool") == "fetch":
            c["fetches"] += 1
            c["fetch_early"] += answered
    return convs, early_calls


def bootstrap_diff(a, b, n=5000, seed=1):
    """95% interval for mean(a) - mean(b)."""
    if len(a) < 2 or len(b) < 2:
        return float("nan"), float("nan")
    rnd = random.Random(seed)
    diffs = sorted(
        statistics.fmean(rnd.choices(a, k=len(a))) - statistics.fmean(rnd.choices(b, k=len(b)))
        for _ in range(n)
    )
    return diffs[int(0.025 * n)], diffs[int(0.975 * n)]


def fmt_ms(x):
    return f"{x / 1000:.1f}s"


def main():
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    run = sys.argv[1]
    arms, arm_convs = defaultdict(list), defaultdict(set)
    with open(os.path.join(run, "manifest.csv")) as f:
        for row in csv.DictReader(f):
            arms[row["arm"]].append(int(row["question"]))
            # The research server logs sha256("h:" + header) cut to 12 characters.
            arm_convs[row["arm"]].add(hashlib.sha256(("h:" + row["conversation"]).encode()).hexdigest()[:12])

    walls, costs, failed = defaultdict(list), defaultdict(list), defaultdict(int)
    for arm, qs in arms.items():
        for q in qs:
            try:
                with open(os.path.join(run, f"answer-{q}.json")) as f:
                    a = json.load(f)
            except (OSError, ValueError):
                failed[arm] += 1
                continue
            if a.get("is_error"):
                failed[arm] += 1
                continue
            if "duration_ms" in a:
                walls[arm].append(a["duration_ms"])
            if "total_cost_usd" in a:
                costs[arm].append(a["total_cost_usd"])

    stats = {}
    for arm in ("on", "off"):
        convs, early_calls = per_conversation(load_jsonl(os.path.join(run, f"ledger-{arm}.jsonl")))
        waits = [c["wait_ms"] for c in convs.values()]
        calls = sum(c["calls"] for c in convs.values())
        stats[arm] = {
            "convs": len(convs),
            "waits": waits,
            "calls": calls,
            "early": sum(c["early"] for c in convs.values()),
            "fetches": sum(c["fetches"] for c in convs.values()),
            "fetch_early": sum(c["fetch_early"] for c in convs.values()),
            "upstream": calls - sum(c["early"] for c in convs.values()) + early_calls,
        }

    print("Live A/B: Fetchahead on (accelerate, list following) vs off")
    for arm in ("on", "off"):
        s = stats[arm]
        line = f"  {arm:3s}  questions {len(arms[arm]):3d}  failed {failed[arm]:2d}  conversations seen {s['convs']:3d}"
        if walls[arm]:
            line += f"  median answer time {fmt_ms(statistics.median(walls[arm]))}"
        if s["waits"]:
            line += f"  median tool waiting {fmt_ms(statistics.median(s['waits']))}"
        print(line)
    on, off = stats["on"], stats["off"]
    if on["waits"] and off["waits"]:
        m_on, m_off = statistics.fmean(on["waits"]), statistics.fmean(off["waits"])
        lo, hi = bootstrap_diff(on["waits"], off["waits"])
        print(f"  tool waiting per conversation: {fmt_ms(m_on)} on vs {fmt_ms(m_off)} off "
              f"({(m_on - m_off) / m_off:+.0%}; 95% interval {lo / 1000:+.1f}s to {hi / 1000:+.1f}s)")
    if walls["on"] and walls["off"]:
        w_on, w_off = statistics.fmean(walls["on"]), statistics.fmean(walls["off"])
        lo, hi = bootstrap_diff(walls["on"], walls["off"])
        print(f"  answer time: {fmt_ms(w_on)} on vs {fmt_ms(w_off)} off "
              f"({(w_on - w_off) / w_off:+.0%}; 95% interval {lo / 1000:+.1f}s to {hi / 1000:+.1f}s)")
    if on["fetches"]:
        print(f"  reads answered early: {on['fetch_early']} of {on['fetches']} ({on['fetch_early'] / on['fetches']:.0%})")
    if on["calls"] and off["calls"]:
        print(f"  upstream calls per tool call: {on['upstream'] / on['calls']:.2f} on vs {off['upstream'] / off['calls']:.2f} off")
    if costs["on"] and costs["off"]:
        print(f"  model cost per question: ${statistics.fmean(costs['on']):.4f} on vs ${statistics.fmean(costs['off']):.4f} off")
    print("  Groups are random halves of one question list; small runs give wide intervals.")

    # Gate 0 reads the agent's own behaviour, so it uses the group whose
    # reads all reached the server: Fetchahead off.
    ranks = os.path.join(run, "ranks.jsonl")
    if os.path.exists(ranks):
        events = [e for e in gate0.load(ranks) if e.get("conv") in arm_convs["off"]]
        print()
        print("Agent behaviour, from the group with Fetchahead off:")
        gate0.report(gate0.numbers(events))


if __name__ == "__main__":
    main()
