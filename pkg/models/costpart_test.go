package models

import "testing"

func TestCostPart_Label(t *testing.T) {
	for in, want := range map[string]string{
		"BoxUsage:m5.large": "Instance hours, m5.large", "NatGateway-Bytes": "Data through NAT gateways",
		"EBS:VolumeUsage": "Disk storage", "EBS:VolumeUsage.gp3": "Disk storage, gp3",
		"Lambda-GB-Second-ARM": "Compute time (memory x duration)", "Requests-Tier1": "Requests", "RequestsOdd": "RequestsOdd", "": "",
	} {
		if got := (CostPart{Usage: in}).Label(); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
