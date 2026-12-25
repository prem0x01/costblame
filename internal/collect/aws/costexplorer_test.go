package aws

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	cetypes "github.com/aws/aws-sdk-go-v2/service/costexplorer/types"
	"github.com/aws/smithy-go"
)

// The real client must keep satisfying the interface the adapter depends on.
var _ costAPI = (*costexplorer.Client)(nil)

// fakeCE answers GetCostAndUsage from a per-service, per-day spend function,
// returning one daily bucket per day in the requested range. Collect issues
// requests concurrently, so the call counter is atomic.
type fakeCE struct {
	services []string
	spend    func(service string, day time.Time) (float64, bool)
	calls    atomic.Int64
	filters  []*cetypes.Expression // the filter of each request, in order
	notReady time.Time             // answer DataUnavailableException to a window starting before this
	refuse   bool                  // answer ValidationException to any filter

	// Tag-grouped queries (two GroupBy entries: SERVICE + TAG). tagSpend returns,
	// for a tag key, service and day, the spend per tag value ("" = untagged).
	tagSpend func(tagKey, service string, day time.Time) map[string]float64
	tagErr   error
	tagCalls atomic.Int64
	tagKeys  []string // the tag keys requested, in order
	tagMu    sync.Mutex
}

func (f *fakeCE) GetCostAndUsage(_ context.Context, in *costexplorer.GetCostAndUsageInput,
	_ ...func(*costexplorer.Options)) (*costexplorer.GetCostAndUsageOutput, error) {
	f.calls.Add(1)
	f.filters = append(f.filters, in.Filter)
	if aws.ToString(in.TimePeriod.Start) < f.notReady.Format("2006-01-02") {
		return nil, &smithy.GenericAPIError{Code: "DataUnavailableException"}
	}
	if f.refuse && in.Filter != nil {
		return nil, &smithy.GenericAPIError{Code: "ValidationException", Message: "bad filter"}
	}
	if len(in.GroupBy) == 2 {
		return f.tagQuery(in)
	}
	start, err := time.Parse("2006-01-02", aws.ToString(in.TimePeriod.Start))
	if err != nil {
		return nil, err
	}
	end, err := time.Parse("2006-01-02", aws.ToString(in.TimePeriod.End))
	if err != nil {
		return nil, err
	}

	var results []cetypes.ResultByTime
	for d := start; d.Before(end); d = d.AddDate(0, 0, 1) {
		var groups []cetypes.Group
		for _, svc := range f.services {
			if amt, ok := f.spend(svc, d); ok {
				groups = append(groups, cetypes.Group{
					Keys:    []string{svc},
					Metrics: map[string]cetypes.MetricValue{"UnblendedCost": {Amount: aws.String(fmt.Sprintf("%.2f", amt))}},
				})
			}
		}
		results = append(results, cetypes.ResultByTime{
			TimePeriod: &cetypes.DateInterval{
				Start: aws.String(d.Format("2006-01-02")),
				End:   aws.String(d.AddDate(0, 0, 1).Format("2006-01-02")),
			},
			Groups: groups,
		})
	}
	return &costexplorer.GetCostAndUsageOutput{ResultsByTime: results}, nil
}

// tagQuery answers a SERVICE + TAG grouped request.
func (f *fakeCE) tagQuery(in *costexplorer.GetCostAndUsageInput) (*costexplorer.GetCostAndUsageOutput, error) {
	f.tagCalls.Add(1)
	tagKey := aws.ToString(in.GroupBy[1].Key)
	f.tagMu.Lock()
	f.tagKeys = append(f.tagKeys, tagKey)
	f.tagMu.Unlock()
	if f.tagErr != nil {
		return nil, f.tagErr
	}
	start, _ := time.Parse("2006-01-02", aws.ToString(in.TimePeriod.Start))
	end, _ := time.Parse("2006-01-02", aws.ToString(in.TimePeriod.End))

	var results []cetypes.ResultByTime
	for d := start; d.Before(end); d = d.AddDate(0, 0, 1) {
		var groups []cetypes.Group
		for _, svc := range f.services {
			values := f.tagSpend(tagKey, svc, d)
			names := make([]string, 0, len(values))
			for v := range values {
				names = append(names, v)
			}
			sort.Strings(names)
			for _, v := range names {
				groups = append(groups, cetypes.Group{
					Keys:    []string{svc, tagKey + "$" + v},
					Metrics: map[string]cetypes.MetricValue{"UnblendedCost": {Amount: aws.String(fmt.Sprintf("%.2f", values[v]))}},
				})
			}
		}
		results = append(results, cetypes.ResultByTime{
			TimePeriod: &cetypes.DateInterval{Start: aws.String(d.Format("2006-01-02")), End: aws.String(d.AddDate(0, 0, 1).Format("2006-01-02"))},
			Groups:     groups,
		})
	}
	return &costexplorer.GetCostAndUsageOutput{ResultsByTime: results}, nil
}

