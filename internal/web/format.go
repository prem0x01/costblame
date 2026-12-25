package web

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/prem0x01/costblame/internal/correlate"
	"github.com/prem0x01/costblame/internal/spend"
	"github.com/prem0x01/costblame/pkg/models"
)

// Presentation helpers. The store speaks in edges, statuses and factor names;
// people speak in spikes, suspects and dollars. Everything that turns one into
// the other lives here, so every page says the same thing the same way.

// money formats dollars the way a bill reads: cents below $10, whole dollars
// with thousands separators above.
func money(f float64) string {
	sign := ""
	if f < 0 {
		sign, f = "-", -f
	}
	if f < 10 {
		return fmt.Sprintf("%s$%.2f", sign, f)
	}
	return sign + "$" + thousands(int64(math.Round(f)))
}

// signedMoney is money with an explicit + for increases.
func signedMoney(f float64) string {
	if f > 0 {
		return "+" + money(f)
	}
	return money(f)
}

// moneyShort compacts large amounts for headlines: $940, $7.5k, $1.2M.
func moneyShort(f float64) string {
	a := math.Abs(f)
	sign := ""
	if f < 0 {
		sign = "-"
	}
	switch {
	case a >= 1e6:
		return fmt.Sprintf("%s$%sM", sign, trimZero(fmt.Sprintf("%.1f", a/1e6)))
	case a >= 1e4:
		return fmt.Sprintf("%s$%.0fk", sign, a/1e3)
	case a >= 1e3:
		return fmt.Sprintf("%s$%sk", sign, trimZero(fmt.Sprintf("%.1f", a/1e3)))
	default:
		return sign + "$" + thousands(int64(math.Round(a)))
	}
}

func trimZero(s string) string { return strings.TrimSuffix(s, ".0") }

