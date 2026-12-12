package http

import (
	"context"

	"github.com/stek0v/levara/pkg/consolidate"
	"github.com/stek0v/levara/pkg/decisions"
)

// decisionsGate adapts the FRIDA-Decisions sidecar client to the
// consolidate.FactGate seam. Threshold selection is left at the engine's
// calibrated default (consolidate.DefaultGateThreshold).
type decisionsGate struct{ client *decisions.Client }

func (g decisionsGate) Supersedes(ctx context.Context, oldRec, newRec consolidate.MemoryRecord) (float64, error) {
	return g.client.Supersedes(ctx, oldRec.Value, newRec.Value)
}

// Clients use the shared HTTP transport with the timeout of this server.
func (h *mcpHandler) ConsolidationGate() (consolidate.FactGate, float64) {
	c := decisions.New(h.cfg.DecisionsEndpoint, h.cfg.DecisionsTimeoutMs)
	if c == nil {
		return nil, 0
	}
	return decisionsGate{client: c}, 0
}
