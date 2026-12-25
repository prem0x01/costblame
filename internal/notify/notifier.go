// Package notify defines what an alert destination is, and words the alerts.
package notify

import (
	"context"
	"errors"

	"github.com/prem0x01/costblame/pkg/models"
)

// Notifier delivers alerts to one destination (Slack, email, a webhook, …).
type Notifier interface {
	// Name identifies the destination in the delivery log. It must be stable.
	Name() string
	// Send delivers one alert. ErrSkipped means the destination does not want
	// this one; any other error is retried later.
	Send(ctx context.Context, a models.Alert) error
}

// ErrSkipped is returned for an alert below the destination's own threshold.
var ErrSkipped = errors.New("below this destination's minimum confidence")
