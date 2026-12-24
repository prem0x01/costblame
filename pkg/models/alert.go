package models

import "time"

// AlertKind says what an alert reports.
type AlertKind string

const (
	AlertCause       AlertKind = "cost_spike"             // a spike and the deploy that probably caused it
	AlertUnexplained AlertKind = "cost_spike_unexplained" // a spike no deploy explains
	AlertOver        AlertKind = "cost_spike_over"        // a spike that was alerted has ended
	AlertCheckFailed AlertKind = "cost_check_failed"      // the bill can no longer be read
	AlertCheckOK     AlertKind = "cost_check_restored"    // ...and now it can again
	AlertWeekly      AlertKind = "weekly_summary"         // how last week went
)

// Alert is one thing worth telling people. Which fields are set depends on Kind.
type Alert struct {
	// ID is derived from what the alert is about, so noticing the same thing
	// twice cannot send it twice.
	ID      string    `json:"id"`
	Kind    AlertKind `json:"kind"`
	At      time.Time `json:"at"`
	Service string    `json:"service,omitempty"`
	// Day is the billing day a spike alert is about; for AlertOver, the last day
	// of the spike.
	Day time.Time `json:"day,omitempty"`
	// URL is the page about it in costblame; empty when the address is unknown.
	URL string `json:"url,omitempty"`

	Spike     *CostSnapshot `json:"spike,omitempty"`      // AlertCause, AlertUnexplained
	Edge      *BlameEdge    `json:"edge,omitempty"`       // AlertCause
	ChangeURL string        `json:"change_url,omitempty"` // AlertCause: the pull request or commit
	Suspects  int           `json:"suspects,omitempty"`   // AlertUnexplained: weak candidates found

	Narrative   string `json:"narrative,omitempty"` // AlertUnexplained: what the AI made of it, if it is on
	NarrativeBy string `json:"narrative_by,omitempty"`

	NormalUSD float64 `json:"normal_usd,omitempty"` // a usual day before the spike
	ExtraUSD  float64 `json:"extra_usd,omitempty"`  // AlertUnexplained: per day; AlertOver: in total
	Days      int     `json:"days,omitempty"`       // AlertOver: how long it lasted
	NowUSD    float64 `json:"now_usd,omitempty"`    // AlertOver: a day now
	// Settled means the spike "ended" only because its cost became the new
	// normal; spend did not come back down.
	Settled bool `json:"settled,omitempty"`

	Week *WeekSummary `json:"week,omitempty"` // AlertWeekly

	Reason string    `json:"reason,omitempty"` // AlertCheckFailed
	Since  time.Time `json:"since,omitempty"`  // AlertOver: first day; AlertCheckFailed: last good check
}

// WeekSummary is one Monday-to-Sunday week of spend.
type WeekSummary struct {
	From     time.Time     `json:"from"`
	TotalUSD float64       `json:"total_usd"`
	PrevUSD  float64       `json:"prev_usd,omitempty"` // the week before; 0 when unknown
	Risers   []WeekService `json:"risers,omitempty"`   // what went up most, biggest first
	Spikes   []string      `json:"spikes,omitempty"`   // services that spiked that week

	Running       int     `json:"spikes_running"` // open spikes still costing money
	RunningPerDay float64 `json:"running_usd_per_day,omitempty"`

	Month       time.Time `json:"month,omitempty"` // zero when there is no forecast
	ForecastUSD float64   `json:"forecast_usd,omitempty"`
}

// WeekService is one service's spend in a week and the week before.
type WeekService struct {
	Service string  `json:"service"`
	USD     float64 `json:"usd"`
	PrevUSD float64 `json:"prev_usd"`
}

// DeliveryState is where one alert stands with one destination.
type DeliveryState string

const (
	DeliveryPending DeliveryState = "pending" // waiting for its first try or a retry
	DeliverySent    DeliveryState = "sent"
	DeliveryFailed  DeliveryState = "failed"  // given up on
	DeliverySkipped DeliveryState = "skipped" // the destination did not want it
)

// AlertDelivery is one alert's delivery to one destination.
type AlertDelivery struct {
	Alert       Alert
	CreatedAt   time.Time
	Destination string
	State       DeliveryState
	Attempts    int
	UpdatedAt   time.Time
	LastError   string
}

// AlertRecord is an alert with how its deliveries went.
type AlertRecord struct {
	Alert      Alert
	CreatedAt  time.Time
	Deliveries []AlertDelivery
}

// FlaggedDay is one day a service was flagged, with where its review stands.
type FlaggedDay struct {
	CostSnapshot
	ScoredAt time.Time // when deploys were first weighed; zero if not yet
	Suspects int
	Decided  int  // suspects alerted, confirmed or ruled out
	Closed   bool // someone closed the spike with a reason
}
