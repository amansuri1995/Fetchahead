#!/usr/bin/env bash
# Live test with a real agent: Claude Code answers research questions using
# the research server, through Fetchahead. Run it on a machine with internet
# access and Claude Code installed and signed in.
#
#   examples/research-server/live-test.sh ab      [questions] [model]
#   examples/research-server/live-test.sh shadow  [questions] [model]
#
# ab      each question goes at random to Fetchahead on (accelerate, with list
#         following) or off (measuring only); ab.py compares the two groups
#         and reads Gate 0 from the group with Fetchahead off.
# shadow  every question goes through Fetchahead in shadow mode, which makes no
#         extra calls and changes no answers; gate0.py reads the result.
#
# Environment: FOLLOW_LISTS (default 3), OUT_DIR (default runs/live-<time>-<mode>),
# RESEARCH_SERVER_FLAGS (extra research-server flags, such as -extra-latency 500ms).
set -euo pipefail

mode=${1:-ab}
root=$(cd "$(dirname "$0")/../.." && pwd)
questions=${2:-$root/examples/research-server/questions.txt}
model=${3:-}
follow=${FOLLOW_LISTS:-3}
out=${OUT_DIR:-$root/runs/live-$(date +%Y%m%d-%H%M%S)-$mode}

case "$mode" in ab | shadow) ;; *) echo "mode must be ab or shadow" >&2; exit 2 ;; esac
command -v claude >/dev/null || { echo "claude (Claude Code) is not on PATH" >&2; exit 1; }
command -v go >/dev/null || { echo "go is not on PATH" >&2; exit 1; }
[ -r "$questions" ] || { echo "cannot read $questions" >&2; exit 1; }

mkdir -p "$out"
(cd "$root" && go build -o "$out/fetchahead" ./cmd/fetchahead && go build -o "$out/research-server" ./examples/research-server)

pids=()
cleanup() { kill ${pids[@]+"${pids[@]}"} 2>/dev/null || true; }
trap cleanup EXIT

read -r -a rs_flags <<<"${RESEARCH_SERVER_FLAGS:-}"
"$out/research-server" -addr 127.0.0.1:8787 -rank-log "$out/ranks.jsonl" ${rs_flags[@]+"${rs_flags[@]}"} >"$out/research-server.log" 2>&1 &
pids+=($!)
if [ "$mode" = shadow ]; then
  "$out/fetchahead" proxy --upstream http://127.0.0.1:8787 --mode shadow --tools search,fetch \
    --follow-lists "$follow" --ledger "$out/ledger-on.jsonl" >"$out/fetchahead-on.log" 2>&1 &
  pids+=($!)
else
  "$out/fetchahead" proxy --upstream http://127.0.0.1:8787 --mode accelerate --tools search,fetch \
    --follow-lists "$follow" --ledger "$out/ledger-on.jsonl" >"$out/fetchahead-on.log" 2>&1 &
  pids+=($!)
  # The control group goes through a second proxy that approves no tools:
  # it predicts nothing and calls nothing early, and its ledger measures the
  # same way as the first, over the same network path.
  "$out/fetchahead" proxy --upstream http://127.0.0.1:8787 --mode shadow --listen 127.0.0.1:7072 \
    --admin 127.0.0.1:7073 --ledger "$out/ledger-off.jsonl" >"$out/fetchahead-off.log" 2>&1 &
  pids+=($!)
fi

for _ in $(seq 1 100); do
  if curl -sf http://127.0.0.1:8787/healthz >/dev/null && curl -sf http://127.0.0.1:7071/healthz >/dev/null; then
    break
  fi
  sleep 0.2
done

echo "question,arm,conversation" >"$out/manifest.csv"
n=0
while IFS= read -r q || [ -n "$q" ]; do
  case "$q" in '' | '#'*) continue ;; esac
  n=$((n + 1))
  arm=on
  port=7070
  if [ "$mode" = ab ] && [ $((RANDOM % 2)) -eq 1 ]; then
    arm=off
    port=7072
  fi
  conv="live-$(date +%s)-$n"
  cfg="$out/mcp-$n.json"
  printf '{"mcpServers":{"wiki":{"type":"http","url":"http://127.0.0.1:%s/mcp","headers":{"Fetchahead-Conversation":"%s"}}}}\n' "$port" "$conv" >"$cfg"
  echo "$n,$arm,$conv" >>"$out/manifest.csv"
  prompt="Use only the wiki tools: search Wikipedia, open the articles you need with fetch, and read them before you answer. Cite the article URLs. Question: $q"
  args=(-p "$prompt" --mcp-config "$cfg" --strict-mcp-config
    --allowedTools mcp__wiki__search mcp__wiki__fetch
    --disallowedTools WebSearch WebFetch
    --output-format json)
  if [ -n "$model" ]; then
    args+=(--model "$model")
  fi
  printf '[%d %s] %s\n' "$n" "$arm" "$q"
  claude "${args[@]}" >"$out/answer-$n.json" 2>"$out/answer-$n.err" || echo "    failed; see $out/answer-$n.err"
done <"$questions"

echo
if [ "$mode" = ab ]; then
  python3 -I "$root/examples/research-server/ab.py" "$out" | tee "$out/ab.txt"
else
  python3 -I "$root/examples/research-server/gate0.py" "$out/ranks.jsonl" "$out/ledger-on.jsonl" | tee "$out/gate0.txt"
fi
echo
echo "Everything is in $out"
