package ipguard

import (
	"net/netip"
	"testing"
)

func fullBlockResults(prefix string, successFirst bool) []scanResult {
	block, _ := netip.ParsePrefix(prefix)
	results := make([]scanResult, 0, 256)
	for ip := block.Addr(); block.Contains(ip); ip = ip.Next() {
		status := "failed"
		if successFirst && ip == block.Addr() {
			status = "success"
		}
		results = append(results, scanResult{IP: ip.String(), Status: status})
	}
	return results
}

func TestDeadPrefixStatsOnlyMarksCompleteFailedBlocks(t *testing.T) {
	job := scanJob{
		Status:    "completed",
		Total:     512,
		Completed: 512,
		Success:   1,
		Protocol:  "grpc",
		Results: append(
			fullBlockResults("192.0.2.0/24", false),
			fullBlockResults("198.51.100.0/24", true)...,
		),
	}
	dead, recovered := deadPrefixStats(job)
	if len(dead) != 1 || dead[0] != "192.0.2.0/24" {
		t.Fatalf("dead = %v, want [192.0.2.0/24]", dead)
	}
	if len(recovered) != 1 || recovered[0] != "198.51.100.0/24" {
		t.Fatalf("recovered = %v, want [198.51.100.0/24]", recovered)
	}

	job.Results = fullBlockResults("198.51.100.0/24", true)
	job.Total, job.Completed = 255, 255
	job.Results = job.Results[:len(job.Results)-1]
	if dead, _ := deadPrefixStats(job); len(dead) != 0 {
		t.Fatalf("partial block must not be marked dead: %v", dead)
	}
}

func TestDeadPrefixStatsSkipsNodeWideFailure(t *testing.T) {
	job := scanJob{
		Status:    "completed",
		Total:     256,
		Completed: 256,
		Success:   0,
		Results:   fullBlockResults("192.0.2.0/24", false),
	}
	if dead, recovered := deadPrefixStats(job); len(dead) != 0 || len(recovered) != 0 {
		t.Fatalf("zero-success round must not mark blocks: dead=%v recovered=%v", dead, recovered)
	}
}

func TestExcludePingDeadBlocksKeepsPartialBlocks(t *testing.T) {
	deadBlock := netip.MustParsePrefix("192.0.2.0/24")
	partial := netip.MustParsePrefix("198.51.100.0/24")
	ips := []netip.Addr{
		deadBlock.Addr(),
		deadBlock.Addr().Next(),
		partial.Addr(),
		partial.Addr().Next(),
	}
	got := excludePingDeadBlocks(ips, []string{deadBlock.String()})
	if len(got) != 2 || got[0] != partial.Addr() || got[1] != partial.Addr().Next() {
		t.Fatalf("got %v, want the two addresses in the responsive block", got)
	}
}

func TestScanTargetsExcludingBlocksRemovesDead24(t *testing.T) {
	total, targets, err := scanTargetsExcludingBlocks(
		[]string{"192.0.2.0/23"},
		nil,
		[]string{"192.0.2.0/24"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if total != 256 {
		t.Fatalf("total = %d, want 256", total)
	}
	for ip := range targets {
		if ip.Is4() && ip.As4()[2] == 2 {
			t.Fatalf("dead block leaked target %s", ip)
		}
	}
}

func TestGRPCInconclusiveDoesNotDisablePrefix(t *testing.T) {
	job := scanJob{Status: "completed", Total: 512, Completed: 512, Success: 1,
		Results: append(fullBlockResults("192.0.2.0/24", false), fullBlockResults("198.51.100.0/24", true)...)}
	job.Results[3].Status = "inconclusive"
	dead, recovered := deadPrefixStats(job)
	if len(dead) != 0 || len(recovered) != 1 || recovered[0] != "198.51.100.0/24" {
		t.Fatalf("inconclusive is not negative prefix evidence: dead=%v recovered=%v", dead, recovered)
	}
}
