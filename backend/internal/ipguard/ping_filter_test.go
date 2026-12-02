package ipguard

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"
)

type fakePingResponder struct {
	answers map[string]bool
	err     error
}

type blockingPingResponder struct {
	started chan struct{}
	release chan struct{}
}

func (responder blockingPingResponder) ping(ctx context.Context, _ netip.Addr, _ time.Duration) (bool, error) {
	responder.started <- struct{}{}
	select {
	case <-responder.release:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func TestPingConcurrencyIndependentOfNodeDefault(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	responder := blockingPingResponder{started: make(chan struct{}, 100), release: make(chan struct{})}
	defer close(responder.release)
	ips := make([]netip.Addr, 100)
	for index := range ips {
		ips[index] = netip.AddrFrom4([4]byte{192, 0, 2, byte(index)})
	}
	done := make(chan error, 1)
	go func() {
		_, err := filterPingResponses(ctx, ips, time.Second, 100, responder)
		done <- err
	}()
	for range asnPingConcurrency {
		select {
		case <-responder.started:
		case <-ctx.Done():
			t.Fatal("Ping workers were limited by node connectivity concurrency")
		}
	}
	select {
	case <-responder.started:
		t.Fatal("Ping workers exceeded the batch concurrency limit")
	default:
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("cancellation returned %v", err)
	}
}

func (f fakePingResponder) ping(_ context.Context, ip netip.Addr, _ time.Duration) (bool, error) {
	return f.answers[ip.String()], f.err
}

func TestPingDeadPrefixStats(t *testing.T) {
	var allA, allB, partial []netip.Addr
	for i := 0; i < 256; i++ {
		allA = append(allA, netip.AddrFrom4([4]byte{192, 0, 2, byte(i)}))
		allB = append(allB, netip.AddrFrom4([4]byte{198, 51, 100, byte(i)}))
	}
	partial = append(partial, allA[:255]...)
	if got := pingDeadPrefixStats(append(allA, allB...), []netip.Addr{allA[0], allB[0]}); len(got) != 0 {
		t.Fatalf("blocks with a response must not be dead: %v", got)
	}
	if got := pingDeadPrefixStats(allA, nil); len(got) != 1 || got[0] != "192.0.2.0/24" {
		t.Fatalf("complete unanswered block not marked: %v", got)
	}
	if got := pingDeadPrefixStats(partial, nil); len(got) != 0 {
		t.Fatalf("partial block must not be marked: %v", got)
	}
	if got := pingDeadPrefixStats(append(allA, allB...), []netip.Addr{allB[0]}); len(got) != 1 || got[0] != "192.0.2.0/24" {
		t.Fatalf("only unanswered block should be dead: %v", got)
	}
}

func TestFilterPingResponses(t *testing.T) {
	ips := []netip.Addr{
		netip.MustParseAddr("192.0.2.1"),
		netip.MustParseAddr("192.0.2.2"),
		netip.MustParseAddr("192.0.2.3"),
		netip.MustParseAddr("192.0.2.4"),
	}
	got, err := filterPingResponses(context.Background(), ips, time.Millisecond, 2, fakePingResponder{
		answers: map[string]bool{"192.0.2.1": true, "192.0.2.3": true},
	})
	if err != nil || len(got) != 2 {
		t.Fatalf("unexpected ping filter result: %v, %v", got, err)
	}
	seen := map[netip.Addr]bool{}
	for _, ip := range got {
		seen[ip] = true
	}
	if !seen[ips[0]] || !seen[ips[2]] {
		t.Fatalf("unexpected passing IPs: %v", got)
	}
}

func TestFilterPingResponsesSkipsIPv6(t *testing.T) {
	ips := []netip.Addr{netip.MustParseAddr("::1"), netip.MustParseAddr("::ffff:192.0.2.1"), netip.MustParseAddr("192.0.2.1")}
	got, err := filterPingResponses(context.Background(), ips, time.Millisecond, 2, fakePingResponder{
		answers: map[string]bool{"::1": true, "::ffff:192.0.2.1": true, "192.0.2.1": true},
	})
	if err != nil || len(got) != 1 || got[0] != ips[2] {
		t.Fatalf("IPv6 entered ping results: %v, %v", got, err)
	}
}

func TestFilterPingResponsesCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ips := []netip.Addr{netip.MustParseAddr("192.0.2.1")}
	if got, err := filterPingResponses(ctx, ips, time.Millisecond, 1, fakePingResponder{}); len(got) != 0 || err != context.Canceled {
		t.Fatalf("cancelled ping filter returned %v, %v", got, err)
	}
}

func TestFilterPingResponsesSocketError(t *testing.T) {
	ips := []netip.Addr{netip.MustParseAddr("192.0.2.1")}
	got, err := filterPingResponses(context.Background(), ips, time.Millisecond, 1, fakePingResponder{err: net.ErrClosed})
	if len(got) != 0 || err != net.ErrClosed {
		t.Fatalf("unusable ICMP socket must not look like a silent address: %v, %v", got, err)
	}
}
