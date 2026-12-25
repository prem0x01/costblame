package aws

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	cetypes "github.com/aws/aws-sdk-go-v2/service/costexplorer/types"

	"github.com/prem0x01/costblame/pkg/models"
)

const (
	detailDays  = 7 // days before the spike that say what each part usually costs
	maxParts    = 5
	maxPages    = 5    // each page may be billed as a request
	minPartRise = 0.03 // of the whole rise; smaller parts are noise
)

// Details says which kinds of usage made a service cost more on day than in the
// week before. It is one more billed request (more if AWS splits its answer), so
// ask only about spikes.
func (s *CESource) Details(ctx context.Context, service string, day time.Time) ([]models.CostPart, error) {
	day = day.UTC().Truncate(24 * time.Hour)
	from := day.AddDate(0, 0, -detailDays)
	only := cetypes.Expression{Dimensions: &cetypes.DimensionValues{Key: cetypes.DimensionService, Values: []string{service}}}
	in := &costexplorer.GetCostAndUsageInput{
		TimePeriod:  &cetypes.DateInterval{Start: aws.String(from.Format("2006-01-02")), End: aws.String(day.AddDate(0, 0, 1).Format("2006-01-02"))},
		Granularity: cetypes.GranularityDaily,
		Filter:      &only,
		GroupBy:     []cetypes.GroupDefinition{{Type: cetypes.GroupDefinitionTypeDimension, Key: aws.String("USAGE_TYPE")}},
		Metrics:     []string{"UnblendedCost"},
	}
	if f := s.usageFilter(); f != nil {
		in.Filter = &cetypes.Expression{And: []cetypes.Expression{only, *f}}
	}

	var rows []ceRow // service holds the usage type
	for page := 1; ; page++ {
		out, err := s.client.GetCostAndUsage(ctx, in)
		if err != nil && page == 1 && in.Filter != &only && isValidationError(err) {
			in.Filter = &only // the same fallback as for the totals
			out, err = s.client.GetCostAndUsage(ctx, in)
		}
		if err != nil {
			return nil, err
		}
		for _, r := range out.ResultsByTime {
			for _, g := range r.Groups {
				if len(g.Keys) > 0 {
					rows = append(rows, ceRow{day: parseBucketStart(r.TimePeriod), service: g.Keys[0], amount: parseAmount(g.Metrics["UnblendedCost"].Amount)})
				}
			}
		}
		if out.NextPageToken == nil {
			break
		}
		if page == maxPages {
			return nil, errors.New("this service has too many kinds of usage to break down")
		}
		in.NextPageToken = out.NextPageToken
	}
	return risen(service, buildSeries(rows, from, day.AddDate(0, 0, 1))), nil
}

// risen picks the parts that rose most on the last day of each series.
func risen(service string, series map[string][]observation) []models.CostPart {
	var parts []models.CostPart
	total := 0.0
	for usage, days := range series {
		before := make([]float64, 0, len(days))
		for _, o := range days[:len(days)-1] {
			before = append(before, o.Amount)
		}
		p := models.CostPart{USD: days[len(days)-1].Amount, NormalUSD: median(before)}
		if p.ExtraUSD() <= 0 {
			continue
		}
		p.Usage, p.Region = splitRegion(service, usage)
		total += p.ExtraUSD()
		parts = append(parts, p)
	}
	parts = slices.DeleteFunc(parts, func(p models.CostPart) bool { return p.ExtraUSD() < total*minPartRise })
	slices.SortFunc(parts, func(a, b models.CostPart) int {
		if d := b.ExtraUSD() - a.ExtraUSD(); d > 0 {
			return 1
		} else if d < 0 {
			return -1
		}
		return strings.Compare(a.Region+a.Usage, b.Region+b.Usage)
	})
	return parts[:min(maxParts, len(parts))]
}

// regionCodes are what AWS puts in front of a usage type. Grouping by region is
// not a documented option, so this is where the region comes from.
var regionCodes = map[string]string{
	"USE1": "us-east-1", "USE2": "us-east-2", "USW1": "us-west-1", "USW2": "us-west-2", "CAN1": "ca-central-1", "CAW1": "ca-west-1",
	"EU": "eu-west-1", "EUW1": "eu-west-1", "EUW2": "eu-west-2", "EUW3": "eu-west-3", "EUC1": "eu-central-1", "EUC2": "eu-central-2",
	"EUN1": "eu-north-1", "EUS1": "eu-south-1", "EUS2": "eu-south-2",
	"APN1": "ap-northeast-1", "APN2": "ap-northeast-2", "APN3": "ap-northeast-3", "APS1": "ap-southeast-1", "APS2": "ap-southeast-2",
	"APS3": "ap-south-1", "APE1": "ap-east-1", "SAE1": "sa-east-1", "MES1": "me-south-1", "MEC1": "me-central-1", "AFS1": "af-south-1", "ILC1": "il-central-1",
}

// splitRegion separates "EUW2-BoxUsage:m5.large" into usage and region. Usage
// without a known code keeps its name and has no region. CloudFront's codes are
// continents, not regions.
func splitRegion(service, usage string) (rest, region string) {
	code, tail, ok := strings.Cut(usage, "-")
	if r := regionCodes[code]; ok && r != "" && !strings.Contains(service, "CloudFront") {
		return tail, r
	}
	return usage, ""
}
