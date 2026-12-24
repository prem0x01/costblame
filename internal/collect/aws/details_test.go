package aws

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	cetypes "github.com/aws/aws-sdk-go-v2/service/costexplorer/types"
	"github.com/aws/smithy-go"
)

type costFunc func(*costexplorer.GetCostAndUsageInput) (*costexplorer.GetCostAndUsageOutput, error)

func (f costFunc) GetCostAndUsage(_ context.Context, in *costexplorer.GetCostAndUsageInput, _ ...func(*costexplorer.Options)) (*costexplorer.GetCostAndUsageOutput, error) {
	return f(in)
}

var spikeDay = time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)

// bill is a week at usual and the spike's day at spike, per usage type.
func bill(usual, spike map[string]float64) []cetypes.ResultByTime {
	var out []cetypes.ResultByTime
	for i := -7; i <= 0; i++ {
		d, day := spikeDay.AddDate(0, 0, i), usual
		if i == 0 {
			day = spike
		}
		r := cetypes.ResultByTime{TimePeriod: &cetypes.DateInterval{Start: aws.String(d.Format("2006-01-02"))}}
		for k, v := range day {
			r.Groups = append(r.Groups, cetypes.Group{Keys: []string{k}, Metrics: map[string]cetypes.MetricValue{"UnblendedCost": {Amount: aws.String(fmt.Sprint(v))}}})
		}
		out = append(out, r)
	}
	return out
}

func TestDetails(t *testing.T) {
	var asked *costexplorer.GetCostAndUsageInput
	s := &CESource{exclude: []string{"Tax"}, client: costFunc(func(in *costexplorer.GetCostAndUsageInput) (*costexplorer.GetCostAndUsageOutput, error) {
		asked = in
		return &costexplorer.GetCostAndUsageOutput{ResultsByTime: bill(
			map[string]float64{"EUW2-BoxUsage:m5.large": 10, "NatGateway-Bytes": 50, "DataTransfer-Out-Bytes": 9, "Same": 4},
			map[string]float64{"EUW2-BoxUsage:m5.large": 110, "NatGateway-Bytes": 20, "DataTransfer-Out-Bytes": 10, "Same": 4, "USE1-New": 40},
		)}, nil
	})}
	parts, err := s.Details(context.Background(), "Amazon EC2", spikeDay.Add(5*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// What fell, stayed or barely moved is left out.
	if got, want := fmt.Sprintf("%+v", parts), "[{Usage:BoxUsage:m5.large Region:eu-west-2 USD:110 NormalUSD:10} {Usage:New Region:us-east-1 USD:40 NormalUSD:0}]"; got != want {
		t.Errorf("parts = %s\nwant    %s", got, want)
	}
	if p := asked.TimePeriod; *p.Start != "2026-07-01" || *p.End != "2026-07-09" {
		t.Errorf("asked for %s to %s", *p.Start, *p.End)
	}
	if f := asked.Filter; len(f.And) != 2 || f.And[0].Dimensions.Values[0] != "Amazon EC2" || f.And[1].Not.Dimensions.Values[0] != "Tax" {
		t.Errorf("filter = %+v", f)
	}
}

func TestDetails_RequestsAreBounded(t *testing.T) {
	calls := 0
	s := &CESource{client: costFunc(func(*costexplorer.GetCostAndUsageInput) (*costexplorer.GetCostAndUsageOutput, error) {
		calls++
		return &costexplorer.GetCostAndUsageOutput{NextPageToken: aws.String("more")}, nil
	})}
	if _, err := s.Details(context.Background(), "X", spikeDay); err == nil || calls != maxPages {
		t.Errorf("%d requests, err %v", calls, err)
	}

	// The charge-type filter is given up on, the service never is.
	calls = 0
	s = &CESource{exclude: []string{"Odd"}, client: costFunc(func(in *costexplorer.GetCostAndUsageInput) (*costexplorer.GetCostAndUsageOutput, error) {
		if calls++; in.Filter.And != nil {
			return nil, &smithy.GenericAPIError{Code: "ValidationException"}
		}
		if in.Filter.Dimensions.Values[0] != "X" {
			t.Error("asked about every service")
		}
		return nil, errors.New("down")
	})}
	if _, err := s.Details(context.Background(), "X", spikeDay); err == nil || calls != 2 {
		t.Errorf("%d requests, err %v", calls, err)
	}
}

func TestSplitRegion(t *testing.T) {
	for _, tt := range [][4]string{
		{"Amazon EC2", "APS3-NatGateway-Bytes", "NatGateway-Bytes", "ap-south-1"},
		{"Amazon EC2", "EU-BoxUsage", "BoxUsage", "eu-west-1"},
		{"Amazon CloudFront", "EU-DataTransfer-Out-Bytes", "EU-DataTransfer-Out-Bytes", ""},
		{"AWS Lambda", "Lambda-GB-Second", "Lambda-GB-Second", ""},
		{"Amazon EC2", "EUW2", "EUW2", ""},
	} {
		if u, r := splitRegion(tt[0], tt[1]); u != tt[2] || r != tt[3] {
			t.Errorf("%s: %q in %q", tt[1], u, r)
		}
	}
}
