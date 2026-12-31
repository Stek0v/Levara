# Delayed memory policy benchmark

One local writer chooses whether to recall, save, supersede or skip each observation. A fresh reader then answers delayed questions under an identical retrieval protocol in both arms. The baseline uses Levara's frozen save-trigger instructions. The candidate adds the proposed decision-replacement rule. The input, expected answers and source IDs are synthetic. Actors see only their own inputs. The sealed split is for evaluation after choosing the candidate.

From the repository root, Python 3.11+ runs the offline checks with the standard library:

```sh
python3 benchmark/policy_eval.py validate
python3 benchmark/policy_eval.py self-check
```

## Live prerequisites

Use a disposable authenticated Levara instance with a fresh SQLite DB and vector root, a real embedding worker and MCP tools for recall, save, supersession and index status. The checked-in manifest expects HTTP on loopback port 18125 and a local Ollama on port 18434 with the pinned qwen2.5:1.5b digest. Supply the disposable user's JWT in `LEVARA_PILOT_TOKEN`. Ordinary authenticated registration on the disposable server returns an access token. Keep it out of run manifests and reports. The preflight writes a unique probe, waits for its index job, then reads it back.

The pilot used the server built from `./cmd/server` with `DB_PROVIDER=sqlite`, a fresh `DB_PATH`, a fresh `JWT_SECRET`, `LEVARA_MCP_TOOLSET=full`, and the following flags. Provide the actual disposable root as `PILOT_DIR` and your local embedding endpoint as `PILOT_EMBED_URL`.

```sh
export DB_PROVIDER=sqlite DB_PATH="$PILOT_DIR/levara.sqlite" LEVARA_MCP_TOOLSET=full
export JWT_SECRET="$(python3 -c 'import secrets; print(secrets.token_hex(32))')"
go build -o "$PILOT_DIR/server" ./cmd/server
"$PILOT_DIR/server" -profile=standalone-embed -host=127.0.0.1 -port=18125 -grpc-port=0 \
  -data-dir="$PILOT_DIR/vectors" -dim=768 -embed-endpoint="$PILOT_EMBED_URL" \
  -embed-model=embeddinggemma-300m -embed-require=true -embed-keepalive-interval=0 \
  -require-auth=true -mcp-audit-log="$PILOT_DIR/audit"
```

## Run and read

```sh
python3 benchmark/policy_eval.py preflight
python3 benchmark/policy_eval.py run --split smoke --comparison aa --output runs/smoke-aa
python3 benchmark/policy_eval.py run --split smoke --output runs/smoke-ab
python3 benchmark/policy_eval.py run --split dev --output runs/dev
python3 benchmark/policy_eval.py report --runs runs
# After inspecting development failures and freezing the candidate
python3 benchmark/policy_eval.py run --split sealed --output runs/sealed
python3 benchmark/policy_eval.py report --runs runs
```

The smoke subset covers confirmed, tentative and foreign-only observations. The development split combines 12 starter histories with 12 additional histories. The sealed split contains 16 independently authored histories. Run a second sealed comparison in a fresh directory when the first qualifies for confirmation. Use `--manifest PATH` on each command for a different configuration, with corpus paths relative to that manifest.

Every run directory retains both prompts, digests, paired outcomes, raw reader responses, tool traces, model usage and execution failures. The report recalculates grades, verifies identities and reports one outcome per history even when it contains multiple questions. The 95% interval resamples whole paired histories. A passing software test verifies evaluator behavior. The selection decision depends on observed outcomes, costs and the prespecified gates. Zero gains or an inconclusive outcome are valid experimental results.

The [read-before-write experiment](readfirst.md) compares optional and mandatory consultation of an already stored decision. It uses a separate paired corpus and reports the observed operation and post-update memory state.