func TestParseBucketStart(t *testing.T) {
	want := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)
	for name, in := range map[string]*cetypes.DateInterval{
		"date":      {Start: aws.String("2026-07-08")},
		"timestamp": {Start: aws.String("2026-07-08T00:00:00Z")},
	} {
		if got := parseBucketStart(in); !got.Equal(want) {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
	for name, in := range map[string]*cetypes.DateInterval{
		"nil": nil, "garbage": {Start: aws.String("not a date")}, "empty": {},
	} {
		if got := parseBucketStart(in); !got.IsZero() {
			t.Errorf("%s: got %v, want the zero time", name, got)
		}
	}
}

func TestBuildSeries_ZeroFillsMissingDaysAndSumsDuplicates(t *testing.T) {
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 10)
	rows := []ceRow{
		{service: "AmazonEC2", day: from.AddDate(0, 0, 2), amount: 4},
		{service: "AmazonEC2", day: from.AddDate(0, 0, 2), amount: 6}, // same day twice: summed
		{service: "AmazonEC2", day: from.AddDate(0, 0, 7), amount: 1},
		{service: "AmazonS3", day: from, amount: 2},
	}

	got := buildSeries(rows, from, to)
	if len(got["AmazonEC2"]) != 10 || len(got["AmazonS3"]) != 10 {
		t.Fatalf("series lengths = %d, %d; want 10 each (one per day, gaps filled)", len(got["AmazonEC2"]), len(got["AmazonS3"]))
	}
	if got["AmazonEC2"][2].Amount != 10 {
		t.Errorf("duplicate rows for one day = %v, want summed 10", got["AmazonEC2"][2].Amount)
	}
	if got["AmazonEC2"][0].Amount != 0 || got["AmazonEC2"][5].Amount != 0 {
		t.Error("missing days should be zero")
	}
	if got["AmazonEC2"][9].Day != from.AddDate(0, 0, 9) {
		t.Errorf("last observation day = %v", got["AmazonEC2"][9].Day)
	}
}

// End to end through Collect with a fake Cost Explorer.
func TestCollect_DetectsSpikeOnFlatBaselineAndSkipsNewServices(t *testing.T) {
	from := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 1)

	fake := &fakeCE{
		services: []string{"AmazonEC2", "AmazonRDS", "AWSLambda", "AmazonS3"},
		spend: func(svc string, day time.Time) (float64, bool) {
			spike := day.Equal(from)
			switch svc {
			case "AmazonEC2": // flat $5/day, then $500 on the day being collected
				if spike {
					return 500, true
				}
				return 5, true
			case "AmazonRDS": // flat $50/day, unchanged
				return 50, true
			case "AWSLambda": // brand-new service: only the last two days exist
				if !day.Before(from.AddDate(0, 0, -1)) {
					return 300, true
				}
				return 0, false
			case "AmazonS3": // billed on some days only, $10 whenever it runs
				if spike || day.YearDay()%4 == 0 {
					return 10, true
				}
				return 0, false
			}
			return 0, false
		},
	}
	src := &CESource{client: fake, region: "us-east-1", lookbackDays: 30, detector: testDetector()}

	snaps, err := src.Collect(context.Background(), from, to)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	by := map[string]bool{}
	score := map[string]float64{}
	for _, s := range snaps {
		by[s.Service] = s.IsAnomaly
		score[s.Service] = s.AnomalyScore
	}

	if !by["AmazonEC2"] {
		t.Errorf("EC2 jumped $5 -> $500 on a flat baseline but was not flagged (z=%.1f)", score["AmazonEC2"])
	}
	if score["AmazonEC2"] <= 3.5 {
		t.Errorf("EC2 z-score = %.1f, want above the 3.5 threshold", score["AmazonEC2"])
	}
	if by["AmazonRDS"] {
		t.Error("an unchanged service was flagged")
	}
	if by["AWSLambda"] {
		t.Error("a two-day-old service has no baseline yet and must not be flagged (still learning)")
	}
	if by["AmazonS3"] {
		t.Errorf("an intermittent service running as usual was flagged (z=%.1f)", score["AmazonS3"])
	}
	if len(snaps) != 4 {
		t.Errorf("snapshots = %d, want 4 (one per service)", len(snaps))
	}
}

