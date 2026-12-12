# Levara in plain English

[Русский](explainer.md) · [All guides](../README.md)

Levara helps an AI assistant pick up work in a new chat. You can retrieve an earlier decision, check a policy in the original document and see where the answer came from. Connecting the assistant does not import your chat history.

[Check memory](#memory-across-two-chats) · [Find a document](#search-in-the-web-interface) · [Choose a mode](#seven-search-modes) · [Troubleshoot](#troubleshooting) · [Configure a server](#technical-quick-reference) · [Deploy for others](#from-one-person-to-an-organization)

## Memory across two chats

**You need** an assistant already connected to Levara and permission to write to an empty training project. This example stores project records in the `acme-demo` collection. If your training collection has a different name, replace it in both chats. You can do this without a terminal, real documents or access to your email.

### Chat 1. Save one decision

Copy this request. Acme and its policy are fictional.

```text
Check your Levara connection and list the records in the acme-demo training collection.
If access is missing, the list is not empty or the check fails, stop and explain why.
Make a unique key starting with acme-returns and a short random suffix.
Save only the decision and reason in room returns, hall decision.
Acme chose a 14-day return period so customers have time to try the product.
The meeting is tomorrow at 11. Leave that detail out of memory.
Read the record back from Levara by key and show its collection, key, ID and text.
```

Open the tool's read result. Look for the period, reason and ID, the record's unique identifier. Copy **only the key**. If the assistant cannot see Levara, go to [troubleshooting](#troubleshooting). Reusing a key in the same project can overwrite your existing record even in a different room.

### Chat 2. Check without giving away the answer

Open a new chat with the same server and account. Replace `<key>` with the key you copied. Leave out the earlier answer.

```text
Find record <key> in the acme-demo collection in Levara.
What did the store decide and why? Show the key, ID and text from the read result.
If it is missing, say so. Do not save anything or guess.
```

**Success** means both reads show the same ID, key, decision and reason. The meeting time should be absent. Inspect the actual `recall_memory` or `list_memories` result. A plausible answer alone cannot establish where it came from.

If deletion is available, you can ask the assistant to remove just this training record by its verified ID. For read-only access, ask the owner for the key to an existing training decision and start with the second chat.

## One question and three sources

**“What is the last day I can return my Acme order?”** The saved decision explains an earlier choice. Check the current published policy for the rule in force. Calculating a deadline also requires the delivery date and the rule for counting days.

![The assistant chooses permitted sources, checks the answer and decides separately what to retain](../../assets/readme/sources.svg)

| What you need | Where to check | What to keep in Levara |
|---|---|---|
| Current return period | Approved store policy | For repeated searches, process only the permitted document. Check the version of any existing copy |
| Delivery date | Read the relevant email once with permission or ask the customer | Keep the correspondence and order details out of team memory |
| Reason for the decision | Retrieve the project record and verify its basis | Save a verified decision with its reason once. Mark it as superseded if it changes |

**A useful answer** might be “Acme's policy says 14 days. I still need the delivery date and the rule for counting the first day.” If the assistant checked only memory, it should say so.

To have the assistant select sources, add the [memory workflow](memory-workflow-skill.md) to its instructions or try this request.

```text
Check this project's decisions first. Choose permitted sources for the question.
Stop when you can support the answer. Show the source and version.
List what you read once, what you saved and what is still missing.
Do not import the whole archive or save personal data, secrets or duplicates.
```

The assistant follows its instructions and permissions. External assistants and models may receive text even when the database runs on your computer. Check where data goes before using real files.

## Search in the web interface

This separate exercise finds text inside a file. It requires Levara's web interface, permission to upload and an embedding model that converts text for search. The memory exercise only needs SQLite on the server.

1. Create `acme.txt` containing the single paragraph below.
2. Open **Projects** (`/datasets`), choose **New project per upload** and click **Upload files**. Select the file.
3. Note the project name next to the file and wait for **Ready to search**. The upload starts processing without building a graph.
4. Open **Search** at `/search`. Some versions show `nav.search` in the sidebar. Choose that exact collection. If you see **Project collection name**, enter the name you noted.
5. Choose **Sparse (BM25)**, enter `Acme` and click **Search**. Then try **Hybrid** with “I changed my mind about a purchase. How long do I have?”

```text
Acme store policy. Customers can return a product within 14 days. Keep the receipt.
```

**Check the result.** Look for the passage with the return period and the right collection name. Previews can be cut short. Go back to Projects or open the original file and verify the whole paragraph. A word match checks that the text is present. The second query tests retrieval by meaning.

[Processing and document permissions, RU](document-management.md) · [WebUI setup](../operations/webui-operations.md)

## Seven search modes

Compare “How much time do I have to return an Acme product?” in the same collection. The menu changes how Levara searches. Your content and permissions stay the same.

> **How results are produced**
>
> - Sparse, Dense or Hybrid → list of passages
> - Precise → semantic search → refill → MiniLM scoring → new order
> - RAG → search → draft an answer → check the original
> - Graph → relationships → verify against documents

| WebUI mode | When to choose it | What to check with Acme |
|---|---|---|
| **Auto** · `AUTO` | Getting started | The server chooses a strategy using the query and available services. Look for the period in the results |
| **Sparse (BM25)** · `CHUNKS_LEXICAL` | You know an exact word or number | A match for `Acme` in the word index. Try omitting the name too |
| **Dense** · `CHUNKS` | The wording differs from the document | A passage close in meaning. Query and index must use compatible models |
| **Hybrid** · `HYBRID` | Both the name and the meaning matter | A list combining ranks from both searches. Check that both indexes are available |
| **Precise** · `PRECISE` | The right result appears too far down | MiniLM scores up to 20 accessible candidates again. Compare the first result and latency with Dense |
| **RAG** · `RAG_COMPLETION` | You need a written answer | A generative model drafts the answer. Verify “14 days” in the text. You may get an abstention or passages alone |
| **Graph** · `GRAPH_COMPLETION` | You need relationships between entities | Relationship lookup requires a graph. The sample upload skips graph extraction. In a suitable dataset ask who approves Acme's policy and verify the relationship |

**Why Precise takes longer.** After retrieval and any additional candidate fetches, MiniLM reads the question alongside each passage. For 1–10 pairs the limit is 512 tokens per pair. For 11–20 it starts with 128 tokens. If any pair was cut short, the top ten get a second pass at 512. Tokens are pieces of text. Changing the order cannot recover a document missing from the candidate list.

In a [test on 15 Russian questions, RU](../testing/README.md#точный-поиск-на-русских-запросах) on 12 December 2026, a direct answer ranked first 8 times through WebUI and 7 through MCP. It appeared in the top five 8 times on each channel. Across two runs the median time to receive and parse a response was 3.81 s and 3.87 s respectively. These measurements cover one archive and exclude screen rendering. A passage score is not the probability that an answer is correct.

[Search parameters and differences between clients, RU](search-strategies-guide.md)

## Troubleshooting

| Symptom | Check first | Next step |
|---|---|---|
| Assistant cannot see Levara | Is the server connected in this client? | Set the server's MCP URL in your client, reconnect and refresh the tool list. See [agent integration](../tutorials/02-agent-integration.md) |
| Access denied or 401/403 | Account, organization and permission to read or change this resource | Sign in again or ask the owner to check access. Keep tokens out of chat |
| Sign-in works but upload gets 403 | Identify the denied request and check upload rights for the target project | If other browser writes fail too, ask the operator to [check the WebUI address](#connecting-the-webui) |
| Decision appears missing | Server, account, collection and exact key | Check the record list and database connection. The opening brief only shows part of memory |
| Upload succeeded but no matches | Collection name, processing status and published version | Try a rare word with Sparse. If missing, check whether any passages were created |
| Sparse works but Dense is empty | Embedding service, dimensions and index model | Restore a compatible service. Validate and rebuild the index when changing embedding models |
| Precise unavailable | Semantic retrieval and MiniLM | Check both services. If only MiniLM is down, choose Dense or Hybrid |
| RAG returned no answer | Retrieved passages and generation service | Read the original. Narrow the question if the sources are insufficient |

**A passage can appear without an answer.** On the sample file with generation disabled, RAG retrieved the paragraph and returned `generation_unavailable`. Graph returned the same paragraph with `abstained=false` and an empty `answer`. Check the answer text and source even when the server reports no abstention.

## Technical quick reference

**MCP** is the protocol an assistant uses to call server tools. `collection` selects the project, `room` the topic and `hall` the kind of knowledge. The server checks permissions separately.

> **Assistant workflow**
>
> 1. Connect → `tools/list` → select the project
> 2. `wake_up` → `recall_memory` → verify the source
> 3. `save_memory` for a new decision → read back by key

The `core` toolset is enough for the two chats. If a tool is missing from `tools/list`, check the toolset and feature flags. A listed tool does not grant document access.

On `/mcp` with write access, call `set_context` and `wake_up(max_tokens=300)` in the same session. Supply `collection` explicitly on independent calls. The stateless `/mcp/2026-07-28` route omits `set_context`. Send protocol metadata and an explicit collection on each call that accepts it. See the [API reference](../developer/api-reference.md).

### Where to check the data

| Source | Verification path |
|---|---|
| Memory | `recall_memory` → `results[].id`, `key`, `value`. After `save_memory` check `ok=true` and read the record back |
| Document | `search` → passage → current published original |
| Chat history | For saved conversations use `search_chats` → `recall_chat`. Verify the date and speaker |
| Graph | `query_entity` → relationship on the relevant date → supporting document |
| Markdown [workspace, RU](../developer/markdown-native-workspace.md) | `workspace_search` → `workspace_read` → verify current text before editing |
| [Long-running task](long-horizon-runtime.md) | `task_bootstrap` → steps and evidence → `task_validate` → `task_complete`. Confirm `status=completed` |

Tasks require SQL, `LEVARA_LONG_HORIZON_RUNTIME=1` and the `long-horizon` or `full` toolset. The ledger stores progress. Execution requires an external agent or a separately authorized built-in worker with limited actions.

### Local checks

For a fresh install, use Git, the Go version from `go.mod` and Make. Run `make build` from the repository root. This example assumes a free port, an empty data directory and a trusted computer isolated from other users. Configure authentication and permissions before sharing the server.

```bash
LEVARA_PROFILE=personal LEVARA_MCP_TOOLSET=core DB_PROVIDER=sqlite DB_PATH="$PWD/data/levara.db" \
./levara-server -profile=standalone -host=127.0.0.1 -port=8080 \
  -grpc-port=0 -dim=768 -data-dir="$PWD/data"
```

In a second terminal check the server with `curl` and `jq`. Point the local client at `http://127.0.0.1:8080/mcp`.

```bash
curl -fsS http://127.0.0.1:8080/health/details | jq '.services | {database,embed}'
curl -fsS http://127.0.0.1:8080/mcp -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}' | jq '.result.tools[].name'
```

Expect `database.status=connected`, `provider=sqlite` and the tools `save_memory`, `recall_memory`, `list_memories`. Memory works with `embed.status=not_configured`. Check `error` and `result.isError` on tool calls even with HTTP 200. To test persistence, stop the training server with Ctrl+C, start it again with the same `DB_PATH` and repeat the read.

### Connecting the WebUI

The interface runs separately. For the local example set the browser-facing address before starting the **Levara server**.

```bash
export LEVARA_AUTH_PUBLIC_ORIGIN=http://127.0.0.1:3000
```

For uploads start the server with an embedding service configured and `-profile=standalone-embed`. With Node.js and npm installed, start the **WebUI** in a second terminal from the repository root.

```bash
cd webui
npm ci
LEVARA_API_URL=http://127.0.0.1:8080 npm run dev -- -H 127.0.0.1 -p 3000
```

Open `http://127.0.0.1:3000` and sign in to a training account. Match the exact scheme, host and port. Browsers treat `localhost` and `127.0.0.1` as different hosts. Omit paths and trailing slashes. Use the public HTTPS origin and require authentication for a shared deployment. [Try uploading a file](#search-in-the-web-interface).

### Comparing clients

| Client | Text search parameters | Default |
|---|---|---|
| WebUI | `/search` → collection and mode | Auto, 20 |
| REST | `POST /api/v1/search/text`, `query_text`, `query_type` | AUTO, 10 |
| MCP | `search`, `search_query`, `search_type` | AUTO, 10, `dedup=true` |
| CLI | `levara search`, `--collection`, `--type`, `--top-k` | CHUNKS, 10 |

Compare the same `collection`, `top_k` and explicit mode, such as `CHUNKS_LEXICAL` for Sparse. In REST request `include_debug:true` and check `search_type` and `items`. In MCP inspect `search_type` and `results`. MCP AUTO chooses between `CHUNKS`, `CHUNKS_LEXICAL` and `HYBRID`. Select PRECISE explicitly. Use REST or WebUI for RAG and Graph generation.

**Diagnosing PRECISE.** Without an embedding service in the local example, Dense may return `[]` while PRECISE returns HTTP 503. If semantic search works, check `PRECISE_RERANK_ENDPOINT` and reachability from the Levara host. For the default MiniLM address run `curl -fsS http://127.0.0.1:9103/health`. Only a nonempty candidate list triggers a call. If MiniLM fails, REST reports 503 and MCP returns a tool error.

Try this on the local server **after** processing the file. Replace `demo` with the collection name from Projects. Look for the `Acme` paragraph in `items`.

```bash
curl -fsS http://127.0.0.1:8080/api/v1/search/text \
  -H 'Content-Type: application/json' \
  -d '{"query_text":"Acme","query_type":"CHUNKS_LEXICAL","collection":"demo","top_k":5,"include_debug":true}'
```

[Install from scratch](getting-started.md) · [Model integration, RU](../developer/integrations.md) · [API contract](../api-contract.md)

## From one person to an organization

Choose a setup based on who needs the data. You can start with any of these profiles.

> **Who needs access**
>
> - One person → Personal
> - Two independent databases → Solo Pro
> - Different permissions for colleagues → Team
> - Multiple organizations and central auditing → Enterprise

| Profile | Configure | Acceptance check |
|---|---|---|
| Personal · `personal` | Local server and SQLite | Read the same decision after a restart |
| Solo Pro · `solo_pro` | For two servers configure a remote address and authorize sync. Two clients of one server don't need sync | Run `pull` on training data and verify the key on the receiving server. Vectors are excluded by default |
| Team · `team` | PostgreSQL, `-require-auth`, stable `JWT_SECRET`, separate accounts | Share one file with a colleague and check that a neighboring file is denied. Revoke access and repeat the read |
| Enterprise · `enterprise` | Tenant isolation, corporate sign-in, audit export and backups | Test cross-tenant denial, revocation, audit delivery and restoration on a separate system |

`LEVARA_PROFILE` sets deployment requirements. `-profile` selects initial services. Local semantic search requires `standalone-embed` with `EMBEDDING_ENDPOINT`, `EMBEDDING_MODEL` and the correct `-dim`. `LEVARA_MCP_TOOLSET` selects the assistant's tools.

`LEVARA_PROFILE_STRICT=1` checks startup configuration. Test real sign-in and recovery separately. Keep independent backups even with sync enabled.

[Diagrams and example results, RU](operating-modes.ru.md) · [Profiles](../operations/profile-presets.md) · [Identity, RU](../enterprise/enterprise-identity.md) · [Audit, RU](../enterprise/enterprise-storage-audit.md) · [Recovery](../operations/deployment.md#backup-and-recovery)

_Checked against v3 on 12 December 2026. Your server configuration and interface may differ._
