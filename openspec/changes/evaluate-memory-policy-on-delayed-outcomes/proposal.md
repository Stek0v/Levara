# Proposal

## Why

Levara can suggest changes to a project's memory instructions. An operator needs to know whether a fresh agent using the resulting memory answers a later project question correctly and can identify the evidence.

## What Changes

- Compare the current writer instruction with one candidate on paired multi-session histories. Start with confirmed replacements and tentative proposals.
- Collect a per-question outcome, evidence, tool usage and cost. Preserve failures and incomplete runs alongside successes.
- Provide an offline scorer, development examples and a separate, sealed evaluation set. An operator uses the report to decide whether to adopt the candidate.

## Capabilities

### New Capabilities

- `memory/policy-evaluation` measures the effect of writer instructions on delayed, grounded answers.

### Modified Capabilities

None.

## Impact

The pilot belongs in the benchmark suite and uses the existing public MCP tools on a disposable authenticated instance. Scope excludes production writes, model training, automated approval, public API changes and database migrations.
