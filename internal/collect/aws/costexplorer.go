package aws

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	cetypes "github.com/aws/aws-sdk-go-v2/service/costexplorer/types"
	"github.com/aws/smithy-go"

	"github.com/prem0x01/costblame/pkg/models"
)

const sourceName = "aws"

// costAPI is the slice of the Cost Explorer client the adapter uses; it lets
// tests substitute a fake without AWS credentials or network access.
type costAPI interface {
	GetCostAndUsage(ctx context.Context, params *costexplorer.GetCostAndUsageInput,
		optFns ...func(*costexplorer.Options)) (*costexplorer.GetCostAndUsageOutput, error)
}

// CESource polls AWS Cost Explorer and emits CostSnapshot records.
// It groups costs by SERVICE and any configured tag keys.
type CESource struct {
	client       costAPI
	region       string
	lookbackDays int
	detector     Detector
	tagKeys      map[string]string // scorer role (team/env) -> AWS tag key; empty disables tag attribution
	exclude      []string          // charge types left out of every figure, e.g. "Tax"
}

// NewCESource constructs a CESource using the default AWS credential chain.
// detector's settings are validated here so a bad value fails at startup.
//
// Options adjust how credentials are found and which charges count; see
// WithStaticCredentials and WithoutChargeTypes.
func NewCESource(ctx context.Context, region string, granularity string, lookbackDays int, detector Detector, tagKeys map[string]string, opts ...Option) (*CESource, error) {
	if err := validateGranularity(granularity); err != nil {
		return nil, err
	}
	if err := detector.validate(lookbackDays); err != nil {
		return nil, err
	}
	if err := validateTagKeys(tagKeys); err != nil {
		return nil, err
	}
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, append([]func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(region)}, o.load...)...)
	if err != nil {
		return nil, fmt.Errorf("loading AWS config: %w", err)
	}

	return &CESource{
		client:       costexplorer.NewFromConfig(cfg),
		region:       region,
		lookbackDays: lookbackDays,
		detector:     detector,
		tagKeys:      tagKeys,
		exclude:      o.exclude,
	}, nil
}

// validateGranularity accepts daily data only. Hourly data covers just the last
// two weeks, costs extra and has no comparable baseline, so a day is the unit
// everything here is judged in. Older versions accepted HOURLY and then stored
// one arbitrary hour as if it were the whole day.
func validateGranularity(g string) error {
	if g == "" || strings.EqualFold(g, "DAILY") {
		return nil
	}
	return fmt.Errorf("cost.aws.granularity %q is not supported: costblame compares whole days, so remove the setting or use DAILY", g)
}

type options struct {
	load    []func(*awsconfig.LoadOptions) error
	exclude []string
}

// Option adjusts NewCESource.
type Option func(*options)

// WithStaticCredentials uses an access key instead of the default credential
// chain. Blank values leave the default chain in place.
func WithStaticCredentials(accessKeyID, secretAccessKey string) Option {
	return func(o *options) {
		if accessKeyID != "" && secretAccessKey != "" {
			o.load = append(o.load, awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKeyID, secretAccessKey, "")))
		}
	}
}

// WithoutChargeTypes leaves out charges that nobody's deploy caused, such as tax
// or support, which land on one day a month and would look like spikes. The names
// are Cost Explorer's RECORD_TYPE values.
func WithoutChargeTypes(types []string) Option {
	return func(o *options) {
		for _, t := range types {
			if t = strings.TrimSpace(t); t != "" {
				o.exclude = append(o.exclude, t)
			}
		}
	}
}

// usageFilter is the request filter that applies exclude, or nil for none.
func (s *CESource) usageFilter() *cetypes.Expression {
	if len(s.exclude) == 0 {
		return nil
	}
	return &cetypes.Expression{Not: &cetypes.Expression{
		Dimensions: &cetypes.DimensionValues{Key: cetypes.DimensionRecordType, Values: s.exclude},
	}}
}

func (s *CESource) Name() string { return sourceName }

// Collect fetches per-service costs for the day [from, to) and builds
// CostSnapshot records, judging each against the days before it.
func (s *CESource) Collect(ctx context.Context, from, to time.Time) ([]models.CostSnapshot, error) {
	current, _, err := s.CollectWithHistory(ctx, from, to, from)
	return current, err
}

