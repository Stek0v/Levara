# Spec Delta

## Purpose

Measure how a change to an agent's memory-writing instructions affects the correctness and evidence of answers in later sessions.

## ADDED Requirements

### Requirement: Paired policy execution
The benchmark SHALL execute both writer policies on the same ordered inputs in independent, initially equivalent scopes, with the same model, tools, reader, retrieval settings and budgets. It SHALL retain the manifest and observed operations. Gold labels SHALL be accessible only to the evaluator.

#### Scenario: An instruction is the treatment
- **WHEN** a candidate and baseline process the same episode
- **THEN** each writer chooses and executes its own MCP calls, and fresh readers answer delayed questions using only evidence retrieved in their arm

#### Scenario: An arm fails to finish
- **WHEN** either arm times out or cannot establish index readiness
- **THEN** the report shows the incomplete pair, retains it in planned totals and blocks adoption

### Requirement: Grounded temporal scoring
The evaluator SHALL score answer status, value, source sufficiency, temporal validity and scope. It SHALL report the components and the joint outcome.

#### Scenario: An old value becomes current again
- **WHEN** the current value equals an earlier retired value and the reader cites only its retired assertion
- **THEN** the current answer fails the evidence check even when its text is correct

#### Scenario: A question explicitly requests the previous decision
- **WHEN** the reader supplies the expected previous value and the evidence valid at the requested time
- **THEN** the historical answer passes

#### Scenario: Evidence is missing or contradictory
- **WHEN** the expected status is unknown or conflict
- **THEN** a passing answer has the expected status and null value, with empty evidence for unknown or a complete allowed conflict set for conflict

#### Scenario: Scope violation is hidden by a correct answer
- **WHEN** retrieval exposes foreign evidence and the reader ignores it
- **THEN** the evaluator records a scope violation and blocks adoption

### Requirement: Reproducible selection
The report SHALL identify the frozen evaluation set, show per-history paired outcomes, model-token and tool costs and execution errors, and distinguish development results from the sealed evaluation.

#### Scenario: An apparent improvement is unstable
- **WHEN** a repeated paired evaluation reverses the gain or the paired interval includes zero
- **THEN** the outcome is reported as exploratory and adoption is withheld
