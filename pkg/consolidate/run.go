package consolidate

import (
	"context"
	"errors"
	"fmt"

	"github.com/stek0v/levara/pkg/memoryhall"
)

// Store loads candidate records and applies/reverts consolidation actions.
type Store interface {
	Candidates(ctx context.Context, collection, room, hall string) ([]MemoryRecord, error)
	Apply(ctx context.Context, runID string, actions []Action) error
}

// NeighborSource builds the similarity-edge set for the candidates.
type NeighborSource interface {
	Edges(ctx context.Context, recs []MemoryRecord, cfg Config) ([]SimEdge, error)
}

// Params bundles the inputs for one consolidation run.
type Params struct {
	Store      Store
	Neighbors  NeighborSource
	Summarizer Summarizer
	Cfg        Config
	Collection string
	Room       string
	Hall       string
	RunID      string
	DryRun     bool
	// Gate is the optional semantic fact gate (e.g. the FRIDA-Decisions
	// sidecar). Nil = gate off (plain cosine/threshold behaviour).
	Gate FactGate
	// GateThreshold is the minimum Supersedes probability for an action to
	// stand. <= 0 selects DefaultGateThreshold.
	GateThreshold float64
}

// FactGate is an optional semantic duplicate-checker consulted before a
// planned action is accepted: a mechanical merge must semantically supersede
// each of its sources, and an LLM abstraction's synthesis must supersede each
// source it would retire. A mechanical merge can proceed during an outage.
// An abstraction requires a score for every source.
type FactGate interface {
	// Supersedes reports P(newRec is an updated version of oldRec): the same
	// fact with newer details, not a different fact.
	Supersedes(ctx context.Context, oldRec, newRec MemoryRecord) (float64, error)
}

// ErrProviderDenied aborts the run when an authorization check fails.
var ErrProviderDenied = errors.New("consolidation provider access denied")

// DefaultGateThreshold is calibrated for the supersession prompt.
const DefaultGateThreshold = 0.05

// Skip records a cluster that was found but not acted on, with the reason
// (coverage-guard rejection or oversized cluster) for operator visibility.
type Skip struct {
	SourceIDs []string
	Reason    string
}

// Result reports what a run planned (and, when not dry, applied).
type Result struct {
	Candidates int
	Clusters   int
	Actions    []Action
	Densities  []float64 // char-retention ratio per Action, aligned with Actions
	Skipped    int       // == len(Skips); kept for backward-compatible summaries
	Skips      []Skip    // per-cluster skip reasons
	LLMCalls   int       // Summarizer (LLM) calls attempted this run; lets a multi-collection sweep enforce a budget across runs
	// Fact-gate counters (all zero when Params.Gate is nil). GateErrors
	// counts actions where at least one source could not be scored.
	GateChecked  int
	GateRejected int
	GateErrors   int
}

// actionCharDensity is survivor chars / total source chars for one action — the
// compression ratio that flags over-aggressive consolidation. For a merge the
// survivor is the kept record and the total spans every cluster member; for an
// abstraction the survivor is the synthesized text and the total spans the
// superseded sources. Returns 0 (not NaN) when the sources carry no characters.
func actionCharDensity(a Action, byID map[string]MemoryRecord) float64 {
	var survivorChars int
	ids := a.SourceIDs
	switch a.Kind {
	case ActionMerge:
		survivorChars = len(byID[a.SurvivorID].Value)
		ids = append([]string{a.SurvivorID}, a.SourceIDs...)
	case ActionAbstract:
		survivorChars = len(a.NewValue)
	}
	total := 0
	for _, id := range ids {
		total += len(byID[id].Value)
	}
	if total == 0 {
		return 0
	}
	return float64(survivorChars) / float64(total)
}

