#!/usr/bin/env python3
"""Gate 0 numbers from the research server's rank log.

Usage:
    python3 -I gate0.py ranks.jsonl [ledger.jsonl]

ranks.jsonl  comes from `research-server -rank-log ranks.jsonl`. It holds
             result positions and timings only, never queries or ids.
ledger.jsonl is optional: a Fetchahead ledger, from shadow or accelerate
             mode (`fetchahead proxy ... --ledger ledger.jsonl`).

Gate 0 asks whether search-then-fetch agents are predictable enough to be
Fetchahead's first use case. Read it from traffic where every read reaches
the server: shadow mode, or the group with Fetchahead off in an A/B run.
Python standard library only.
"""
import json
import statistics
import sys


def load(path):
    with open(path) as f:
        return [json.loads(line) for line in f if line.strip()]


def share(n, d):
    return n / d if d else float("nan")


def median(xs):
    return statistics.median(xs) if xs else float("nan")


def verdict(ok):
    return "PASS" if ok else "FAIL"


def numbers(events):
    """The Gate 0 measures for the agent's own calls (early calls left out)."""
    events = [e for e in events if not e.get("early")]
    searches = [e for e in events if e["event"] == "search"]
    fetches = [e for e in events if e["event"] == "fetch"]
    tracked = [e for e in fetches if "rank" in e]

    # The first fetch after each search shows the agent's thinking time:
    # later fetches after the same search also include the earlier fetches.
    last_event = {}
    first_after_search = []
    for e in events:
        conv = e.get("conv")
        if not conv:
            continue
        if e["event"] == "fetch" and last_event.get(conv) == "search" and "since_search_ms" in e:
            first_after_search.append(e["since_search_ms"])
        last_event[conv] = e["event"]

    ranks = {}
    for e in tracked:
        ranks[e["rank"]] = ranks.get(e["rank"], 0) + 1
    return {
        "searches": len(searches),
        "fetches": len(fetches),
        "tracked": len(tracked),
        "ranks": ranks,
        "seen_before": sum(1 for e in tracked if e["rank"] == 0 and e.get("seen_before")),
        "top3": share(sum(n for r, n in ranks.items() if 1 <= r <= 3), len(tracked)),
        "per_search": share(len(fetches), len(searches)),
        "fetch_ms": median([e["backend_ms"] for e in fetches]),
        "think_ms": median(first_after_search),
    }


def report(g):
    print(f"searches {g['searches']}, fetches {g['fetches']} ({g['tracked']} in a known conversation)")
    print("rank of each fetch in the latest search:")
    for k in range(1, 11):
        n = g["ranks"].get(k, 0)
        if n:
            print(f"  {k:2d}: {n:5d}  {share(n, g['tracked']):6.1%}")
    print(f"  not in latest search: {g['ranks'].get(0, 0)} ({g['seen_before']} returned by an earlier search)")
    print()
    print("Gate 0")
    print(f"  fetches in the top 3 of the latest search  {g['top3']:6.1%}   need 60%+       {verdict(g['top3'] >= 0.60)}")
    print(f"  fetches per search                         {g['per_search']:6.2f}   need 2+         {verdict(g['per_search'] >= 2)}")
    print(f"  median fetch time                          {g['fetch_ms']:6.0f} ms need 300 ms+   {verdict(g['fetch_ms'] >= 300)}")
    print(f"  median time from search answer to fetch    {g['think_ms']:6.0f} ms need >= fetch {verdict(g['think_ms'] >= g['fetch_ms'])}")


def main():
    if len(sys.argv) not in (2, 3):
        sys.exit(__doc__)
    report(numbers(load(sys.argv[1])))
    if len(sys.argv) == 3:
        calls = [e for e in load(sys.argv[2]) if e.get("event") == "call" and e.get("tool") == "fetch"]
        hits = sum(1 for e in calls if e.get("outcome") in ("shadow_hit", "served", "joined"))
        print()
        print(f"Fetchahead answered, or in shadow mode would have answered, {hits} of {len(calls)} fetches early "
              f"({share(hits, len(calls)):.1%})")


if __name__ == "__main__":
    main()
