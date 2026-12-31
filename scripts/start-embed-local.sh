#!/usr/bin/env bash
# Manage the local embedding endpoint. Explicit EMBED_BENCH_MODEL selects a legacy recipe.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
BENCH_DIR="$ROOT/scripts/load-profiles"
VENV="$BENCH_DIR/.venv-embed"
HOST="${EMBED_HOST:-127.0.0.1}"
PORT="${EMBED_PORT:-9101}"
STATE="${EMBED_STATE_DIR:-$ROOT/data/logs}"
PID_FILE="$STATE/embed-local-$PORT.pid"
LOG="$STATE/embed-local-$PORT.log"
GEMMA=embeddinggemma-2-q8_0
RECIPE="${EMBED_BENCH_MODEL:-$GEMMA}"
if [[ "$RECIPE" == "$GEMMA" ]]; then
  MODEL="$GEMMA"
  DIM=768
else
  read -r MODEL DIM < <(PYTHONPATH="$BENCH_DIR" python3 -c \
    'import sys; from embed_bench.recipes import get_recipe; r=get_recipe(sys.argv[1]); print(r.openai_name, r.dim)' "$RECIPE")
fi

health_ok() {
  local url="http://$HOST:$PORT"
  if [[ "$RECIPE" == "$GEMMA" ]]; then
    curl -fsS --max-time 2 "$url/health" >/dev/null 2>&1 &&
      curl -fsS --max-time 2 "$url/v1/models" 2>/dev/null | python3 -c \
        'import json,sys; sys.exit(not any(m["id"] == sys.argv[1] for m in json.load(sys.stdin)["data"]))' "$MODEL" 2>/dev/null
  else
    curl -fsS --max-time 2 "$url/health" 2>/dev/null | python3 -c \
      'import json,sys; h=json.load(sys.stdin); sys.exit((h.get("model"),h.get("dim")) != (sys.argv[1],int(sys.argv[2])))' "$MODEL" "$DIM" 2>/dev/null
  fi
}

prepare_gemma() {
  local rev=031f0d4b35536f69ab3509d4893c923264fcf253
  local sha=6f1bd4ac6c5df7444f9cca7ca36cafe6cfa34cd6f49fefb1e0b4be8143aed8bc
  local file=embeddinggemma-2-Q8_0.gguf
  local hub="${HF_HUB_CACHE:-${HF_HOME:-$HOME/.cache/huggingface}/hub}"
  local snapshot="$hub/models--unsloth--embeddinggemma-2-GGUF/snapshots/$rev/$file"
  local cache="${XDG_CACHE_HOME:-$HOME/.cache}/levara/$rev"
  local hasher=(shasum -a 256)
  command -v sha256sum >/dev/null && hasher=(sha256sum)
  GGUF="${LEVARA_GEMMA_GGUF:-$snapshot}"
  if [[ -z "${LEVARA_GEMMA_GGUF:-}" && ! -f "$GGUF" ]]; then
    GGUF="$cache/$file"
    if [[ ! -f "$GGUF" ]]; then
      mkdir -p "$cache"
      local tmp
      tmp="$(mktemp "$cache/download.XXXXXXXX")"
      if ! curl --fail --location --retry 2 -o "$tmp" "https://huggingface.co/unsloth/embeddinggemma-2-GGUF/resolve/$rev/$file" ||
         [[ "$("${hasher[@]}" < "$tmp" | awk '{print $1}')" != "$sha" ]]; then
        rm -f "$tmp"
        echo "Failed to fetch verified $file" >&2
        return 1
      fi
      mv "$tmp" "$GGUF"
      return 0
    fi
  fi
  if [[ ! -f "$GGUF" || "$("${hasher[@]}" < "$GGUF" | awk '{print $1}')" != "$sha" ]]; then
    echo "Expected $file with SHA-256 $sha at $GGUF" >&2
    return 1
  fi
}

prepare() {
  if [[ "$RECIPE" == "$GEMMA" ]]; then
    LLAMA="${LLAMA_SERVER:-llama-server}"
    if ! command -v "$LLAMA" >/dev/null; then
      echo "Install llama.cpp with EmbeddingGemma 2 support (tested b12977) or set LLAMA_SERVER." >&2
      return 1
    fi
    prepare_gemma
  elif [[ ! -x "$VENV/bin/uvicorn" ]]; then
    python3 -m venv "$VENV"
    "$VENV/bin/pip" install "model2vec==0.4.0" "fastapi==0.115.0" "uvicorn[standard]==0.32.0" "pydantic==2.9.2" "numpy==1.26.4"
  fi
}

serve() {
  if [[ "$RECIPE" == "$GEMMA" ]]; then
    exec "$LLAMA" -m "$GGUF" --alias "$MODEL" --host "$HOST" --port "$PORT" \
      --embedding --embd-normalize 2 --ctx-size 16384 --batch-size 4096 --ubatch-size 4096 \
      --parallel 4 --no-cache-prompt --no-warmup --no-webui
  fi
  cd "$BENCH_DIR"
  exec env EMBED_BENCH_MODEL="$RECIPE" "$VENV/bin/uvicorn" embed_bench.server:app --host "$HOST" --port "$PORT" --workers 1
}

case "${1:-ensure}" in
  config) echo "$MODEL $DIM" ;;
  weights) prepare_gemma; echo "$GGUF" ;;
  serve) prepare; serve ;;
  ensure|start)
    if health_ok; then echo "$MODEL ready at $HOST:$PORT"; exit 0; fi
    if curl -sS --max-time 2 "http://$HOST:$PORT/health" -o /dev/null 2>/dev/null; then
      echo "Another service occupies $HOST:$PORT. Expected $MODEL. Select a free EMBED_PORT or stop the existing service." >&2
      exit 1
    fi
    prepare
    mkdir -p "$STATE"
    (trap '' HUP; serve) </dev/null >>"$LOG" 2>&1 &
    pid=$!
    for _ in {1..90}; do
      if ! kill -0 "$pid" 2>/dev/null; then tail -20 "$LOG" >&2; exit 1; fi
      if health_ok; then
        echo "$pid" > "$PID_FILE"
        echo "$MODEL ready at $HOST:$PORT"
        exit 0
      fi
      sleep 1
    done
    kill "$pid" 2>/dev/null || true
    echo "Timed out waiting for $MODEL on $HOST:$PORT. See $LOG." >&2
    exit 1
    ;;
  status) health_ok && echo "$MODEL ready at $HOST:$PORT" ;;
  stop)
    if [[ -f "$PID_FILE" ]]; then
      pid="$(cat "$PID_FILE")"
      command_line="$(ps -p "$pid" -o args= 2>/dev/null || true)"
      if [[ "$command_line" == *"--alias $MODEL --host $HOST --port $PORT "* ||
            "$command_line" == *"embed_bench.server:app --host $HOST --port $PORT "* ]]; then
        kill "$pid"
      fi
      rm -f "$PID_FILE"
    fi
    ;;
  *) echo "Usage: $0 {ensure|start|serve|status|stop|config|weights}" >&2; exit 2 ;;
esac
