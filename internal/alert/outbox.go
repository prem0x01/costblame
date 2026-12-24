// Package alert decides when something is worth telling people and makes sure
// each destination hears about it once.
package alert

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/notify"
	"github.com/prem0x01/costblame/pkg/models"
)

const (
	sendTimeout = 30 * time.Second
	firstRetry  = time.Minute
	maxRetry    = time.Hour
	giveUpAfter = 48 * time.Hour // older news than this is not worth delivering

	// The same deploy can be a candidate for each day of a spike it started: up
	// to three days back, for a period one day long.
	repeatWindow = 5 * 24 * time.Hour
)

// Store is what alerts are kept in.
type Store interface {
	QueueAlert(ctx context.Context, a models.Alert, destinations []string, now time.Time) (bool, error)
	AlertsSince(ctx context.Context, since time.Time) ([]models.Alert, error)
	DueDeliveries(ctx context.Context, now time.Time) ([]models.AlertDelivery, error)
	UpdateDelivery(ctx context.Context, d models.AlertDelivery, next time.Time) error
	RetryDeliveriesNow(ctx context.Context, now time.Time) error
	FlaggedDays(ctx context.Context, since time.Time) ([]models.FlaggedDay, error)
	LatestCostDay(ctx context.Context) (day, readAt time.Time, ok bool, err error)
	SpendSince(ctx context.Context, from time.Time) ([]models.ServiceDay, error)
	CostDetails(ctx context.Context, snapshotID uuid.UUID) (models.CostDetails, error)
	CostSnapshotsByService(ctx context.Context, service string, from, to time.Time) ([]models.CostSnapshot, error)
}

// Outbox stores alerts and delivers them to every destination configured when
// they were raised. Each destination is tried, retried and given up on by
// itself, so one that is down neither delays the others nor makes them repeat.
type Outbox struct {
	store Store
	now   func() time.Time
	kick  chan struct{}

	flushMu sync.Mutex // one delivery round at a time

	mu      sync.RWMutex
	dests   []notify.Notifier
	baseURL string
}

// NewOutbox returns an Outbox with no destinations.
func NewOutbox(store Store) *Outbox {
	return &Outbox{store: store, now: time.Now, kick: make(chan struct{}, 1)}
}

// Configure replaces the destinations and the address used for links back to
// costblame. Alerts still waiting are tried again at once, since a failing
// destination has often just been fixed.
func (o *Outbox) Configure(ctx context.Context, dests []notify.Notifier, baseURL string) {
	o.mu.Lock()
	o.dests, o.baseURL = dests, baseURL
	o.mu.Unlock()
	if err := o.store.RetryDeliveriesNow(ctx, o.now()); err != nil {
		slog.Error("alerts: rescheduling", "err", err)
	}
	o.wake()
}

func (o *Outbox) wake() {
	select {
	case o.kick <- struct{}{}:
	default:
	}
}

func (o *Outbox) names() []string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	var out []string
	for _, d := range o.dests {
		out = append(out, d.Name())
	}
	return out
}

func (o *Outbox) destination(name string) notify.Notifier {
	o.mu.RLock()
	defer o.mu.RUnlock()
	for _, d := range o.dests {
		if d.Name() == name {
			return d
		}
	}
	return nil
}

// Queue stores an alert for delivery. Queueing the same alert again does
// nothing, and so does queueing one while there is nowhere to send it.
func (o *Outbox) Queue(ctx context.Context, a models.Alert) error {
	names := o.names()
	if len(names) == 0 {
		return nil
	}
	o.mu.RLock()
	if o.baseURL != "" {
		a.URL = o.baseURL + a.URL
	} else {
		a.URL = "" // a path alone is no use in a message
	}
	o.mu.RUnlock()
	if a.Spike != nil && a.Spike.Parts == nil {
		if d, err := o.store.CostDetails(ctx, a.Spike.ID); err != nil {
			slog.Warn("alerts: reading what rose", "err", err)
		} else if len(d.Parts) > 0 {
			spike := *a.Spike
			spike.Parts = d.Parts
			a.Spike = &spike
		}
	}
	added, err := o.store.QueueAlert(ctx, a, names, o.now())
	if err != nil {
		return fmt.Errorf("queueing alert: %w", err)
	}
	if added {
		slog.Info("alert raised", "kind", a.Kind, "service", a.Service, "to", names)
		o.wake()
	}
	return nil
}

