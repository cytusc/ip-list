package ipguard

import (
	"context"
	"net/netip"
	"testing"
	"time"
)

type fakePingResponder struct {
	answers map[string]bool
}

func (f fakePingResponder) ping(_ context.Context, ip netip.Addr, _ time.Duration) bool {
	return f.answers[ip.String()]
}

func (fakePingResponder) close() error { return nil }

func TestFilterPingResponses(t *testing.T) {
	ips := []netip.Addr{
		netip.MustParseAddr("192.0.2.1"),
		netip.MustParseAddr("192.0.2.2"),
		netip.MustParseAddr("192.0.2.3"),
		netip.MustParseAddr("192.0.2.4"),
	}
	got := filterPingResponses(context.Background(), ips, time.Millisecond, 2, fakePingResponder{
		answers: map[string]bool{"192.0.2.1": true, "192.0.2.3": true},
	})
	if len(got) != 2 {
		t.Fatalf("unexpected ping filter result: %v", got)
	}
	seen := map[netip.Addr]bool{}
	for _, ip := range got {
		seen[ip] = true
	}
	if !seen[ips[0]] || !seen[ips[2]] {
		t.Fatalf("unexpected passing IPs: %v", got)
	}
}

func TestFilterPingResponsesCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ips := []netip.Addr{netip.MustParseAddr("192.0.2.1")}
	if got := filterPingResponses(ctx, ips, time.Millisecond, 1, fakePingResponder{}); len(got) != 0 {
		t.Fatalf("cancelled ping filter returned %v", got)
	}
}