func thousands(n int64) string {
	s := fmt.Sprint(n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	pre := len(s) % 3
	if pre > 0 {
		b.WriteString(s[:pre])
	}
	for i := pre; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// per names one billing period: "/day" or "/hr".
func per(g models.Granularity) string {
	if g == models.GranularityHourly {
		return "/hr"
	}
	return "/day"
}

// monthly projects a period's extra spend over 30 days, if it continues.
func monthly(s models.CostSnapshot) float64 {
	if s.Granularity == models.GranularityHourly {
		return s.DeltaUSD * 24 * 30
	}
	return s.DeltaUSD * 30
}

// confidence buckets a score the same way the engine does: at or above the
// alert threshold is strong.
func confidence(score float64) string {
	switch {
	case score >= correlate.HighConfidenceThreshold:
		return "strong"
	case score >= 0.4:
		return "medium"
	default:
		return "weak"
	}
}

func confidenceLabel(score float64) string {
	switch confidence(score) {
	case "strong":
		return "Strong match"
	case "medium":
		return "Possible match"
	default:
		return "Weak match"
	}
}

// statusLabel names a suspect's status for people. The stored values (and the
// API) stay pending/resolved/confirmed/dismissed.
func statusLabel(s models.BlameStatus) string {
	switch s {
	case models.BlameStatusPending:
		return "Needs review"
	case models.BlameStatusResolved:
		return "Alerted"
	case models.BlameStatusConfirmed:
		return "Confirmed"
	case models.BlameStatusDismissed:
		return "Dismissed"
	}
	return string(s)
}

// stateLabel names a spike's state for people.
func stateLabel(s models.AnomalyState) string {
	switch s {
	case models.AnomalyStateUnblamed:
		return "No suspect"
	case models.AnomalyStateCandidates:
		return "Needs review"
	case models.AnomalyStateResolved:
		return "Alerted"
	case models.AnomalyStateConfirmed:
		return "Cause confirmed"
	case models.AnomalyStateDismissed:
		return "Dismissed"
	case models.AnomalyStateClosed:
		return "Closed"
	}
	return string(s)
}

// courseLabel says where a spike's cost stands.
func courseLabel(c spend.Course) string {
	switch c.State {
	case spend.New:
		return "Just started"
	case spend.Easing:
		return "Easing off"
	case spend.Over:
		return "Back down"
	}
	return "Still running"
}

// courseSentence says how a spike went on, on its own page.
func courseSentence(c spend.Course, state models.AnomalyState) string {
	known := state == models.AnomalyStateConfirmed
	switch c.State {
	case spend.New:
		return "There is no later day on the bill yet, so it's too early to say if it will last."
	case spend.Easing:
		return "The newest day is lower, but that day's bill may not be complete yet."
	case spend.Over:
		when := c.End.Format("Mon, Jan 2")
		if known {
			return "The cause is confirmed and the cost has been back down since " + when + "."
		}
		return "The cost has been back down since " + when + "."
	}
	if known {
		return "The cause is confirmed, but the cost hasn't come down yet."
	}
	return "The cost hasn't come down since."
}

// versus compares two totals: "12% more than", "about the same as".
func versus(now, before float64) string {
	p := math.Round((now - before) / before * 100)
	switch {
	case before <= 0 || p == 0:
		return "about the same as"
	case p > 0:
		return fmt.Sprintf("%.0f%% more than", p)
	}
	return fmt.Sprintf("%.0f%% less than", -p)
}

func days(n int) string {
	if n == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", n)
}

// factorLabel turns a scoring factor's name into what it measures.
func factorLabel(name string) string {
	switch name {
	case "temporal_proximity":
		return "Timing"
	case "service_match":
		return "Service touched"
	case "tag_match":
		return "Team & environment"
	case "historical_pattern":
		return "Track record"
	}
	return strings.ReplaceAll(name, "_", " ")
}

// deployTitle is the one-line name of a deploy: the PR title when there is
// one, else the commit. Never "PR #0".
func deployTitle(d *models.DeployEvent) string {
	if d == nil {
		return "Unknown deploy"
	}
	if t := strings.TrimSpace(d.PRTitle); t != "" {
		return t
	}
	if d.PRNumber > 0 {
		return fmt.Sprintf("Pull request #%d", d.PRNumber)
	}
	if d.CommitSHA != "" {
		return "Commit " + shortSHA(d.CommitSHA)
	}
	return "Deploy to " + firstNonEmptyStr(d.Repository, "unknown repository")
}

// deployRef is the short handle for a deploy: #847 or the short SHA.
func deployRef(d *models.DeployEvent) string {
	if d == nil {
		return "—"
	}
	if d.PRNumber > 0 {
		return fmt.Sprintf("#%d", d.PRNumber)
	}
	return shortSHA(d.CommitSHA)
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// lead says how long before the spike's period began a deploy landed:
// "6h before", "2d before", "during", or "after".
func lead(deploy, spikeStart time.Time) string {
	d := spikeStart.Sub(deploy)
	switch {
	case d < 0:
		return "during the spike"
	case d < time.Hour:
		return fmt.Sprintf("%dm before", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh before", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd before", int(d.Hours()/24))
	}
}

// ago is a relative time from now: "just now", "5m ago", "3h ago", "Dec 14".
func ago(t time.Time) string {
	return agoFrom(t, time.Now())
}

func agoFrom(t, now time.Time) string {
	if t.IsZero() {
		return "—"
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return t.UTC().Format("Jan 2")
	}
}

// day formats a billing period's start: "Dec 14" for daily data, with the hour
// for hourly data.
func day(t time.Time, g models.Granularity) string {
	if g == models.GranularityHourly {
		return t.UTC().Format("Jan 2, 15:00 UTC")
	}
	return t.UTC().Format("Mon, Jan 2")
}

// scoreWidth renders a 0..1 score as a CSS width percentage, clamped.
func scoreWidth(f float64) string {
	return fmt.Sprintf("%.0f%%", math.Max(0, math.Min(1, f))*100)
}

var (
	reHours     = regexp.MustCompile(`deploy ([0-9.]+)h before spike`)
	reExact     = regexp.MustCompile(`^exact service match: (.+?) = `)
	rePartial   = regexp.MustCompile(`^partial service match: (.+?) ~ `)
	reTags      = regexp.MustCompile(`^(\d+)/(\d+) tags matched`)
	rePriorBlam = regexp.MustCompile(`^(\d+) prior confirmed blame`)
)

// evidence rewrites a scoring factor's reason as a short phrase for a chip:
// "shipped 6h before", "changes lambda", "first time on this service". The
// full reason stays available as the chip's tooltip.
func evidence(f models.ConfidenceFactor) string {
	r := f.Reason
	switch f.Name {
	case "temporal_proximity":
		if m := reHours.FindStringSubmatch(r); m != nil {
			if h, err := strconv.ParseFloat(m[1], 64); err == nil {
				if h < 1 {
					return "shipped under an hour before"
				}
				return fmt.Sprintf("shipped %.0fh before", h)
			}
		}
		switch {
		case strings.Contains(r, "into the cost period"):
			return "shipped during the spike"
		case strings.Contains(r, "too old"):
			return "over 3 days before"
		case strings.Contains(r, "after cost period"):
			return "shipped after the spike"
		}
	case "service_match":
		if m := reExact.FindStringSubmatch(r); m != nil {
			return "changes " + m[1]
		}
		if m := rePartial.FindStringSubmatch(r); m != nil {
			return "may touch " + m[1]
		}
		if strings.HasPrefix(r, "no service match") {
			return "doesn't touch this service"
		}
	case "tag_match":
		if m := reTags.FindStringSubmatch(r); m != nil {
			return m[1] + " of " + m[2] + " tags match"
		}
	case "historical_pattern":
		if m := rePriorBlam.FindStringSubmatch(r); m != nil {
			switch m[1] {
			case "0":
				return "first time on this service"
			case "1":
				return "caused a spike here once before"
			default:
				return "caused spikes here " + m[1] + " times before"
			}
		}
	}
	return r
}

// pageTitle names a page for the browser tab.
func pageTitle(active string) string {
	switch active {
	case "anomalies":
		return "Spikes"
	case "services":
		return "Services"
	case "deploys":
		return "Deploys"
	case "setup":
		return "Setup"
	case "alerts":
		return "Alerts & AI"
	case "guide":
		return "Guide"
	case "users":
		return "Users"
	case "audit":
		return "Audit log"
	case "account":
		return "Your account"
	}
	return "Home"
}

// until is a duration for a sentence: "15 minutes", "6 hours".
func until(d time.Duration) string {
	n, unit := int(d.Round(time.Minute).Minutes()), "minute"
	if n >= 60 && n%60 == 0 {
		n, unit = n/60, "hour"
	}
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}
