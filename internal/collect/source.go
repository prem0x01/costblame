// Package collect defines the interfaces that all cost and deploy event sources
// must implement. The correlation engine depends only on these interfaces,
// keeping it decoupled from any specific cloud provider or CI/CD system.
package collect

import (
	"context"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

// CostSource fetches cloud billing data for a time range.
// Implementations exist for AWS Cost Explorer and (planned) GCP Billing.
type CostSource interface {
	// Name returns the short identifier used in CostSnapshot.Source, e.g. "aws".
	Name() string

	// Collect returns all cost snapshots whose billing period overlaps [from, to].
	// Implementations must set IsAnomaly and AnomalyScore before returning.
	Collect(ctx context.Context, from, to time.Time) ([]models.CostSnapshot, error)
}

// HistorySource is a CostSource that can also hand over the baseline it read to
// judge the period. Keeping it costs nothing extra (the data was already
// fetched) and gives a new connection a trend to show straight away.
type HistorySource interface {
	CostSource

	// CollectWithHistory is Collect plus the spend before from, one snapshot per
	// service and day. Days from judgeFrom on are judged like the period itself;
	// earlier ones are never flagged.
	CollectWithHistory(ctx context.Context, from, to, judgeFrom time.Time) (current, history []models.CostSnapshot, err error)
}

// DetailSource is a CostSource that can say what made one service cost more on
// one day. It may cost a request, so it is only asked about spikes.
type DetailSource interface {
	CostSource

	// Details returns the parts of the service's cost that rose, biggest first.
	Details(ctx context.Context, service string, day time.Time) ([]models.CostPart, error)
}

// DeploySource provides a stream of deployment events.
// Implementations are either webhook receivers (push model) or API pollers (pull model).
type DeploySource interface {
	// Name returns the short identifier used in DeployEvent.Source, e.g. "github_actions".
	Name() string

	// Events returns a channel that emits DeployEvents as they arrive.
	// The channel is closed when ctx is cancelled.
	// Implementations that poll an API should do so on a ticker inside this method.
	Events(ctx context.Context) (<-chan models.DeployEvent, error)
}
