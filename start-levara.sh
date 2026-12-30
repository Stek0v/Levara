#!/usr/bin/env bash
# Start Levara on Mac with PostgreSQL metadata (port 8081).
# Uses native macOS/Homebrew PostgreSQL by default; no Docker required.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")" && pwd)"
cd "$ROOT"

if [[ -f "$ROOT/.env.postgres.local" ]]; then
  # shellcheck disable=SC1091
  source "$ROOT/.env.postgres.local"
elif [[ -f "$ROOT/deploy/profiles/local.postgres.env.example" ]]; then
  # shellcheck disable=SC1091
  source "$ROOT/deploy/profiles/local.postgres.env.example"
fi

export DB_PROVIDER="${DB_PROVIDER:-postgres}"
export DB_HOST="${DB_HOST:-${POSTGRES_HOST:-localhost}}"
export DB_PORT="${DB_PORT:-${POSTGRES_PORT:-5432}}"
export DB_USERNAME="${DB_USERNAME:-${POSTGRES_USER:-$(id -un)}}"
export DB_PASSWORD="${DB_PASSWORD:-${POSTGRES_PASSWORD:-}}"
export DB_NAME="${DB_NAME:-levara}"

if [[ -z "${DATABASE_URL:-}" ]]; then
  if [[ -n "${POSTGRES_DSN:-}" ]]; then
    export DATABASE_URL="$POSTGRES_DSN"
  elif [[ -n "$DB_PASSWORD" ]]; then
    export DATABASE_URL="postgres://${DB_USERNAME}:${DB_PASSWORD}@${DB_HOST}:${DB_PORT}/${DB_NAME}?sslmode=disable"
  else
    export DATABASE_URL="postgres://${DB_USERNAME}@${DB_HOST}:${DB_PORT}/${DB_NAME}?sslmode=disable"
  fi
fi

"$ROOT/scripts/postgres-dev.sh" ensure

local_endpoint="http://${EMBED_HOST:-127.0.0.1}:${EMBED_PORT:-9101}/v1/embeddings"
if [[ -z "${EMBEDDING_ENDPOINT:-}" ]]; then
  read -r local_model local_dim < <("$ROOT/scripts/start-embed-local.sh" config)
  if [[ -n "${EMBEDDING_MODEL:-}" && "$EMBEDDING_MODEL" != "$local_model" ]]; then
    echo "Set EMBEDDING_ENDPOINT for external model $EMBEDDING_MODEL or select its local EMBED_BENCH_MODEL recipe." >&2
    exit 1
  fi
  "$ROOT/scripts/start-embed-local.sh" ensure
  export EMBEDDING_ENDPOINT="$local_endpoint"
  export EMBEDDING_MODEL="$local_model"
  export EMBEDDING_DIMENSIONS="${EMBEDDING_DIMENSIONS:-$local_dim}"
elif [[ "$EMBEDDING_ENDPOINT" == "$local_endpoint" && "${EMBEDDING_MODEL:-embeddinggemma-2-q8_0}" == "embeddinggemma-2-q8_0" ]]; then
  export EMBEDDING_MODEL=embeddinggemma-2-q8_0
  export EMBEDDING_DIMENSIONS="${EMBEDDING_DIMENSIONS:-768}"
  "$ROOT/scripts/start-embed-local.sh" ensure
elif [[ -z "${LEVARA_DIM:-${EMBEDDING_DIMENSIONS:-}}" ]]; then
  echo "Set EMBEDDING_DIMENSIONS to the output dimension of $EMBEDDING_ENDPOINT." >&2
  exit 1
fi

# Bench/eval hammers /auth/login — default server cap is 10/min/IP (not a DB limit).
export RATE_LIMIT_AUTH_MAX="${RATE_LIMIT_AUTH_MAX:-10000}"
export RATE_LIMIT_AUTH_WINDOW_SECONDS="${RATE_LIMIT_AUTH_WINDOW_SECONDS:-60}"
export LEVARA_HTTP_ACCESS_LOG="${LEVARA_HTTP_ACCESS_LOG:-false}"
export LEVARA_MCP_TOOLSET="${LEVARA_MCP_TOOLSET:-memory}"
export LEVARA_MCP_AUDIT_LOG="${LEVARA_MCP_AUDIT_LOG:-$ROOT/data/audit/mcp-local}"
mkdir -p "$LEVARA_MCP_AUDIT_LOG"

# Stop previous instance on :8081 if any
if pgrep -f "levara-server.*-port=8081" >/dev/null 2>&1; then
  pkill -f "levara-server.*-port=8081" || true
  sleep 2
fi

exec "$ROOT/levara-server" \
  -profile=standalone-embed \
  -dim="${LEVARA_DIM:-${EMBEDDING_DIMENSIONS}}" \
  -port=8081 \
  -grpc-port=0 \
  -data-dir="$ROOT/data" \
  -node-id=mac1 \
  -require-auth=false \
  -pg-url="$DATABASE_URL" \
  -embed-keepalive-interval="${EMBED_KEEPALIVE_INTERVAL:-5m}" \
  -mcp-audit-log="$LEVARA_MCP_AUDIT_LOG"
