package ipguard

import (
	"context"
	"net/netip"
	"slices"
	"testing"
	"time"
)

func TestScanPressure(t *testing.T) {
	var pressure scanPressure
	for _, tc := range []struct {
		cpu, load float64
		wait      time.Duration
		want      int
	}{
		{.75, 0, 0, 2}, {.9, 0, 0, 1}, {0, 1, 0, 2}, {0, 2, 0, 1},
		{0, 0, 250 * time.Millisecond, 2}, {0, 0, time.Second, 1}, {.74, .9, 0, 4},
	} {
		pressure.level.Store(pressureLevel(tc.cpu, tc.load, tc.wait))
		if pressure.limit(4) != tc.want || pressure.limit(1) != 1 {
			t.Fatalf("load=%+v limit=%d", tc, pressure.limit(4))
		}
	}
}

func TestDNSBackgroundRotation(t *testing.T) {
	original := []dnsCandidate{{IP: "d"}, {IP: "c"}, {IP: "b"}, {IP: "a"}, {IP: "g"}, {IP: "f"}, {IP: "e"}, {IP: "g"}, {IP: "h"}}
	cursor := ""
	for _, want := range []string{"e", "f", "g", "h", "e"} {
		items := slices.Clone(original)
		rotateNodeChecks(items, cursor)
		counts := map[string]int{}
		for i, item := range items {
			if i < 4 && item.IP != original[i].IP {
				t.Fatal("changed first group")
			}
			counts[item.IP]++
			counts[original[i].IP]--
		}
		for ip, n := range counts {
			if n != 0 {
				t.Fatalf("%s count changed by %d", ip, n)
			}
		}
		cursor = items[4].IP
		if cursor != want {
			t.Fatalf("rotation got %s want %s", cursor, want)
		}
	}
}

func TestDNSBackgroundDrainsInFlightGroup(t *testing.T) {
	items := []dnsCandidate{{IP: "1.1.1.1"}, {IP: "8.8.8.8"}, {IP: "9.9.9.9"}, {IP: "8.8.4.4"}, {IP: "1.0.0.1"}}
	release := time.Now().Add(750 * time.Millisecond)
	_, completed, unfinished := dnsCheckNodesBudget(context.Background(), make([]map[string]any, 6), items,
		func(context.Context, map[string]any, netip.Addr) (*certificateCheck, error) {
			time.Sleep(time.Until(release))
			return &certificateCheck{Status: "passed"}, nil
		}, time.Second, func(int, float64) {})
	if completed != 4 || unfinished != 1 || len(items[4].HealthAttempts) != 0 {
		t.Fatalf("completed=%d unfinished=%d fifth attempts=%d", completed, unfinished, len(items[4].HealthAttempts))
	}
}