// CollectWithHistory implements collect.HistorySource: Collect, plus the daily
// baseline it fetched along the way.
//
// Every request is billed, so the day, the days to judge again and the baseline
// before the first of them all come from one request covering the whole window.
//
// Spikes found in the history carry no tags: those cost a request per day.
func (s *CESource) CollectWithHistory(ctx context.Context, from, to, judgeFrom time.Time) (current, past []models.CostSnapshot, err error) {
	if judgeFrom.After(from) {
		judgeFrom = from
	}
	baselineFrom := judgeFrom.AddDate(0, 0, -s.lookbackDays)
	rows, err := s.fetchCosts(ctx, baselineFrom, to)
	if month := from.AddDate(0, 0, 1-from.Day()); hasCode(err, "DataUnavailableException") && baselineFrom.Before(month) {
		// Right after Cost Explorer is turned on, AWS prepares the current month
		// first and older ones over the next days.
		slog.Info("aws: older spend isn't ready yet, reading this month only", "from", month.Format("2006-01-02"))
		baselineFrom = month
		if judgeFrom.Before(month) {
			judgeFrom = month
		}
		rows, err = s.fetchCosts(ctx, baselineFrom, to)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("fetching costs: %w", err)
	}

	var baseline []ceRow
	var services []string // in the order returned, so results are stable
	today := map[string]float64{}
	for _, row := range rows {
		if row.day.Before(from) {
			baseline = append(baseline, row)
			continue
		}
		if _, seen := today[row.service]; !seen {
			services = append(services, row.service)
		}
		today[row.service] += row.amount
	}

	// One observation per service per baseline day; days with no billing row are
	// zero, so intermittent services are described accurately.
	history := buildSeries(baseline, baselineFrom, from)

	var snapshots []models.CostSnapshot
	learning := 0
	for _, service := range services {
		amount := max(0, today[service]) // see buildSeries
		prev := 0.0
		if days := history[service]; len(days) > 0 {
			prev = days[len(days)-1].Amount
		}
		verdict := s.detector.Assess(s.before(history[service], len(history[service])), from, amount, prev)
		if verdict.Learning {
			learning++
		}

		var deltaPct float64
		if prev > 0 {
			deltaPct = ((amount - prev) / prev) * 100
		}

		snapshots = append(snapshots, models.CostSnapshot{
			ID:            models.SnapshotID(sourceName, service, from, to, models.GranularityDaily),
			CollectedAt:   time.Now().UTC(),
			PeriodStart:   from,
			PeriodEnd:     to,
			Source:        sourceName,
			Service:       service,
			Region:        s.region,
			Tags:          map[string]string{},
			AmountUSD:     amount,
			PrevAmountUSD: prev,
			DeltaUSD:      amount - prev,
			DeltaPct:      deltaPct,
			IsAnomaly:     verdict.Anomaly,
			AnomalyScore:  verdict.Z,
			Granularity:   models.GranularityDaily,
		})
	}

	if learning > 0 {
		slog.Debug("aws: services with too little history to judge, not flagged",
			"services", learning, "min_history_days", s.detector.MinHistory)
	}
	s.attributeTags(ctx, from, to, snapshots)
	return snapshots, s.historySnapshots(history, judgeFrom), nil
}

// before is the baseline for day i of a series: the lookback window up to it.
func (s *CESource) before(days []observation, i int) []observation {
	return days[max(0, i-s.lookbackDays):i]
}

// historySnapshots turns the days before the period into snapshots, judging those
// from judgeFrom on against the days before each.
func (s *CESource) historySnapshots(series map[string][]observation, judgeFrom time.Time) []models.CostSnapshot {
	now := time.Now().UTC()
	var out []models.CostSnapshot
	for svc, days := range series {
		prev := 0.0
		for i, o := range days {
			end := o.Day.AddDate(0, 0, 1)
			snap := models.CostSnapshot{
				ID:          models.SnapshotID(sourceName, svc, o.Day, end, models.GranularityDaily),
				CollectedAt: now, PeriodStart: o.Day, PeriodEnd: end,
				Source: sourceName, Service: svc, Region: s.region, Tags: map[string]string{},
				AmountUSD: o.Amount, Granularity: models.GranularityDaily,
			}
			if i > 0 { // the first day has nothing before it to compare with
				snap.PrevAmountUSD, snap.DeltaUSD = prev, o.Amount-prev
				if prev > 0 {
					snap.DeltaPct = (o.Amount - prev) / prev * 100
				}
			}
			if !o.Day.Before(judgeFrom) {
				v := s.detector.Assess(s.before(days, i), o.Day, o.Amount, prev)
				snap.IsAnomaly, snap.AnomalyScore = v.Anomaly, v.Z
			}
			prev = o.Amount
			out = append(out, snap)
		}
	}
	return out
}

