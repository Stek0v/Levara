# Levara on Raspberry Pi

Use a 64-bit ARM64 system and size the server, vectors and separate model
processes together. A device's RAM size alone does not establish document
capacity or retrieval latency. Start with [local setup](../../docs/user/getting-started.md)
and [profile presets](../../docs/operations/profile-presets.md).

## Installer path

The provided installer is an opinionated system setup, not just a binary copy.
It can install packages, configure swap, download models, create users/directories
and write/start services. Review [setup.sh](setup.sh) before applying it to a host.

```bash
make arm64
ssh pi@raspberrypi 'mkdir -p ~/levara-install'
scp levara-arm64 deploy/raspberry/setup.sh pi@raspberrypi:~/levara-install/
```

On the intended installation host, inspect the copied script and configuration,
then run `sudo bash setup.sh` from that directory when ready to install.
Replace the example SSH host with your own; this is not a production endpoint.

The script installs the server as `/usr/local/bin/levara` (despite the client
binary having that name in a source checkout). Its SQLite path is
`/var/lib/levara/levara.db`, while vector data is under `/var/lib/levara/data`.
The installer and the separate [example unit](levara.service) both use HTTP
port `8080`. The installer chooses dimension and shard count by model. Check
`systemctl cat levara` for the effective unit and overrides before testing.

The existing Pi used for the reranker example runs Levara on port `8090`.
For the checks below, set the origin in your shell to match your installation.

```sh
LEVARA_URL=http://127.0.0.1:8080    # installer default
# LEVARA_URL=http://127.0.0.1:8090  # existing Pi
curl -fsS "$LEVARA_URL/health"
```

## Persistent rerank on the current Pi host

The checked-in [levara-rerank.service](levara-rerank.service) matches the
existing `stek0v` installation. It reads the application and model from:

```text
/home/stek0v/rerank-bench/sidecar/app.py
/home/stek0v/rerank-bench/onnx/mmini-L12-int8/model_quantized.onnx
```

Verify those files and Python dependencies before installing the unit:

```sh
test -r /home/stek0v/rerank-bench/sidecar/app.py
test -r /home/stek0v/rerank-bench/onnx/mmini-L12-int8/model_quantized.onnx
/usr/bin/python3 -c 'from optimum.onnxruntime import ORTModelForSequenceClassification; import fastapi, uvicorn'
```

Install with a timestamped rollback copy, then start the loopback-only sidecar:

```sh
stamp=$(date -u +%Y%m%dT%H%M%SZ)
if test -f /etc/systemd/system/levara-rerank.service; then
  sudo cp -a /etc/systemd/system/levara-rerank.service \
    "/etc/systemd/system/levara-rerank.service.bak.$stamp"
fi
sudo install -m 0644 deploy/raspberry/levara-rerank.service \
  /etc/systemd/system/levara-rerank.service
sudo systemctl daemon-reload
sudo systemctl enable --now levara-rerank.service
curl -fsS http://127.0.0.1:9100/health | jq -e '.ok == true'
```

Only after that health gate succeeds, connect Levara to the sidecar:

```sh
sudo install -d -m 0755 /etc/systemd/system/levara.service.d
sudo tee /etc/systemd/system/levara.service.d/rerank.conf >/dev/null <<'EOF'
[Service]
Environment=RERANK_ENDPOINT=http://127.0.0.1:9100/rerank
Environment=RERANK_MODEL=mmarco-mMiniLMv2-L12-H384-v1-int8
EOF
sudo systemctl daemon-reload
sudo systemctl restart levara.service
curl -fsS "$LEVARA_URL/health/details" | jq -e '.services.rerank.status == "connected"'
```

Rollback removes the Levara endpoint first, then disables the sidecar. Restore
the timestamped unit when one was created; otherwise remove the installed unit:

```sh
stamp=20261008T000000Z # replace with the timestamp printed during installation
sudo rm -f /etc/systemd/system/levara.service.d/rerank.conf
sudo systemctl disable --now levara-rerank.service
if test -f "/etc/systemd/system/levara-rerank.service.bak.$stamp"; then
  sudo cp -a "/etc/systemd/system/levara-rerank.service.bak.$stamp" \
    /etc/systemd/system/levara-rerank.service
else
  sudo rm -f /etc/systemd/system/levara-rerank.service
fi
sudo systemctl daemon-reload
sudo systemctl restart levara.service
```

## Network and credentials

The server defaults to loopback. Prefer a trusted tunnel or a local TLS proxy;
for direct remote access explicitly configure bind/auth and restrict access.
Use [Team setup](../../docs/tutorials/04-team-deploy.md) before sharing data.
Model sidecars have their own listeners and security settings.

MCP clients connect to `/mcp`; REST/CLI base includes `/api/v1`.
[Agent integration](../../docs/tutorials/02-agent-integration.md) covers tokens
and client configuration. Search quality depends on available models and indexes;
a Pi does not automatically gain a populated temporal graph.

## Measure before tuning

Current server flags are:

| Flag | Default | Purpose |
|---|---|---|
| `-hnsw-m` | 16 | Maximum graph neighbors per node |
| `-hnsw-ef-mult` | 8 | Search candidate multiplier relative to k |
| `-hnsw-ef-min` | 64 | Minimum search candidate budget |
| `-dim` | 128 | Must match the actual embedding output |
| `-shards` | See server help/config | Sharding choice affects resource use |

`HNSW_M`, `HNSW_EF_MULT` and `HNSW_EF_MIN` in an environment file do not override
these flags. Change the installed service's explicit `ExecStart` settings and
validate the final configuration. `ef` search settings are not a formula for
construction quality. Changing a graph's structure may require rebuilding it;
changing dimension/model requires a compatible collection/reindex plan.

Measure on a fixed document/query set: record model and dimension, k, index
size, recall/relevance, request p50/p95, build time, server RSS and each sidecar's
RSS. Repeat at quiet load and then at the required concurrency. Adjust one
setting at a time; reducing M/ef can trade recall for resources. Do not infer
quality solely from a successful health response.

The generated systemd `MemoryMax=2G` applies to the server unit, not to all model
processes. Check total host memory, swap, thermal throttling and storage latency
separately. Prefer an empirically adequate corpus/model budget to generic
claims about 50K/200K vectors or fixed latency on every Pi.

## Monitoring and backup

```bash
systemctl status levara --no-pager
journalctl -u levara -n 50 --no-pager
curl -fsS "$LEVARA_URL/health"
```

[monitor.sh](monitor.sh) and [backup.sh](backup.sh) are repository helpers; the
installer does not copy them to `/opt/levara/`. The monitor hardcodes port
`8080`. Adjust its URLs for a custom port and verify both helpers' paths
before installing or scheduling them. In particular, back up the
actual SQLite path as well as the separate data directory and any original
object storage. Follow the [complete inventory and restore process](../../docs/operations/deployment.md#backup-and-recovery),
not an unchecked cron copy of a helper.

Further guides: [integrations](../../docs/developer/integrations.md),
[document processing](../../docs/user/document-management.md),
[search/rerank](../../docs/user/search-strategies-guide.md),
[testing](../../docs/testing/README.md).