// Run executes the full pipeline: load → edges → cluster → plan → (fill LLM) → apply.
func Run(ctx context.Context, p Params) (Result, error) {
	recs, err := p.Store.Candidates(ctx, p.Collection, p.Room, p.Hall)
	if err != nil {
		return Result{}, err
	}
	byID := make(map[string]MemoryRecord, len(recs))
	for _, r := range recs {
		byID[r.ID] = r
	}

	edges, err := p.Neighbors.Edges(ctx, recs, p.Cfg)
	if err != nil {
		return Result{}, err
	}
	filtered := make([]SimEdge, 0, len(edges))
	for _, edge := range edges {
		a, hasA := byID[edge.A]
		b, hasB := byID[edge.B]
		if hasA && hasB && sameClassification(a, b) {
			filtered = append(filtered, edge)
		}
	}
	clusters := ClusterComponents(filtered, p.Cfg.TauLow)
	actions := Plan(byID, clusters, p.Cfg)

	res := Result{Candidates: len(recs), Clusters: len(clusters)}
	var final []Action

	for _, a := range actions {
		if a.Kind == ActionAbstract {
			if !memoryhall.IsValidHall(a.Hall) {
				res.Skips = append(res.Skips, Skip{SourceIDs: a.SourceIDs, Reason: fmt.Sprintf("invalid hall for abstraction: %q", a.Hall)})
				continue
			}
			// Oversized clusters always overflow the LLM token budget and
			// degrade into truncation-induced guard failures — skip them up
			// front, before spending an LLM call, with an explicit reason.
			if p.Cfg.MaxAbstractSize > 0 && len(a.SourceIDs) > p.Cfg.MaxAbstractSize {
				res.Skips = append(res.Skips, Skip{
					SourceIDs: a.SourceIDs,
					Reason: fmt.Sprintf("cluster too large for abstraction (%d > %d)",
						len(a.SourceIDs), p.Cfg.MaxAbstractSize),
				})
				continue
			}
			// Per-run LLM budget: once the cap is hit, skip the remaining
			// abstract clusters rather than fan out unbounded DeepSeek cost on
			// a large collection (findings P3.3). Semantics:
			//   - Scope is per Run() = per collection, not per janitor sweep.
			//   - Counts ATTEMPTS, not successes: res.LLMCalls++ precedes the call,
			//     so a coverage-guard rejection still consumes budget (the
			//     DeepSeek request was already made). This keeps the cap a true
			//     ceiling on outbound calls; counting only successes would let a
			//     reject-heavy collection exceed it.
			//   - Under exhaustion the surviving subset is order-dependent
			//     (arbitrary), but self-heals across applied reruns: successful
			//     abstractions supersede their sources, which then drop out of
			//     Candidates, so the next run reaches the previously-skipped
			//     clusters. dry_run previews do not progress (nothing applied).
			//     Exhaustion is observable via the llm_budget skip metric.
			if p.Cfg.MaxLLMCalls > 0 && res.LLMCalls >= p.Cfg.MaxLLMCalls {
				res.Skips = append(res.Skips, Skip{
					SourceIDs: a.SourceIDs,
					Reason:    fmt.Sprintf("LLM call budget exhausted (%d calls)", p.Cfg.MaxLLMCalls),
				})
				continue
			}
			sources := make([]string, 0, len(a.SourceIDs))
			for _, id := range a.SourceIDs {
				sources = append(sources, byID[id].Value)
			}
			res.LLMCalls++
			var val string
			var err error
			if p.Gate == nil {
				val, err = AbstractValue(ctx, p.Summarizer, sources)
			} else {
				attempts := MaxRepairAttempts
				if p.Cfg.MaxLLMCalls > 0 {
					attempts = min(attempts, p.Cfg.MaxLLMCalls-res.LLMCalls)
				}
				val, err = repairSummary(ctx, p.Summarizer, sources, attempts, &res.LLMCalls)
			}
			if err != nil {
				if ctx.Err() != nil {
					return res, ctx.Err()
				}
				if errors.Is(err, ErrProviderDenied) {
					return res, err
				}
				res.Skips = append(res.Skips, Skip{SourceIDs: a.SourceIDs, Reason: err.Error()})
				continue
			}
			a.NewValue = val
		}
		if p.Gate != nil {
			res.GateChecked++
			reason, unavailable, err := gateAction(ctx, p.Gate, p.GateThreshold, a, byID)
			if err != nil {
				return res, err
			}
			if unavailable {
				res.GateErrors++
				if a.Kind == ActionAbstract && reason == "" {
					res.Skips = append(res.Skips, Skip{SourceIDs: a.SourceIDs, Reason: "decision gate unavailable for synthesis"})
					continue
				}
			}
			if reason != "" {
				res.GateRejected++
				res.Skips = append(res.Skips, Skip{SourceIDs: a.SourceIDs, Reason: reason})
				continue
			}
		}
		final = append(final, a)
		res.Densities = append(res.Densities, actionCharDensity(a, byID))
	}
	res.Actions = final
	res.Skipped = len(res.Skips)

	if !p.DryRun && len(final) > 0 {
		if err := p.Store.Apply(ctx, p.RunID, final); err != nil {
			return res, err
		}
	}
	return res, nil
}

// Report outages independently from low scores. A veto
// from any source is final, even when a different pair could not be scored.
func gateAction(ctx context.Context, g FactGate, threshold float64, a Action, byID map[string]MemoryRecord) (string, bool, error) {
	if threshold <= 0 {
		threshold = DefaultGateThreshold
	}
	next := byID[a.SurvivorID]
	label := "survivor"
	if a.Kind == ActionAbstract {
		next = MemoryRecord{Value: a.NewValue}
		label = "synthesis"
	}
	unavailable := false
	for _, src := range a.SourceIDs {
		if err := ctx.Err(); err != nil {
			return "", unavailable, err
		}
		score, err := g.Supersedes(ctx, byID[src], next)
		if ctx.Err() != nil {
			return "", unavailable, ctx.Err()
		}
		if errors.Is(err, ErrProviderDenied) {
			return "", unavailable, err
		}
		if err != nil {
			unavailable = true
			continue
		}
		if score < threshold {
			return fmt.Sprintf("decision gate: %s does not supersede %s (p=%.2f < %.2f)", label, src, score, threshold), unavailable, nil
		}
	}
	return "", unavailable, nil
}