// ceRow is a raw row returned by Cost Explorer before enrichment.
type ceRow struct {
	day     time.Time // start of the result's time bucket (UTC)
	service string
	amount  float64
}

func (s *CESource) fetchCosts(ctx context.Context, from, to time.Time) ([]ceRow, error) {
	input := &costexplorer.GetCostAndUsageInput{
		TimePeriod: &cetypes.DateInterval{
			Start: aws.String(from.Format("2006-01-02")),
			End:   aws.String(to.Format("2006-01-02")),
		},
		Granularity: cetypes.GranularityDaily,
		Filter:      s.usageFilter(),
		GroupBy: []cetypes.GroupDefinition{
			{Type: cetypes.GroupDefinitionTypeDimension, Key: aws.String("SERVICE")},
		},
		Metrics: []string{"UnblendedCost"},
	}

	var rows []ceRow
	for {
		output, err := s.client.GetCostAndUsage(ctx, input)
		if err != nil && input.Filter != nil && isValidationError(err) {
			// Figures that include tax beat no figures at all.
			slog.Warn("aws: Cost Explorer refused the charge-type filter, so every charge is counted; "+
				"check cost.aws.exclude_charge_types", "exclude", s.exclude, "err", err)
			input.Filter = nil
			output, err = s.client.GetCostAndUsage(ctx, input)
		}
		if err != nil {
			return nil, err
		}
		for _, result := range output.ResultsByTime {
			for _, group := range result.Groups {
				if len(group.Keys) == 0 {
					continue
				}
				svc := group.Keys[0]
				amount := parseAmount(group.Metrics["UnblendedCost"].Amount)
				rows = append(rows, ceRow{
					day:     parseBucketStart(result.TimePeriod),
					service: svc,
					amount:  amount,
				})
			}
		}
		if output.NextPageToken == nil {
			break
		}
		input.NextPageToken = output.NextPageToken
	}

	return rows, nil
}

func isValidationError(err error) bool { return hasCode(err, "ValidationException") }

func hasCode(err error, code string) bool {
	var api smithy.APIError
	return errors.As(err, &api) && api.ErrorCode() == code
}

// parseBucketStart reads the start of a Cost Explorer time bucket: a plain date
// for daily results, though some responses carry a full timestamp. Unparseable
// input yields the zero time, which falls outside every window.
func parseBucketStart(p *cetypes.DateInterval) time.Time {
	if p == nil {
		return time.Time{}
	}
	start := aws.ToString(p.Start)
	for _, layout := range []string{"2006-01-02", time.RFC3339, "2006-01-02T15:04:05Z"} {
		if t, err := time.Parse(layout, start); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// buildSeries groups rows by service into a per-day history over [from, to).
// Every day in the window gets an observation, and a missing day counts as zero
// spend. So does a negative one: a discount larger than the day's usage is not
// spend, and a negative baseline would make an ordinary day look like a spike.
func buildSeries(rows []ceRow, from, to time.Time) map[string][]observation {
	out := map[string][]observation{}
	start := from.UTC().Truncate(24 * time.Hour)
	end := to.UTC().Truncate(24 * time.Hour)
	spend := map[string]map[time.Time]float64{}
	for _, r := range rows {
		if spend[r.service] == nil {
			spend[r.service] = map[time.Time]float64{}
		}
		spend[r.service][r.day.UTC().Truncate(24*time.Hour)] += r.amount
	}
	for svc, byDay := range spend {
		for d := start; d.Before(end); d = d.AddDate(0, 0, 1) {
			out[svc] = append(out[svc], observation{Day: d, Amount: max(0, byDay[d])})
		}
	}
	return out
}

// parseAmount reads a Cost Explorer amount string; a missing or malformed
// value counts as zero.
func parseAmount(amount *string) float64 {
	v, _ := strconv.ParseFloat(aws.ToString(amount), 64)
	return v
}
