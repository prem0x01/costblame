package alert

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/notify"
	"github.com/prem0x01/costblame/internal/store/sqlite"
	"github.com/prem0x01/costblame/pkg/models"
)

type fakeDest struct {
	name string
	err  error
	got  []models.Alert
}

func (f *fakeDest) Name() string { return f.name }
func (f *fakeDest) Send(_ context.Context, a models.Alert) error {
	if f.err == nil {
		f.got = append(f.got, a)
	}
	return f.err
}
func (f *fakeDest) kinds() string {
	var k []string
	for _, a := range f.got {
		k = append(k, strings.TrimPrefix(string(a.Kind), "cost_"))
	}
	return strings.Join(k, " ")
}

const svc = "Amazon EC2"

// world is a bill that grows day by day. Day 0 is the first judged day; twenty
// ordinary days come before it.
type world struct {
	t      *testing.T
	store  *sqlite.Store
	out    *Outbox
	w      *Watcher
	dest   *fakeDest
	now    time.Time
	rules  Rules
	health Health
}

// day0 is far enough in the past for a whole spike, and inside the lookback from the
// real clock, which stamps scored_at.
var day0 = time.Now().UTC().Truncate(day).AddDate(0, 0, -30)

func newWorld(t *testing.T) *world {
	t.Helper()
	s, err := sqlite.New(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	x := &world{t: t, store: s, out: NewOutbox(s), dest: &fakeDest{name: "slack"},
		rules: Rules{Unexplained: true, MinExtraUSD: 25, Over: true, CheckFailed: true}}
	clock := func() time.Time { return x.now }
	x.out.now = clock
	x.w = NewWatcher(s, x.out, func() Rules { return x.rules }, func() Health { return x.health })
	x.w.now = clock
	x.now = day0
	x.out.Configure(context.Background(), []notify.Notifier{x.dest}, "https://cb.example.com")
	for i := -20; i < 0; i++ {
		x.bill(i, 100, false)
	}
	return x
}

func snapID(d int) uuid.UUID {
	return models.SnapshotID("aws", svc, day0.AddDate(0, 0, d), day0.AddDate(0, 0, d+1), models.GranularityDaily)
}

// bill records a day's cost for the service.
func (x *world) bill(d int, usd float64, flagged bool) models.CostSnapshot {
	x.t.Helper()
	start := day0.AddDate(0, 0, d)
	s := models.CostSnapshot{ID: snapID(d), CollectedAt: start.AddDate(0, 0, 1), PeriodStart: start, PeriodEnd: start.AddDate(0, 0, 1),
		Source: "aws", Service: svc, AmountUSD: usd, PrevAmountUSD: 100, DeltaUSD: usd - 100, DeltaPct: usd - 100, IsAnomaly: flagged, Granularity: models.GranularityDaily}
	x.must(x.store.SaveCostSnapshots(context.Background(), []models.CostSnapshot{s}))
	if flagged {
		x.must(x.store.MarkAnomalyScored(context.Background(), s.ID)) // stamped with the real clock
	}
	return s
}

func (x *world) must(err error) {
	x.t.Helper()
	if err != nil {
		x.t.Fatal(err)
	}
}

// check looks at things at a time long after the engine scored them.
func (x *world) check(after time.Duration) string {
	x.t.Helper()
	x.now = time.Now().Add(after)
	x.must(x.w.Check(context.Background()))
	x.out.Flush(context.Background())
	return x.dest.kinds()
}

// blame announces a deploy as the cause of day d's spike, as the engine would.
func (x *world) blame(s models.CostSnapshot, deploy uuid.UUID) {
	x.t.Helper()
	x.must(x.out.Send(context.Background(), models.BlameGraph{Anomaly: s, TopBlame: &models.BlameEdge{
		ID: models.BlameEdgeID(s.ID, deploy), CostSnapshotID: s.ID, DeployEventID: deploy, ConfidenceScore: 0.8, Status: models.BlameStatusResolved,
		DeployEvent: &models.DeployEvent{ID: deploy, PRNumber: 7}}}))
}

func TestWatcher_AnUnexplainedSpikeFromStartToEnd(t *testing.T) {
	x := newWorld(t)
	x.bill(0, 480, true)
	if got := x.check(5 * time.Minute); got != "" {
		t.Fatalf("too early: late deploys must get a chance first, got %q", got)
	}
	if got := x.check(time.Hour); got != "spike_unexplained" {
		t.Fatalf("got %q", got)
	}
	if a := x.dest.got[0]; a.ExtraUSD != 380 || a.NormalUSD != 100 || a.URL != "https://cb.example.com/anomalies/"+snapID(0).String() {
		t.Errorf("alert = %+v", a)
	}
	x.bill(1, 500, true) // day two of the same spike
	x.bill(2, 90, false) // one quiet day, perhaps just incomplete
	if got := x.check(2 * time.Hour); got != "spike_unexplained" {
		t.Fatalf("one spike, one alert, and no all-clear yet; got %q", got)
	}
	x.bill(3, 520, true) // it wasn't over
	x.bill(4, 104, false)
	if got := x.check(3 * time.Hour); got != "spike_unexplained" {
		t.Fatalf("still one alert; got %q", got)
	}
	x.bill(5, 30, false) // the newest day, half read
	if got := x.check(4 * time.Hour); got != "spike_unexplained spike_over" {
		t.Fatalf("got %q", got)
	}
	a := x.dest.got[1]
	if a.Days != 4 || a.ExtraUSD != 380+400+420 || a.NowUSD != 104 || a.Settled {
		t.Errorf("over = %d days, $%.0f extra, now $%.0f, settled %v; want 4, 1200, 104, false", a.Days, a.ExtraUSD, a.NowUSD, a.Settled)
	}
	x.bill(6, 100, false)
	x.check(5 * time.Hour)
	x.bill(7, 600, true) // a new spike is news again
	if got := x.check(6 * time.Hour); got != "spike_unexplained spike_over spike_unexplained" {
		t.Errorf("got %q", got)
	}
}

// What rose goes into the alert, and so does an explanation if there is one. No
// explanation never holds the alert back.
func TestWatcher_SaysWhatRose(t *testing.T) {
	for _, text := range []string{"NAT traffic rose.", ""} {
		x, asked := newWorld(t), 0
		x.w.Explain = func(_ context.Context, s models.CostSnapshot) models.Narrative {
			asked++
			return models.Narrative{Text: text}
		}
		snap := x.bill(0, 480, true)
		x.must(x.store.SaveCostDetails(context.Background(), snap, []models.CostPart{{Usage: "NatGateway-Bytes", USD: 390}}, x.now))
		x.check(time.Hour)
		x.check(time.Hour)
		if len(x.dest.got) != 1 || asked != 1 {
			t.Fatalf("%d alerts, explained %d times", len(x.dest.got), asked)
		}
		if a := x.dest.got[0]; a.Narrative != text || len(a.Spike.Parts) != 1 || a.Spike.Parts[0].USD != 390 {
			t.Errorf("alert = %+v, spike %+v", a, a.Spike)
		}
	}
}

func TestWatcher_SaysWhenTheCostNeverCameDown(t *testing.T) {
	x := newWorld(t)
	x.bill(0, 500, true)
	x.check(time.Hour)
	x.bill(1, 500, false) // no longer flagged: it became the baseline
	x.bill(2, 500, false)
	x.check(2 * time.Hour)
	x.check(3 * time.Hour)
	if got := x.dest.kinds(); got != "spike_unexplained spike_over" || !x.dest.got[1].Settled {
		t.Fatalf("%q; a cost that stayed high is not back to normal", got)
	}
	if a := x.dest.got[1]; a.Days != 3 || a.ExtraUSD != 1200 {
		t.Errorf("%d days, $%v so far", a.Days, a.ExtraUSD)
	}
	x.bill(3, 100, false) // the newest day alone proves nothing
	if x.check(4 * time.Hour); len(x.dest.got) != 2 {
		t.Fatalf("got %q", x.dest.kinds())
	}
	x.bill(4, 100, false)
	x.check(5 * time.Hour)
	if x.check(6 * time.Hour); len(x.dest.got) != 3 || x.dest.got[2].Settled {
		t.Errorf("it did come down in the end, and that is news once: %q", x.dest.kinds())
	}
}

// costblame was off when it began, or the bill came late.
func TestWatcher_ASpikeFoundLateIsNewsWhileItCostsMoney(t *testing.T) {
	today := int(time.Now().UTC().Truncate(day).Sub(day0) / day)
	for name, tt := range map[string]struct {
		ago   int
		after float64 // the days since
		want  string
	}{
		"still running": {5, 480, "spike_unexplained"},
		"over":          {5, 100, ""},
		"weeks ago":     {15, 480, ""},
	} {
		x := newWorld(t)
		for d := 0; d < today; d++ {
			switch began := today - tt.ago; {
			case d < began:
				x.bill(d, 100, false)
			case d == began:
				x.bill(d, 500, true)
			default:
				x.bill(d, tt.after, false)
			}
		}
		x.check(time.Hour)
		if got := x.check(2 * time.Hour); got != tt.want { // and once is enough
			t.Errorf("%s: got %q, want %q", name, got, tt.want)
		} else if got != "" && !x.dest.got[0].Settled {
			t.Errorf("%s: it should say the cost never came down", name)
		}
	}
}

func TestWatcher_ClosedSpikesAreNotNews(t *testing.T) {
	x := newWorld(t)
	closeIt := func(d int) {
		x.must(x.store.CloseSpike(context.Background(), models.Closure{SnapshotID: snapID(d), Reason: models.ClosedPlanned, At: x.now}))
	}
	x.bill(0, 500, true)
	closeIt(0)
	if got := x.check(time.Hour); got != "" {
		t.Errorf("sent %q", got)
	}
	x.bill(1, 100, false)
	x.bill(5, 500, true)
	x.check(2 * time.Hour) // told about this one
	closeIt(5)
	x.bill(6, 100, false)
	x.bill(7, 100, false)
	if got := x.check(3 * time.Hour); got != "spike_unexplained" {
		t.Errorf("closed after the alert: got %q", got)
	}
}

func TestWatcher_WeeklySummary(t *testing.T) {
	x := newWorld(t)
	x.rules = Rules{Weekly: true}
	today := time.Now().UTC().Truncate(day)
	monday := today.AddDate(0, 0, -(int(today.Weekday())+6)%7) // this week's
	at := func(d time.Time) int { return int(d.Sub(day0) / day) }
	x.now = monday.Add(34 * time.Hour) // Tuesday morning
	for d := 0; d < at(monday); d++ {
		if usd := 100.0; d >= at(monday)-5 {
			x.bill(d, usd+50, d == at(monday)-5) // Wednesday on
		} else {
			x.bill(d, usd, false)
		}
	}
	check := func() []models.Alert {
		x.t.Helper()
		x.must(x.w.Check(context.Background()))
		x.out.Flush(context.Background())
		return x.dest.got
	}
	if got := check(); len(got) != 0 {
		t.Fatalf("Sunday's bill may be incomplete: %+v", got[0].Week)
	}
	x.bill(at(monday), 150, false)
	check()
	got := check()
	if len(got) != 1 || got[0].Kind != models.AlertWeekly {
		t.Fatalf("got %q, want one summary", x.dest.kinds())
	}
	w := got[0].Week
	if w.TotalUSD != 950 || w.PrevUSD != 700 || len(w.Risers) != 1 || w.Risers[0].USD != 950 || len(w.Spikes) != 1 || w.Running != 1 || w.RunningPerDay != 50 {
		t.Errorf("summary = %+v", *w)
	}
	x.dest.got = nil
	x.now = monday.AddDate(0, 0, 9) // collection stopped; last week is no longer news
	x.must(x.store.CloseSpike(context.Background(), models.Closure{SnapshotID: snapID(at(monday) - 5), Reason: models.ClosedOther, At: x.now}))
	if got := check(); len(got) != 0 {
		t.Errorf("an old week was sent: %+v", got)
	}
}

func TestWatcher_StaysQuiet(t *testing.T) {
	for name, setup := range map[string]func(x *world){
		"small":            func(x *world) { x.bill(0, 120, true) },
		"rule off":         func(x *world) { x.rules.Unexplained = false; x.bill(0, 500, true) },
		"old news":         func(x *world) { x.bill(0, 500, true); x.bill(1, 100, false); x.bill(2, 100, false) },
		"never alerted":    func(x *world) { x.rules.Unexplained = false; x.bill(0, 500, true); x.bill(3, 100, false) },
		"already reviewed": func(x *world) { x.decided(x.bill(0, 500, true), models.BlameStatusDismissed) },
		"cause known":      func(x *world) { x.decided(x.bill(0, 500, true), models.BlameStatusResolved); x.bill(1, 510, true) },
		"nowhere to send":  func(x *world) { x.out.Configure(context.Background(), nil, ""); x.bill(0, 500, true) },
	} {
		x := newWorld(t)
		setup(x)
		if got := x.check(time.Hour); got != "" {
			t.Errorf("%s: sent %q", name, got)
		}
	}
}

// decided stores a suspect with a status.
func (x *world) decided(s models.CostSnapshot, st models.BlameStatus) {
	ctx, d := context.Background(), uuid.New()
	x.must(x.store.UpsertDeployEvent(ctx, models.DeployEvent{ID: d, OccurredAt: s.PeriodStart, Source: models.DeploySourceGitHubActions}))
	x.must(x.store.SaveBlameEdges(ctx, []models.BlameEdge{{ID: uuid.New(), CostSnapshotID: s.ID, DeployEventID: d, Status: st, CreatedAt: s.PeriodStart}}))
}

func TestOutbox_NamesACauseOncePerSpike(t *testing.T) {
	x := newWorld(t)
	a, b := uuid.New(), uuid.New()
	x.blame(x.bill(0, 500, true), a)
	x.blame(x.bill(1, 510, true), a) // the next day of the same spike
	if got := x.check(time.Hour); got != "spike" {
		t.Fatalf("got %q, want one alert", got)
	}
	x.blame(x.bill(2, 700, true), b) // another deploy is news
	if got := x.check(2 * time.Hour); got != "spike spike" {
		t.Fatalf("got %q", got)
	}
	x.bill(3, 100, false)
	x.bill(4, 100, false)
	if got := x.check(3 * time.Hour); got != "spike spike spike_over" {
		t.Fatalf("got %q", got)
	}
	x.blame(x.bill(5, 500, true), b) // the same deploy, but a new spike
	if got := x.check(4 * time.Hour); got != "spike spike spike_over spike" {
		t.Errorf("got %q", got)
	}
}

func TestWatcher_ACauseFoundLateIsStillSent(t *testing.T) {
	x := newWorld(t)
	s := x.bill(0, 500, true)
	x.check(time.Hour)
	x.blame(s, uuid.New())
	if got := x.check(2 * time.Hour); got != "spike_unexplained spike" {
		t.Errorf("got %q", got)
	}
}

func TestWatcher_BillChecks(t *testing.T) {
	x := newWorld(t)
	base := time.Now()
	x.health = Health{FailingSince: base, Reason: "never set up"}
	if got := x.check(time.Hour); got != "" {
		t.Fatalf("a bill that was never read is not news, got %q", got)
	}
	x.health = Health{Worked: true, LastSuccess: base.Add(-time.Hour), FailingSince: base, Reason: "key expired"}
	if got := x.check(10 * time.Minute); got != "" {
		t.Fatalf("a hiccup was reported: %q", got)
	}
	x.check(40 * time.Minute)
	x.health.FailingSince = base.Add(time.Hour) // a restart forgets when it began
	if got := x.check(3 * time.Hour); got != "check_failed" {
		t.Fatalf("got %q, want it said once", got)
	}
	if a := x.dest.got[0]; a.Reason != "key expired" || !a.Since.Equal(x.health.LastSuccess) {
		t.Errorf("alert = %+v", a)
	}
	x.health = Health{Worked: true, LastSuccess: base.Add(4 * time.Hour)}
	if got := x.check(4 * time.Hour); got != "check_failed check_restored" {
		t.Fatalf("got %q", got)
	}
	x.health = Health{Worked: true, FailingSince: base.Add(5 * time.Hour)}
	if got := x.check(6 * time.Hour); got != "check_failed check_restored check_failed" {
		t.Errorf("a second failure is news again, got %q", got)
	}
}

// One broken destination must neither hold up the others nor make them repeat.
func TestOutbox_DestinationsAreIndependent(t *testing.T) {
	x := newWorld(t)
	ctx := context.Background()
	mail := &fakeDest{name: "email", err: errors.New("535 bad password")}
	picky := &fakeDest{name: "webhook", err: notify.ErrSkipped}
	x.out.Configure(ctx, []notify.Notifier{x.dest, mail, picky}, "")
	at := func(d time.Duration) { x.now = day0.Add(d); x.out.Flush(ctx) }
	x.now = day0
	x.must(x.out.Queue(ctx, models.Alert{ID: "1", Kind: models.AlertCheckOK, URL: "/"}))
	x.must(x.out.Queue(ctx, models.Alert{ID: "1", Kind: models.AlertCheckOK, URL: "/"}))
	for _, d := range []time.Duration{0, time.Second, 2 * time.Minute, 10 * time.Minute} {
		at(d)
	}
	if len(x.dest.got) != 1 {
		t.Fatalf("slack got it %d times while email was failing", len(x.dest.got))
	}
	if x.dest.got[0].URL != "" {
		t.Errorf("a link without an address: %q", x.dest.got[0].URL)
	}
	states := func() string {
		recs, err := x.store.RecentAlerts(ctx, 5)
		x.must(err)
		var s []string
		for _, d := range recs[0].Deliveries {
			s = append(s, fmt.Sprintf("%s=%s/%d", d.Destination, d.State, d.Attempts))
		}
		return strings.Join(s, " ")
	}
	if got := states(); got != "email=pending/3 slack=sent/1 webhook=skipped/1" {
		t.Errorf("states = %s", got)
	}
	// Fixing the password sends it at once, not at the end of the wait.
	mail.err = nil
	x.out.Configure(ctx, []notify.Notifier{x.dest, mail}, "")
	at(10*time.Minute + time.Second)
	if len(mail.got) != 1 || len(x.dest.got) != 1 {
		t.Errorf("after the fix: email %d, slack %d; want 1 and 1", len(mail.got), len(x.dest.got))
	}
}

func TestOutbox_GivesUpAndForgetsRemovedDestinations(t *testing.T) {
	x := newWorld(t)
	ctx := context.Background()
	x.dest.err = errors.New("down")
	x.now = day0
	x.must(x.out.Queue(ctx, models.Alert{ID: "1", Kind: models.AlertCheckOK}))
	for d := time.Duration(0); d <= 60*time.Hour; d += 30 * time.Minute {
		x.now = day0.Add(d)
		x.out.Flush(ctx)
	}
	recs, _ := x.store.RecentAlerts(ctx, 1)
	if d := recs[0].Deliveries[0]; d.State != models.DeliveryFailed || d.Attempts < 40 || d.Attempts > 60 || d.LastError != "down" {
		t.Errorf("after 60 hours: %+v", d)
	}
	x.must(x.out.Queue(ctx, models.Alert{ID: "2", Kind: models.AlertCheckOK}))
	other := &fakeDest{name: "email"}
	x.out.Configure(ctx, []notify.Notifier{other}, "")
	x.out.Flush(ctx)
	recs, _ = x.store.RecentAlerts(ctx, 1)
	if d := recs[0].Deliveries; len(d) != 1 || d[0].State != models.DeliverySkipped || len(other.got) != 0 {
		t.Errorf("a removed destination: %+v; a new one got %d old alerts", d, len(other.got))
	}
}
