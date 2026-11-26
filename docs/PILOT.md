# From a free benchmark to a paid pilot

Each step costs little or nothing and proves one more thing. Do them in order; stop and rethink if a step disappoints.

| Step | Cost | Proves | How |
| --- | --- | --- | --- |
| 1. Predictor check | Free, seconds | The next call, arguments included, is predictable on real agent runs | `fetchahead bench predict --data DIR` |
| 2. Replay benchmark | Free, about 10 minutes | End-to-end speed-up with zero wrong answers, on 2,969 recorded calls | `fetchahead bench replay --data DIR --scale 1` |
| 3. Analyze real traces | Free | Whether a given agent is tool-heavy and predictable | `fetchahead analyze` on Claude Code logs or a JSONL export |
| 4. Shadow on our own MCP server | Free | Real latencies, real traffic, no risk | `fetchahead proxy --mode shadow --ledger shadow.jsonl`, then `fetchahead report` |
| 5. Live agent loop | Model usage only | The saving with a real model choosing the calls | Run an agent on the tau-bench tools behind Fetchahead with a small model, or a local open model for free |
| 6. Design partner, Shadow | Free for them | The saving on their traffic, in their network | One week of Shadow, a weekly report |
| 7. Design partner, Accelerate | Free pilot, then paid | Faster agents in production with zero wrong answers | One tool, `--verify-rate 1` for the first week |

Steps 1 to 4 need no customer and no model spend. Step 5 is the honest test before asking anyone for their traffic: a real model, the real tau-bench tools, timed end to end.

## Running a design-partner pilot

1. **Qualify with Analyze.** Ask for a sample of traces (or the JSONL export). Go ahead if tools take at least 30% of agent time and the report projects at least a 5% cut. Otherwise say so and stop.
2. **Agree the bar in writing.** For example: a 20% cut in time spent waiting for tools on one task type, with zero wrong answers, over one week.
3. **Shadow for a week.** Deploy next to their agent with `--mode shadow --tools <their read-only tools> --ledger shadow.jsonl`. Send `fetchahead report` output weekly.
4. **Accelerate one tool.** Pick the tool with the most shadow hits. Use `--verify-rate 1` so every early answer is checked against a fresh call. Watch `/stats` for `verification_mismatch` (it must stay 0).
5. **Widen.** Add tools one at a time; lower `--verify-rate` once a tool has a clean week.
6. **Write it up.** Their numbers, with their permission, become the case study.

## What a security review will ask

| Question | Answer |
| --- | --- |
| Where does it run? | Inside their network, as one binary or container next to the agent. No hosted service. |
| What data leaves? | Nothing. No telemetry. The ledger stays on their disk and holds no argument values. |
| What can it call? | Only tools they list, with the agent's own credentials, only while the conversation is active. |
| Can it change data? | No. It only calls tools approved as read-only, and any other call clears what it had fetched. |
| How do we turn it off? | `POST /off` on the admin port, or remove it from the path: the agent talks to the server directly again. |
| How do we trust the binary? | Signed releases, build provenance and an SBOM; see SECURITY.md. No third-party Go dependencies. |
