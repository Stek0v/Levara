package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stek0v/levara/pkg/consolidate"
)

type decisionTestDeps struct {
	*memoryCommitEvidenceDeps
	calls int
}

func (d *decisionTestDeps) ConsolidationGate() (consolidate.FactGate, float64) { return d, 0 }
func (d *decisionTestDeps) Supersedes(_ context.Context, _, _ consolidate.MemoryRecord) (float64, error) {
	d.calls++
	return 0.8, nil
}

func TestConsolidationGateRechecksSources(t *testing.T) {
	for _, suffix := range []string{"PROVIDER", "MODEL", "BASE_URL", "API_KEY"} {
		t.Setenv("CONSOLIDATION_LLM_"+suffix, "")
	}
	for _, pg := range []bool{false, true} {
		for _, change := range []string{"revoked", "changed", "cancelled"} {
			t.Run(fmt.Sprintf("pg=%v/%s", pg, change), func(t *testing.T) {
				base, parent := consolidationLifecycleFixture(t, pg)
				provider := &consolidationScopeSummarizer{}
				consolidationBase(base).llmProvider = provider
				deps := &decisionTestDeps{memoryCommitEvidenceDeps: base}
				ctx, cancel := context.WithCancel(parent)
				defer cancel()
				st := &sqlStore{deps: deps, collection: "levara"}
				recs, err := st.Candidates(ctx, "levara", "", "")
				if err != nil || len(recs) < 2 {
					t.Fatalf("candidates=%d err=%v", len(recs), err)
				}
				gate, _ := st.factGate()
				if _, err := gate.Supersedes(ctx, recs[0], recs[1]); err != nil {
					t.Fatal(err)
				}
				switch change {
				case "revoked":
					_, err = base.DB().Exec("UPDATE users SET is_active=FALSE WHERE id='owner-a'")
				case "changed":
					_, err = base.DB().Exec(base.Q("UPDATE memories SET value='edited' WHERE id=$1"), recs[0].ID)
				case "cancelled":
					cancel()
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err := gate.Supersedes(ctx, recs[0], recs[1]); !errors.Is(err, consolidate.ErrProviderDenied) || deps.calls != 1 {
					t.Fatalf("calls=%d err=%v", deps.calls, err)
				}
				sum := &llmSummarizer{deps: deps, store: st}
				if _, err := sum.SummarizeWithFeedback(ctx, []string{recs[0].Value}, "retry"); !errors.Is(err, consolidate.ErrProviderDenied) || len(provider.prompts) > 0 {
					t.Fatalf("unexpected provider call or error: %v", err)
				}
			})
		}
	}
}

func TestConsolidationProviderOverrideNoFallback(t *testing.T) {
	deps := &fakeDeps{llmProvider: &consolidationScopeSummarizer{}}
	t.Setenv("CONSOLIDATION_LLM_API_KEY", "")
	t.Setenv("CONSOLIDATION_LLM_BASE_URL", "")
	for _, name := range []string{"bad-provider", "anthropic", "ollama-native"} {
		t.Setenv("CONSOLIDATION_LLM_PROVIDER", name)
		if p, _, err := consolidationLLM(deps); p != nil || err == nil {
			t.Fatalf("accepted %s override", name)
		}
	}
	t.Setenv("CONSOLIDATION_LLM_BASE_URL", "http://localhost:11434")
	t.Setenv("CONSOLIDATION_LLM_MODEL", "small")
	t.Setenv("CONSOLIDATION_LLM_API_KEY", "fixture")
	for _, name := range []string{"", "anthropic", "claude"} {
		t.Setenv("CONSOLIDATION_LLM_PROVIDER", name)
		if p, _, err := consolidationLLM(deps); p != nil || err == nil {
			t.Fatalf("ignored endpoint for provider %q", name)
		}
	}
	t.Setenv("CONSOLIDATION_LLM_PROVIDER", "ollama-native")
	p, m, err := consolidationLLM(deps)
	if err != nil || p == nil || p.Name() != "ollama-native" || m != "small" {
		t.Fatalf("override model=%q err=%v", m, err)
	}
}

func TestLongHorizonConsolidationOptIn(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Setenv("LEVARA_LONG_HORIZON_CONSOLIDATION", fmt.Sprint(on))
		tools := ToolDescriptorsForMode("long-horizon")
		for _, name := range []string{"consolidate", "consolidation_status", "consolidation_revert"} {
			found := false
			for _, tool := range tools {
				if tool.Name == name {
					found = true
				}
			}
			if found != on || ToolAllowedForMode("long-horizon", name) != on || ToolAllowedForMode("core", name) {
				t.Fatalf("opt-in=%v tool=%q", on, name)
			}
		}
	}
}

func TestConsolidationGateInManualAndMaintenanceRuns(t *testing.T) {
	for _, pg := range []bool{false, true} {
		t.Run(fmt.Sprint(pg), func(t *testing.T) {
			d, ctx := consolidationLifecycleFixture(t, pg)
			// Equal bodies exercise a mechanical merge without a summarizer.
			if _, err := d.DB().Exec("UPDATE memories SET value='same fact' WHERE owner_id='owner-a'"); err != nil {
				t.Fatal(err)
			}
			base := consolidationBase(d)
			base.embedAvailable = true
			base.embedFn = func(context.Context, string) ([]float32, error) { return []float32{1, 0}, nil }
			base.searchFn = func(string, []float32, int) ([]SearchResult, error) {
				return []SearchResult{{ID: "a", Score: 0.99}, {ID: "b", Score: 0.99}}, nil
			}
			deps := &decisionTestDeps{memoryCommitEvidenceDeps: d}
			result := ToolConsolidate(ctx, deps, map[string]any{"collection": "levara", "dry_run": true})
			if result.IsError || deps.calls == 0 || !strings.Contains(result.Content[0].Text, "decision gate: checked=") || !strings.Contains(result.Content[0].Text, "llm_calls=0") {
				t.Fatalf("unexpected manual decision count %d or result %+v", deps.calls, result)
			}
			deps.calls = 0
			d.actor.TrustedLocal = true
			if err := NewConsolidationRunner(deps, 1).RunOnce(ctx); err != nil || deps.calls == 0 {
				t.Fatalf("maintenance calls=%d err=%v", deps.calls, err)
			}
		})
	}
}
