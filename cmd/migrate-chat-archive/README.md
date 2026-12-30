# Build an EmbeddingGemma shadow of a native chat archive

Use a complete, immutable local snapshot of the collection's single native WAL. Capture the count of live IDs at the same revision. The tool opens the snapshot read-only, strictly validates every frame and replays insert, update, delete and reinsert operations into an on-disk SQLite inventory. It requires a local EmbeddingGemma 2 Q8 llama-server with the Levara model alias `embeddinggemma-2-q8_0`, 768-dimensional L2-normalized embeddings and the `/tokenize` and `/v1/embeddings` endpoints.

On macOS or Linux, build the binary and start in a **new staging directory** outside the running Levara data directory. Replace the three paths, expected count and port with the values for your snapshot and sidecar.

```bash
go build -o /tmp/migrate-chat-archive ./cmd/migrate-chat-archive
/tmp/migrate-chat-archive \
  -source-wal /snapshots/chat-imports-v2/meta.bin.wal -source-dim 768 \
  -expected-parents 905951 -name chat-imports-v2 \
  -work /staging/chat-gemma -llama http://127.0.0.1:19101 \
  -max-tokens 1800 -batch 4
```

The token budget includes the document prompt and special tokens. The tool splits oversized texts on UTF-8 boundaries, checks the tokenized length of every final piece and requires the embedding response to account for every input token. The standard document field is `text`. For records without nonempty `text`, it uses the first nonempty field among `description`, `name` and `content`. The output keeps the source metadata, updates `embedding_contract` and `embedding_version`, and stores the exact piece in its original field. The first chunk retains the original ID. Every chunk's `archive_chunk` object records `parent_id`, `field`, zero-based `part`, total `parts`, and half-open UTF-8 byte offsets `start_byte` and `end_byte`. Concatenating that field in part order restores all source text, including whitespace. A conflicting source field or reserved ID causes the job to stop.

Repeat the build command to resume. Each checkpoint records the fsynced output prefix and cumulative SHA-256 after at most 64 parents. A retry verifies that prefix and discards uncommitted output. The checkpoint identity binds the source WAL digest, dimensions, expected count, collection, token budget and embedding contract. You can vary the request batch size between attempts. Pass `-min-free-bytes 5368709120` to require 5 GiB of available disk space before indexing and each group. A low-space stop preserves the last committed checkpoint. RAM usage is bounded by the source frame, SQLite page cache and inference batch. Disk usage includes the active-ID index and the output WAL, with 3,072 vector bytes plus ID, framing and metadata per chunk. Levara builds its metadata file and search index when it opens the completed collection.

Before cutover, run verification again with the same snapshot and token budget.

```bash
/tmp/migrate-chat-archive -verify-only \
  -source-wal /snapshots/chat-imports-v2/meta.bin.wal -source-dim 768 \
  -expected-parents 905951 -name chat-imports-v2 \
  -work /staging/chat-gemma -max-tokens 1800
```

The verifier matches every shadow chunk against its current source parent, checks all metadata and contiguous text coverage, verifies both WAL checksums and compares the totals to `READY.json`. The completed native collection is under `WORK/collections/NAME/`. Cutover is a separate operator action. Confirm that the quiesced source still matches the verified snapshot digest immediately before switching or explicitly reconcile intervening writes first.
