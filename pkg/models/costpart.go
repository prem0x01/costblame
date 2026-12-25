package models

import (
	"regexp"
	"strings"
)

// CostPart is one line of what a service cost on a spike's day, next to what
// that line usually costs.
type CostPart struct {
	Usage     string  `json:"usage"` // the provider's usage type, without its region code
	Region    string  `json:"region,omitempty"`
	USD       float64 `json:"amount_usd"`
	NormalUSD float64 `json:"normal_usd"`
}

// ExtraUSD is how much more than usual it cost.
func (p CostPart) ExtraUSD() float64 { return p.USD - p.NormalUSD }

// CostDetails is what is known about a spike beyond its total.
type CostDetails struct {
	Parts     []CostPart // biggest rise first
	Narrative Narrative  // written for the spike itself, when no deploy explains it
}

// usageNames puts AWS usage types in words. The first match wins; anything else
// is shown as AWS spells it.
var usageNames = []struct {
	re   *regexp.Regexp
	name string
}{
	{regexp.MustCompile(`^BoxUsage:(.+)$`), "Instance hours, $1"},
	{regexp.MustCompile(`^SpotUsage:(.+)$`), "Spot instance hours, $1"},
	{regexp.MustCompile(`^InstanceUsage:(.+)$`), "Instance hours, $1"},
	{regexp.MustCompile(`^Multi-AZUsage:(.+)$`), "Multi-AZ instance hours, $1"},
	{regexp.MustCompile(`^NodeUsage:(.+)$`), "Node hours, $1"},
	{regexp.MustCompile(`^EBS:VolumeUsage(?:\.(.+))?$`), "Disk storage, $1"},
	{regexp.MustCompile(`^EBS:SnapshotUsage`), "Disk snapshots"},
	{regexp.MustCompile(`^NatGateway-Bytes$`), "Data through NAT gateways"},
	{regexp.MustCompile(`^NatGateway-Hours$`), "NAT gateway hours"},
	{regexp.MustCompile(`^Lambda-GB-Second`), "Compute time (memory x duration)"},
	{regexp.MustCompile(`^Lambda-Provisioned-Concurrency`), "Provisioned concurrency"},
	{regexp.MustCompile(`^Lambda-Provisioned-GB-Second`), "Compute time on provisioned concurrency"},
	{regexp.MustCompile(`^Fargate-vCPU-Hours`), "Fargate CPU time"},
	{regexp.MustCompile(`^Fargate-GB-Hours`), "Fargate memory"},
	{regexp.MustCompile(`^LoadBalancerUsage$`), "Load balancer hours"},
	{regexp.MustCompile(`^LCUUsage$`), "Load balancer traffic"},
	{regexp.MustCompile(`^ReadRequestUnits$`), "Read requests"},
	{regexp.MustCompile(`^WriteRequestUnits$`), "Write requests"},
	{regexp.MustCompile(`^DataTransfer-Out-Bytes$`), "Data sent to the internet"},
	{regexp.MustCompile(`^[A-Z]{2}-DataTransfer-Out-Bytes$`), "Data sent to visitors"}, // CloudFront, by continent
	{regexp.MustCompile(`^[A-Z]{2}-Requests-`), "Requests"},
	{regexp.MustCompile(`^RDS:StorageIOUsage$`), "Database reads and writes"},
	{regexp.MustCompile(`^DataTransfer-Regional-Bytes$`), "Data between availability zones"},
	{regexp.MustCompile(`-AWS-Out-Bytes$`), "Data sent to another region"},
	{regexp.MustCompile(`^TimedStorage`), "Storage"},
	{regexp.MustCompile(`^Requests?(-|$)`), "Requests"},
}

// Label is the usage in words.
func (p CostPart) Label() string {
	for _, n := range usageNames {
		if m := n.re.FindStringSubmatchIndex(p.Usage); m != nil {
			return strings.TrimSuffix(string(n.re.ExpandString(nil, n.name, p.Usage, m)), ", ")
		}
	}
	return p.Usage
}