// Send implements correlate.Notifier: it raises the alert that names a spike's
// likely cause. Each day of a long spike is judged by itself, so a deploy
// already named for this spike is not announced again.
func (o *Outbox) Send(ctx context.Context, g models.BlameGraph) error {
	if g.TopBlame == nil || len(o.names()) == 0 {
		return nil
	}
	spike, edge := g.Anomaly, *g.TopBlame
	sent, err := o.store.AlertsSince(ctx, o.now().Add(-lookback))
	if err != nil {
		return fmt.Errorf("reading earlier alerts: %w", err)
	}
	if alreadyNamed(sent, spike, edge) {
		slog.Info("alert not repeated: this deploy was already named for this spike", "service", spike.Service)
		return nil
	}
	a := models.Alert{
		ID: "cause:" + edge.ID.String(), Kind: models.AlertCause, At: o.now().UTC(),
		Service: spike.Service, Day: spike.PeriodStart.UTC(), URL: "/anomalies/" + spike.ID.String(), Spike: &spike,
	}
	if edge.DeployEvent != nil {
		a.ChangeURL = edge.DeployEvent.ChangeURL() // needs the raw payload, which is not stored with the alert
	}
	edge.CostSnapshot = nil // the same as Spike
	a.Edge = &edge
	return o.Queue(ctx, a)
}

func alreadyNamed(sent []models.Alert, spike models.CostSnapshot, edge models.BlameEdge) bool {
	named := false
	for _, a := range sent { // oldest first
		if a.Service != spike.Service || !a.Day.Before(spike.PeriodStart) || a.Day.Before(spike.PeriodStart.Add(-repeatWindow)) {
			continue
		}
		switch a.Kind {
		case models.AlertCause:
			named = named || a.Edge != nil && a.Edge.DeployEventID == edge.DeployEventID
		case models.AlertOver:
			named = false // that spike ended, so this is another one
		}
	}
	return named
}

// Flush tries every delivery that is due.
func (o *Outbox) Flush(ctx context.Context) {
	o.flushMu.Lock()
	defer o.flushMu.Unlock()
	due, err := o.store.DueDeliveries(ctx, o.now())
	if err != nil {
		slog.Error("alerts: reading what is due", "err", err)
		return
	}
	down := map[string]bool{} // failed this round: don't wait for its timeout again
	for _, d := range due {
		if ctx.Err() != nil || down[d.Destination] {
			continue
		}
		next := o.now()
		if dest := o.destination(d.Destination); dest == nil {
			d.State, d.LastError = models.DeliverySkipped, "turned off before this was sent"
		} else {
			sctx, cancel := context.WithTimeout(ctx, sendTimeout)
			err := dest.Send(sctx, d.Alert)
			cancel()
			if err != nil && ctx.Err() != nil {
				return // shutting down: leave it for the next start
			}
			d.Attempts++
			d.State, d.LastError = models.DeliverySent, ""
			switch {
			case errors.Is(err, notify.ErrSkipped):
				d.State, d.LastError = models.DeliverySkipped, err.Error()
			case err != nil:
				down[d.Destination] = true
				d.State, d.LastError = models.DeliveryPending, clip(err.Error(), 300)
				next = next.Add(retryDelay(d.Attempts))
				if next.Sub(d.CreatedAt) > giveUpAfter {
					d.State = models.DeliveryFailed
				}
				slog.Warn("alert not delivered", "to", d.Destination, "kind", d.Alert.Kind, "attempt", d.Attempts, "gave_up", d.State == models.DeliveryFailed, "err", err)
			}
		}
		d.UpdatedAt = o.now()
		// Not the caller's ctx: a delivery that happened must be recorded, or it
		// is repeated after a restart.
		if err := o.store.UpdateDelivery(context.WithoutCancel(ctx), d, next); err != nil {
			slog.Error("alerts: recording a delivery; it may be sent again", "to", d.Destination, "err", err)
		}
	}
}

func retryDelay(attempts int) time.Duration {
	d := firstRetry
	for i := 1; i < attempts && d < maxRetry; i++ {
		d *= 2
	}
	return min(d, maxRetry)
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
