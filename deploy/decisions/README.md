# Optional FRIDA-Decisions check for memory consolidation

The check is off by default. It asks whether each source can be replaced by the surviving record or by a proposed summary. It does not change the embedding model or search ranking.

## Local setup

Use a separate Python environment with the ONNX runtime. Run these commands from the repository root with the model directory set to the local FRIDA-Decisions export.

```sh
python3 -m pip install 'frida-decisions[onnx]==0.2.0' fastapi uvicorn
DECISIONS_MODEL_DIR=/path/to/local/model DECISIONS_THREADS=2 \
  python3 -m uvicorn app:app --app-dir deploy/decisions --host 127.0.0.1 --port 9200
```

Check `GET /health` for `ok=true`. Set `DECISIONS_ENDPOINT=http://127.0.0.1:9200` on the **Levara server** at startup. Leave it empty to disable. The equivalent flags are `--decisions-endpoint` and `--decisions-timeout-ms`. The default request timeout is 15 seconds and can be set via `DECISIONS_TIMEOUT_MS`.

Use a trusted inference service. Each request includes memory text, even in a dry run. This sidecar has no authentication. Bind it to loopback and keep it off the public network. Use the CPU to avoid competing with the embedding server.

## Behaviour

- Start with `consolidate` in its default dry-run mode. Inspect the checked, rejected and error counts. A score below 0.05 vetoes the entire action. A veto keeps the source records active.
- An unavailable sidecar or invalid response is counted as an error. Other pairs are still evaluated. A mechanical merge can proceed using local checks if no pair received a veto. A summary requires a valid score for every source. An authorization failure, a change to a captured record or cancellation stops the run.
- With FRIDA enabled, a deficient summary can receive up to two feedback retries within the existing LLM budget. Missing numeric units may be appended to the draft for review by the check. Invented numbers and excessive entity loss still reject the draft. With FRIDA disabled the existing strict summary check remains in place.
- To give the `long-horizon` profile access to manual consolidation, set `LEVARA_LONG_HORIZON_CONSOLIDATION=true`. This is independent of enabling inference and applies to discovery and dispatch.
- To use a separate summarizer, set `CONSOLIDATION_LLM_PROVIDER`, `CONSOLIDATION_LLM_BASE_URL` and `CONSOLIDATION_LLM_MODEL`. Supply `CONSOLIDATION_LLM_API_KEY` if needed. The `ollama-native` provider uses `/api/chat` with thinking disabled. For Anthropic omit the base URL and use the provider key. An invalid or partial override does not fall back to the global provider.
