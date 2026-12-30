# Project an archive BM25 snapshot

Run this offline after `migrate-chat-archive` has verified its shadow and produced `READY.json`. Supply the immutable BM25 JSONL from the same source snapshot, the completed native work directory and an independently determined count of live lexical IDs. Use an existing private output directory on a staging volume. The operation has no network dependencies.

```sh
mkdir -m 700 /stage/new-lexical
go run ./cmd/migrate-chat-lexical \
  -source-bm25 /snapshots/archive.jsonl \
  -work /stage/native-job \
  -name chat-imports-v2 \
  -expected-lexical-parents 7504 \
  -out /stage/new-lexical/archive.jsonl
```

The command replays source puts, deletes and clears, then streams the verified native WAL. Every live lexical parent must match its native text, complete UTF-8 byte coverage, JSON metadata and access fields. Only chunk provenance and the embedding contract may change. The first chunk keeps the parent ID. Additional chunks receive their native IDs and the corresponding text spans. Native-only parents are skipped. Chunking can change BM25 scores because document lengths and document frequencies change.

Before making the output available, the command verifies the WAL against the READY checksum and counts, reloads the staged file with Levara’s strict BM25 reader, and compares its document count and SHA-256 with the writer. It refuses to overwrite an existing destination. The JSON report includes the input and output checksums and the counts of lexical parents, split parents and verified child documents. Save the report with the staging receipts. Set `LEVARA_BM25_SNAPSHOT_MAX_DOCS` to the deployment’s value so the staging check uses the same exclusive startup limit. At cutover use the collection’s existing encoded BM25 filename.
