# Research

The Python studies Fetchahead's predictor came from. They are not part of the product.

| File | What it does |
| --- | --- |
| `tau_scored.py` | The scored next-call predictor on public tau-bench runs: accuracy, calibration, thresholds, learning curve and cross-model transfer. `internal/predict` is its Go port and must reproduce its numbers. |
| `tau_guess.py` | The first, simpler guesser (fan-out by path patterns). |
| `session_timing.py` | Measures tool wait and model "think" time in Claude Code session logs. |
| `tau_split.json` | The train/test task split used by the study, the Go golden test and the benchmark. |

Run the main study with:

```bash
python3 research/tau_scored.py data/tau-bench/historical_trajectories
```
