# Benchmark

Fetchahead is measured on public data, with no model, no API key and no customer system, so anyone can check the numbers.

> **Read with care.** The replays below assume the model thinks 1.5 s before each call. Recorded step times in public τ²-bench runs of four 2025 models are 2 to 6 s, which leaves tools a smaller share of total time: with those timings, total agent time fell 2.4–5.3% in retail and 2.1–6.6% in telecom for tools taking 1 to 4 seconds. Results from real agents will replace these replays.

## Method

1. **Data.** The public [tau-bench](https://github.com/sierra-research/tau-bench) historical trajectories: real runs of GPT-4o and Claude 3.5 Sonnet agents serving simulated customers in a retail and an airline domain, with every tool call and its recorded answer.
2. **Split.** Tasks are split 70/30 (the split in `research/tau_split.json`, the same as the research study). The predictor learns from the 70% of tasks; only the other 30% is measured, so no measured conversation was seen in training.
3. **Mock server.** An MCP server returns the recorded answer for each exact call. It keeps state per conversation: every call to a write tool starts a new "epoch", and a read returns what the recording says for that epoch. A stale answer (fetched before a write) therefore shows up as a wrong answer.
4. **Replay agent.** For each conversation it waits a "think" time, makes the recorded call, checks the answer against the recording, and moves on. User turns add time that is not counted as agent time.
5. **Two passes.** The same conversations are replayed directly against the mock server and then through Fetchahead (accelerate mode, all read-only tau-bench tools approved, default settings). Latencies are drawn from the recording's identity, so both passes see the same server.

Assumptions, stated plainly because they drive the results:

- Tool latency: log-normal, median 500 ms (also 1 s and 2 s below), spread sigma 0.5.
- Model think time before each tool call: log-normal, median 1.5 s, sigma 0.5.
- Default policy: threshold 0.3, budget 0.2 net extra calls per real call, at most 2 early calls per step, 30 s time limit.

Real agents differ. That is why `fetchahead analyze` and Shadow mode exist: they measure your own latencies and your own predictability.

## Results

All runs replay every test conversation once directly and once through Fetchahead, in real time (`--scale 1`), on 25–26 November 2026.

| Scenario | Tool calls answered early | Waiting for tools | Total agent time | Median conversation | Extra server calls | Wrong answers |
| --- | --- | --- | --- | --- | --- | --- |
| Retail, defaults (tools 500 ms) | 17.5% | **−16.9%** | −4.2% | −2.5% | +5.2% | 0 |
| Retail, tools 1 s | 17.3% | −15.4% | −6.1% | −8.1% | +5.2% | 0 |
| Retail, tools 2 s | 17.3% | −12.3% | −7.0% | −6.4% | +5.1% | 0 |
| Retail, threshold 0.2, budget 0.6 | 28.5% | **−27.8%** | −6.9% | −5.4% | +18.4% | 0 |
| Airline, defaults | 3.6% | −3.8% | −1.0% | 0.0% | +3.1% | 0 |

Retail: 419 test conversations, 2,969 tool calls, predictor trained on 960 earlier conversations. Airline: 173 conversations, 1,208 calls, trained on 420. Across the five runs Fetchahead answered 13,084 replayed calls with no wrong answer.

What the numbers say:

- **Tool waits shrink by 12–28% on retail**, the domain whose calls chain IDs from one lookup to the next (find user, then their order, then the product). Total agent time falls 4–7% because, under these assumptions, the model's own thinking is most of the time.
- **Slower tools save more time in total** but a smaller share of the wait: with 2 s tools the early call is often still running when the agent asks, and the agent waits for the remainder.
- **The threshold is a dial.** At 0.2 Fetchahead answers 28.5% of calls early and cuts tool waits by 28%, for 18% more server calls. The default 0.3 keeps extra calls near 5%.
- **Airline calls are hard to predict exactly** (the next call often depends on what the customer says), so Fetchahead does little there, and costs little. `fetchahead analyze` shows this before anyone deploys.
- **Back-to-back calls are what count.** tau-bench agents talk to a simulated user between many calls, and only calls with no user turn in between can be started early. Agents that chain more lookups per turn have more to hide; `fetchahead analyze` measures this for a given agent.

Raw results for each run are in [results/](results/).

## Prediction accuracy

`fetchahead bench predict` evaluates the predictor offline on the same split. It reproduces the research study (`research/tau_scored.py`) exactly; CI checks this on every change.

| Domain | Exact next call, 1 guess | 3 guesses | Tool name only | Calibration error |
| --- | --- | --- | --- | --- |
| Retail | 37.4% | 66.8% | 80.1% | 0.048 |
| Airline | 17.3% | 37.4% | 75.0% | 0.043 |

Back-to-back calls only (no user turn in between), which are the calls that can be started early.

| Retail, threshold | Ready early | Precision | Early calls per step | Wasted per step |
| --- | --- | --- | --- | --- |
| 0.1 | 61.9% | 31% | 1.99 | 1.37 |
| 0.2 | 47.3% | 47% | 1.02 | 0.54 |
| 0.3 (default) | 30.6% | 73% | 0.42 | 0.11 |
| 0.5 | 13.8% | 83% | 0.17 | 0.03 |

## Overhead

On a 2-core cloud machine, a tool call through the proxy took about 0.6 ms longer than a direct call on the same machine (`go test -run '^$' -bench Overhead ./internal/proxy`). Learning and early calls happen after the answer has gone back to the agent.

## Correctness checks

- Zero wrong answers in every run above.
- Unit tests cover each safety rule: exact match, other callers, write barrier, time limits, errors never served, budget, back-off, fail-open, off switch, verification.
- `interop/interop.mjs` runs the official MCP TypeScript SDK client and server through the proxy (stateful sessions, SSE responses) and checks answers, early serving and the write barrier.

## Reproduce

```bash
make tau-bench
go build -o fetchahead ./cmd/fetchahead
./fetchahead bench predict --data data/tau-bench/historical_trajectories
./fetchahead bench replay --data data/tau-bench/historical_trajectories --scale 1 --concurrency 200
./fetchahead bench replay --data data/tau-bench/historical_trajectories --scale 1 --concurrency 200 --tool-latency 1s
./fetchahead bench replay --data data/tau-bench/historical_trajectories --scale 1 --concurrency 200 --domain airline
```

Each replay takes about 10 minutes at `--scale 1`. `--scale 0.1` runs ten times faster but inflates the proxy's fixed overhead tenfold in the reported real-time figures, so publish numbers from `--scale 1`.