// The baseline is fetched anyway, so it is handed back for the spend chart: a new
// install shows a month of real spend after its first check, at no extra AWS cost.
func TestCollectWithHistory_ReturnsTheBaselineWithoutExtraRequests(t *testing.T) {
	spend := func(string, time.Time) (float64, bool) { return 100, true }
	plain, withHistory := &fakeCE{services: []string{"AWS Lambda"}, spend: spend}, &fakeCE{services: []string{"AWS Lambda"}, spend: spend}
	day := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)

	if _, err := historySource(plain).Collect(context.Background(), day, day.AddDate(0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	_, history, err := historySource(withHistory).CollectWithHistory(context.Background(), day, day.AddDate(0, 0, 1), day)
	if err != nil {
		t.Fatal(err)
	}
	if plain.calls.Load() != withHistory.calls.Load() {
		t.Errorf("history cost extra requests: %d, want %d", withHistory.calls.Load(), plain.calls.Load())
	}
	if len(history) < 7 {
		t.Fatalf("history has %d days", len(history))
	}
	for _, h := range history {
		if h.IsAnomaly || !h.PeriodStart.Before(day) || h.AmountUSD != 100 {
			t.Errorf("unexpected history row: %+v", h)
		}
	}
}

// A new connection has a month of spikes nobody looked for. They are judged from
// the same single request, each against the days before it only.
// AWS prepares the current month first when Cost Explorer is new.
func TestCollectWithHistory_ReadsThisMonthWhileOlderOnesAreNotReady(t *testing.T) {
	day := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)
	month := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	fake := &fakeCE{services: []string{"AWSLambda"}, notReady: month, spend: func(string, time.Time) (float64, bool) { return 80, true }}
	current, history, err := historySource(fake).CollectWithHistory(context.Background(), day, day.AddDate(0, 0, 1), day.AddDate(0, 0, -29))
	if err != nil || len(current) != 1 || len(history) != 7 || !history[0].PeriodStart.Equal(month) {
		t.Errorf("%d current, %d history, %v; want the 7 days since %v", len(current), len(history), err, month)
	}
	fake.notReady = day.AddDate(0, 0, 5) // nothing is ready
	if _, _, err := historySource(fake).CollectWithHistory(context.Background(), day, day.AddDate(0, 0, 1), day); err == nil {
		t.Error("no error although AWS had no data at all")
	}
}

func TestCollectWithHistory_JudgesEarlierDays(t *testing.T) {
	day := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)
	ago := func(n int) time.Time { return day.AddDate(0, 0, -n) }
	fake := &fakeCE{services: []string{"AmazonEC2", "AWSLambda"}, spend: func(svc string, d time.Time) (float64, bool) {
		switch {
		case svc == "AWSLambda": // began three weeks ago: too new to judge for its first week
			return 80, !d.Before(ago(20))
		case d.Equal(ago(25)), d.Equal(ago(45)): // the second is before the days to judge
			return 500, true
		case !d.Before(ago(10)): // went up and stayed up
			return 900, true
		}
		return 100, true
	}}
	current, history, err := historySource(fake).CollectWithHistory(context.Background(), day, day.AddDate(0, 0, 1), ago(29))
	if err != nil {
		t.Fatal(err)
	}
	if fake.calls.Load() != 1 {
		t.Errorf("requests = %d, want 1", fake.calls.Load())
	}
	var spikes []string
	first := day
	for _, h := range history {
		if h.PeriodStart.Before(first) {
			first = h.PeriodStart
		}
		if h.IsAnomaly {
			spikes = append(spikes, h.Service+h.PeriodStart.Format(" 01-02"))
		}
	}
	sort.Strings(spikes)
	if want := []string{"AmazonEC2" + ago(25).Format(" 01-02"), "AmazonEC2" + ago(10).Format(" 01-02")}; !slices.Equal(spikes, want) {
		t.Errorf("spikes = %v, want %v", spikes, want)
	}
	if !first.Equal(ago(59)) {
		t.Errorf("history starts on %v: the first judged day needs a full baseline", first)
	}
	for _, c := range current {
		if c.IsAnomaly {
			t.Errorf("%s flagged for staying where it was", c.Service)
		}
	}
}

