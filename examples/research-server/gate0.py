#!/usr/bin/env python3
"""Gate 0 numbers from the research server's rank log.

Usage:
    python3 -I gate0.py ranks.jsonl [shadow.jsonl]

ranks.jsonl  comes from `research-server -rank-log ranks.jsonl`. It holds
             result positions and timings only, never queries or ids.
shadow.jsonl is optional: a Fetchahead ledger from
             `fetchahead proxy --mode shadow --ledger shadow.jsonl`.

Gate 0 asks whether search-then-fetch agents are predictable enough to be
Fetchahead's first use case. Python standard library only.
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


def main():
    if len(sys.argv) not in (2, 3):
        sys.exit(__doc__)
    events = load(sys.argv[1])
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

    top3 = share(sum(1 for e in tracked if 1 <= e["rank"] <= 3), len(tracked))
    per_search = share(len(fetches), len(searches))
    fetch_ms = median([e["backend_ms"] for e in fetches])
    think_ms = median(first_after_search)

    print(f"searches {len(searches)}, fetches {len(fetches)} ({len(tracked)} in a known conversation)")
    print("rank of each fetch in the latest search:")
    for k in range(1, 11):
        n = sum(1 for e in tracked if e["rank"] == k)
        if n:
            print(f"  {k:2d}: {n:5d}  {share(n, len(tracked)):6.1%}")
    n0 = sum(1 for e in tracked if e["rank"] == 0)
    seen = sum(1 for e in tracked if e["rank"] == 0 and e.get("seen_before"))
    print(f"  not in latest search: {n0} ({seen} returned by an earlier search)")
    print()
    print("Gate 0")
    print(f"  fetches in the top 3 of the latest search  {top3:6.1%}   need 60%+       {verdict(top3 >= 0.60)}")
    print(f"  fetches per search                         {per_search:6.2f}   need 2+         {verdict(per_search >= 2)}")
    print(f"  median fetch time                          {fetch_ms:6.0f} ms need 300 ms+   {verdict(fetch_ms >= 300)}")
    print(f"  median time from search answer to fetch    {think_ms:6.0f} ms need >= fetch {verdict(think_ms >= fetch_ms)}")
    print("  net upstream calls: measure in accelerate mode with the holdout (v0.2)")

    if len(sys.argv) == 3:
        calls = [e for e in load(sys.argv[2]) if e.get("event") == "call" and e.get("tool") == "fetch"]
        hits = sum(1 for e in calls if e.get("outcome") == "shadow_hit")
        print()
        print(f"Fetchahead v0.1 in shadow mode predicted {hits} of {len(calls)} fetches ({share(hits, len(calls)):.1%})")
        print("  (v0.1 makes at most 2 guesses per step above a 0.3 probability, so this is a lower bound)")


if __name__ == "__main__":
    main()
