package live

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/prem0x01/costblame/internal/collect"
	"github.com/prem0x01/costblame/internal/narrative"
	"github.com/prem0x01/costblame/pkg/models"
)

const (
	detailWindow  = 14 * 24 * time.Hour // older spikes are not worth paying for
	detailsPerRun = 10                  // a bound on what one check can cost
	explainWait   = 45 * time.Second
)

// fillDetails looks up what rose inside each recent spike that has no breakdown
// yet. Failures only cost the breakdown; the next check tries again.
func (m *Manager) fillDetails(ctx context.Context, src collect.CostSource) {
	ds, ok := src.(collect.DetailSource)
	if !ok {
		return
	}
	m.detailMu.Lock()
	defer m.detailMu.Unlock()
	spikes, err := m.store.SpikesWithoutDetails(ctx, time.Now().Add(-detailWindow), detailsPerRun)
	if err != nil {
		slog.Error("spike details: reading spikes", "err", err)
		return
	}
	for _, sp := range spikes {
		if sp.Source != src.Name() {
			continue
		}
		dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		parts, err := ds.Details(dctx, sp.Service, sp.PeriodStart)
		cancel()
		if err != nil {
			slog.Warn("spike details: reading what rose", "service", sp.Service, "err", err)
			if ctx.Err() != nil {
				return
			}
			continue
		}
		if err := m.store.SaveCostDetails(ctx, sp, parts, time.Now()); err != nil {
			slog.Error("spike details: saving", "service", sp.Service, "err", err)
		}
	}
}

// withParts returns e with its spike's breakdown filled in, if there is one.
func (m *Manager) withParts(ctx context.Context, e models.BlameEdge) models.BlameEdge {
	if e.CostSnapshot == nil || e.CostSnapshot.Parts != nil {
		return e
	}
	d, err := m.store.CostDetails(ctx, e.CostSnapshot.ID)
	if err != nil {
		slog.Warn("spike details: reading", "err", err)
	}
	snap := *e.CostSnapshot
	snap.Parts = d.Parts
	e.CostSnapshot = &snap
	return e
}

// explainForAlert explains a spike that no deploy explains, if AI is on and there
// is a breakdown to go by. Otherwise it returns nothing, and the alert keeps its
// usual wording.
func (m *Manager) explainForAlert(ctx context.Context, spike models.CostSnapshot) models.Narrative {
	d, err := m.store.CostDetails(ctx, spike.ID)
	if err != nil || len(d.Parts) == 0 || d.Narrative.Text != "" {
		return d.Narrative
	}
	spike.Parts = d.Parts
	ctx, cancel := context.WithTimeout(ctx, explainWait)
	defer cancel()
	n, err := m.gen.Load().Ask(ctx, models.BlameEdge{CostSnapshot: &spike})
	if err != nil {
		if !errors.Is(err, narrative.ErrOff) {
			slog.Warn("AI explanation failed, using the usual wording", "service", spike.Service, "err", err)
		}
		return models.Narrative{}
	}
	if err := m.store.SetSpikeNarrative(ctx, spike.ID, n); err != nil {
		slog.Warn("saving an AI explanation", "err", err)
	}
	return n
}
