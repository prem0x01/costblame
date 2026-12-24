package models

import (
	"time"

	"github.com/google/uuid"
)

// ClosureReason is why a spike was closed without blaming a deploy.
type ClosureReason string

const (
	ClosedPlanned ClosureReason = "planned"
	ClosedUsage   ClosureReason = "usage"
	ClosedManual  ClosureReason = "manual"
	ClosedOther   ClosureReason = "other"
	// ClosedPast is costblame's own: the spike had ended before it first looked.
	ClosedPast ClosureReason = "past"
)

// ClosureReasons lists the reasons people can give, in the order they are offered.
var ClosureReasons = []ClosureReason{ClosedPlanned, ClosedUsage, ClosedManual, ClosedOther}

// Label is the reason in words; empty for a reason that doesn't exist.
func (r ClosureReason) Label() string {
	switch r {
	case ClosedPlanned:
		return "Planned or expected"
	case ClosedUsage:
		return "More traffic or usage"
	case ClosedManual:
		return "Changed by hand in AWS"
	case ClosedOther:
		return "Something else"
	case ClosedPast:
		return "Over before costblame saw it"
	}
	return ""
}

// Closure records that someone closed a spike.
type Closure struct {
	SnapshotID uuid.UUID     `json:"-"`
	Reason     ClosureReason `json:"reason"`
	Note       string        `json:"note,omitempty"`
	By         string        `json:"by"`
	At         time.Time     `json:"at"`
}
