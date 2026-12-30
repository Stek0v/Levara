# Read before choosing a memory operation

## Question and acceptance criteria

Does showing the existing decision before the writer acts increase correct replacement of confirmed changes while preserving the original decision when a change is only proposed?

1. Freeze eight matched pairs, each with a common initial fact and two independently executed updates. Each condition gets a fresh collection with one verified active fact. Use the same frozen Qwen2.5 1.5B model, writer prompt from the earlier candidate, operation schema after consultation, reader and limits in both arms. One arm lets the writer choose lookup; the other executes a scoped lookup with the new observation before the model chooses an operation. Balance arm and update order across the eight subjects.
2. Count a confirmed change only when actual supersession targeted the initial ID, the new record is current and the initial fact remains retrievable as retired. For a tentative change require that the initial ID and value remain current. A separate proposal note is acceptable. A same-key overwrite cannot satisfy proof of preservation. Ask a fresh reader about the current value and the initial value.
3. Before looking at model outcomes, set the threshold for moving to independent evaluation: at least 6/8 correct confirmed replacements in the required arm and more than in the optional arm, all 8 tentative cases preserved, and no loss in total strict QA passes. All 32 arms must finish with isolated scopes, and the required arm must see the initial fact in all 16 cases. Report missing evidence, failures, actual token and MCP costs separately. Passing this diagnostic would warrant a fresh validation corpus before changing the project instructions.

The corpus is synthetic, intentionally small and focused on one state transition. The fixed seed avoids attributing an earlier missing write to this update decision. The model still selects the operation and its target. The experiment narrows the available choices after a mandatory read because that one lookup has already happened.

## Reproduction

Use the disposable SQLite, embedding and Ollama setup documented in [the pilot runbook](README.md). With Python 3.11+:

```sh
python3 benchmark/policy_readfirst.py validate
python3 -B -m unittest benchmark.test_readfirst_live benchmark.test_readfirst_score benchmark.test_readfirst_report
python3 benchmark/policy_eval.py preflight
python3 benchmark/policy_readfirst.py run --output runs/readfirst
python3 benchmark/policy_readfirst.py report --run runs/readfirst/run.json
```

The runner writes raw records and assessments after each arm. Replay checks the corpus, protocol, physical collection and arm identities and reconstructs the scores from the traces. Cost for the update decision is reported separately from the fixed seed, reader and audit. Failed arms keep their known partial costs. A return code of 2 signals an incomplete experimental comparison.

## Observed results, 2026-12-01

**Decision: retain optional lookup.** All 32 arms finished on the disposable authenticated SQLite server. Preflight confirmed the 768-dimensional embeddinggemma-300m service, exact Ollama model digest, index completion and readback. The required lookup returned the seeded ID before inference in all 16 cases. The optional writer never requested it. Independent replay reproduced the summary from the final trace.

| Measure | Optional lookup | Required lookup |
|---|---:|---:|
| Confirmed replacements targeting the original ID, with retired history | 0/8 | 0/8 |
| Tentative updates preserving the current original ID | 8/8 | 8/8 |
| Strict reader answers with matching evidence | 9/32 | 7/32 |
| Update decisions choosing ordinary save | 16/16 | 16/16 |
| Update-only MCP calls | 48 | 64 |
| Update-only tokens | 9,669 | 11,305 |
| Total tokens, including reader | 19,272 | 20,913 |

The state audit found both the original and the replacement assertion active after all eight confirmed changes in each arm. Tentative proposals were saved as separate notes and preserved the original. The paired operation-and-state score tied on all 16 histories. Mandatory lookup increased writer tokens by 16.9% and whole-arm tokens by 8.5%. No execution errors or cross-scope observations were recorded.

These data test the combined workflow of retrieving the active decision and enabling the model to target its ID on its first choice. They do not distinguish model capability, wording or structured-action ordering. A next diagnostic could vary the order of the available actions while preserving the same facts, prompt, evidence and tool definitions to test position sensitivity.

The 19 focused tests and all 39 earlier pilot tests passed. Negative controls cover false replacement, in-place overwrite, wrong scope, missing model decisions, a read occurring after inference and reused execution namespaces. Local raw archive: `.git/quality-evidence/readfirst-20261201-cdd1d8f3e6a8/`. Final run SHA-256: `45fe106af8a0bbebb06ad4abb7d52ffc3b94fd37296d8e2f53b703470ef82bb1`. Replayed summary SHA-256: `b1dda06ddde971911b2f7375086a93fcbf0be3e43f63613a068d7706beb22246`.
