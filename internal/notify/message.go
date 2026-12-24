package notify

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

// Message is an alert in words, for destinations to lay out. It is plain text
// that may contain anything a pull request title can: escape it for the format.
type Message struct {
	Title string
	Text  string
	Facts []Fact
	URL   string // the page about it in costblame; may be empty
}

// Fact is one labelled detail; URL is optional.
type Fact struct{ Label, Value, URL string }

// Describe words an alert.
func Describe(a models.Alert) Message {
	m := Message{URL: a.URL}
	fact := func(label, value string) { m.Facts = append(m.Facts, Fact{Label: label, Value: value}) }
	switch a.Kind {
	case models.AlertCause:
		m.Title = "Cost spike: " + a.Service
		if s := a.Spike; s != nil {
			if s.DeltaPct > 0 {
				m.Title += fmt.Sprintf(" (+%.0f%%)", s.DeltaPct)
			}
			m.Text = fmt.Sprintf("%s cost %s on %s, up from %s the day before.", a.Service, USD(s.AmountUSD), date(s.PeriodStart), USD(s.PrevAmountUSD))
			fact("Cost", fmt.Sprintf("%s on %s (was %s)", USD(s.AmountUSD), date(s.PeriodStart), USD(s.PrevAmountUSD)))
			rose(s, fact)
		}
		if e := a.Edge; e != nil {
			if e.Narrative != "" {
				m.Text = e.Narrative
			}
			if d := e.DeployEvent; d != nil {
				m.Facts = append(m.Facts, Fact{Label: "Likely cause", Value: change(d), URL: a.ChangeURL})
				if d.PRAuthor != "" {
					fact("Author", d.PRAuthor)
				}
			}
			fact("Confidence", fmt.Sprintf("%.0f%%", e.ConfidenceScore*100))
			if e.Narrative != "" && e.NarrativeBy != "" {
				fact("Explanation", aiNote)
			}
		}

	case models.AlertUnexplained:
		m.Title = fmt.Sprintf("Cost spike with no clear cause: %s is up %s a day", a.Service, USD(a.ExtraUSD))
		m.Text = "costblame found no deploy that explains it. It could be more traffic, a change made by hand in AWS, or an access key someone else is using."
		if a.Suspects == 1 {
			m.Text = "One deploy landed close enough to suspect, but it isn't a strong match, so someone should take a look."
		} else if a.Suspects > 1 {
			m.Text = fmt.Sprintf("%d deploys landed close enough to suspect, but none is a strong match, so someone should take a look.", a.Suspects)
		}
		if s := a.Spike; s != nil {
			fact("Cost", fmt.Sprintf("%s on %s", USD(s.AmountUSD), date(s.PeriodStart)))
			rose(s, fact)
		}
		fact("Usual day", USD(a.NormalUSD))
		fact("If it continues", USD(a.ExtraUSD*30)+" extra a month")
		if a.Narrative != "" {
			m.Text = a.Narrative
			if a.Suspects > 0 {
				fact("Possible deploys", fmt.Sprintf("%d, none a strong match", a.Suspects))
			}
			fact("Explanation", aiNote)
		}

	case models.AlertOver:
		if a.Settled {
			m.Title = a.Service + " has settled at a higher cost"
			m.Text = fmt.Sprintf("It now costs about %s a day, up from %s, and costblame treats that as normal from here on. If that isn't expected, the cause is still there.", USD(a.NowUSD), USD(a.NormalUSD))
		} else {
			m.Title = "Back to normal: " + a.Service
			m.Text = fmt.Sprintf("It costs about %s a day again.", USD(a.NowUSD))
		}
		when := date(a.Since)
		if a.Days > 1 {
			when += " to " + date(a.Day)
		}
		fact("Spike", fmt.Sprintf("%s (%s)", when, plural(a.Days, "day")))
		fact("Extra cost", USD(a.ExtraUSD))

	case models.AlertCheckFailed:
		m.Title = "costblame can't read your cloud bill"
		m.Text = "Until this is fixed, costblame can't see new cost spikes or warn you about them."
		fact("Reason", a.Reason)
		if !a.Since.IsZero() {
			fact("Last worked", a.Since.UTC().Format("Jan 2, 15:04 UTC"))
		}

	case models.AlertCheckOK:
		m.Title = "costblame can read your cloud bill again"
		m.Text = "Spikes are being watched for as before."
	}
	return m
}

const aiNote = "Written by AI. Check it before acting on it."

// rose names the part of the service that rose most.
func rose(s *models.CostSnapshot, fact func(label, value string)) {
	if len(s.Parts) == 0 {
		return
	}
	p := s.Parts[0]
	v := p.Label()
	if p.Region != "" {
		v += " in " + p.Region
	}
	fact("What rose most", fmt.Sprintf("%s, %s more than usual", v, USD(p.ExtraUSD())))
}

// change names a deploy for a person.
func change(d *models.DeployEvent) string {
	ref := "a deploy"
	switch {
	case d.PRNumber > 0:
		ref = fmt.Sprintf("PR #%d", d.PRNumber)
	case d.CommitSHA != "":
		ref = "Commit " + d.CommitSHA[:min(7, len(d.CommitSHA))]
	}
	if d.PRTitle != "" {
		ref += ": " + d.PRTitle
	}
	if d.Repository != "" {
		ref += " (" + d.Repository + ")"
	}
	return ref
}

func date(t time.Time) string { return t.UTC().Format("Jan 2") }

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// USD formats dollars, with cents only where they matter.
func USD(f float64) string {
	sign := ""
	if f < 0 {
		sign, f = "-", -f
	}
	if f < 100 {
		return fmt.Sprintf("%s$%.2f", sign, f)
	}
	s := strconv.FormatInt(int64(math.Round(f)), 10)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return sign + "$" + b.String()
}