func historySource(f *fakeCE) *CESource {
	return &CESource{client: f, region: "us-east-1", lookbackDays: 30, detector: testDetector()}
}

// Each request is billed, so one check is one request.
func TestCollect_MakesOneRequest(t *testing.T) {
	day := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)
	fake := &fakeCE{services: []string{"AWS Lambda"}, spend: func(_ string, d time.Time) (float64, bool) {
		switch {
		case d.Equal(day):
			return 130, true
		case d.Equal(day.AddDate(0, 0, -1)):
			return 104, true
		}
		return 100, true
	}}
	snaps, err := historySource(fake).Collect(context.Background(), day, day.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if fake.calls.Load() != 1 {
		t.Errorf("requests = %d, want 1", fake.calls.Load())
	}
	if len(snaps) != 1 || snaps[0].AmountUSD != 130 || snaps[0].PrevAmountUSD != 104 || snaps[0].DeltaUSD != 26 || snaps[0].DeltaPct != 25 {
		t.Errorf("snapshot = %+v, want the day against the day before it", snaps)
	}
}

func TestCollect_LeavesOutChargeTypes(t *testing.T) {
	day := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)
	spend := func(string, time.Time) (float64, bool) { return 100, true }
	fake := &fakeCE{services: []string{"AWS Lambda"}, spend: spend}
	src := historySource(fake)
	var o options
	WithoutChargeTypes([]string{"Tax", " Support ", ""})(&o)
	src.exclude = o.exclude
	if _, err := src.Collect(context.Background(), day, day.AddDate(0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	f := fake.filters[0]
	if f == nil || f.Not == nil || f.Not.Dimensions == nil || f.Not.Dimensions.Key != cetypes.DimensionRecordType ||
		strings.Join(f.Not.Dimensions.Values, ",") != "Tax,Support" {
		t.Errorf("filter = %+v, want everything but Tax and Support", f)
	}

	// A name AWS does not accept must not stop collection.
	refusing := &fakeCE{services: []string{"AWS Lambda"}, spend: spend, refuse: true}
	src.client = refusing
	if snaps, err := src.Collect(context.Background(), day, day.AddDate(0, 0, 1)); err != nil || len(snaps) != 1 || refusing.calls.Load() != 2 {
		t.Errorf("a refused filter: %d snapshots, %d requests, err %v; want 1, 2, nil", len(snaps), refusing.calls.Load(), err)
	}

	plain := &fakeCE{services: []string{"AWS Lambda"}, spend: spend}
	if _, err := historySource(plain).Collect(context.Background(), day, day.AddDate(0, 0, 1)); err != nil || plain.filters[0] != nil {
		t.Errorf("an empty list must send no filter, got %+v (err %v)", plain.filters[0], err)
	}
}

func TestCollect_NegativeDaysCountAsZero(t *testing.T) {
	day := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)
	fake := &fakeCE{services: []string{"AWS Lambda"}, spend: func(_ string, d time.Time) (float64, bool) {
		if d.Equal(day.AddDate(0, 0, -1)) || d.Equal(day) {
			return -40, true
		}
		return 10, true
	}}
	snaps, history, err := historySource(fake).CollectWithHistory(context.Background(), day, day.AddDate(0, 0, 1), day)
	if err != nil {
		t.Fatal(err)
	}
	if snaps[0].AmountUSD != 0 || snaps[0].PrevAmountUSD != 0 || snaps[0].IsAnomaly {
		t.Errorf("snapshot = %+v, want zeros", snaps[0])
	}
	for _, h := range history {
		if h.AmountUSD < 0 {
			t.Errorf("negative spend in the history: %+v", h)
		}
	}
}

func TestGranularity(t *testing.T) {
	for _, ok := range []string{"", "DAILY", "daily"} {
		if err := validateGranularity(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	if err := validateGranularity("HOURLY"); err == nil || !strings.Contains(err.Error(), "DAILY") {
		t.Errorf("HOURLY should be refused with advice, got %v", err)
	}
}
