package main

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"ipguard/backend/internal/ipguard"
)

func TestURLTestSelectionPairs(t *testing.T) {
	ip := netip.MustParseAddr("192.0.2.1")
	tests := []struct {
		name      string
		pings     [3]float64
		urlTests  [3]int
		wantPair  urlTestPair
		wantCount int
		wantMatch bool
	}{
		{"43 and 63 with one failed URLTest", [3]float64{43, 43, 43}, [3]int{63, 0, 63}, urlTestPair{43, 63}, 2, true},
		{"60 and 300", [3]float64{60, 60, 60}, [3]int{300, 300, 300}, urlTestPair{60, 300}, 3, false},
		{"one lucky pair", [3]float64{60, 60, 60}, [3]int{63, 310, 300}, urlTestPair{60, 300}, 3, false},
		{"inclusive absolute gap and ping limit", [3]float64{50, 50, 50}, [3]int{10, 10, 10}, urlTestPair{50, 10}, 3, true},
		{"low gap but slow ping", [3]float64{207, 207, 207}, [3]int{241, 241, 241}, urlTestPair{207, 241}, 3, false},
		{"ping just above HK limit", [3]float64{50.01, 50.01, 50.01}, [3]int{60, 60, 60}, urlTestPair{50.01, 60}, 3, false},
		{"above 40 ms", [3]float64{49.9, 49.9, 49.9}, [3]int{90, 90, 90}, urlTestPair{49.9, 90}, 3, false},
		{"no complete pair", [3]float64{45, 0, 0}, [3]int{}, urlTestPair{}, 0, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			round := 0
			ping := func(target netip.Addr) (float64, bool, error) {
				if target != ip {
					t.Fatalf("wrong ping target: %s", target)
				}
				delay := test.pings[round]
				round++
				return delay, delay > 0, nil
			}
			urlTest := func(_ context.Context) (int, error) {
				if test.pings[round-1] == 0 {
					t.Fatal("URLTest ran without a matching Ping")
				}
				delay := test.urlTests[round-1]
				if delay == 0 {
					return 0, errors.New("timeout")
				}
				return delay, nil
			}
			pair, count := measureURLTestPairs(ip, ping, urlTest)
			matched := pair.closeToPing(ipguard.URLTestLimits("HK", "", ""))
			if pair != test.wantPair || count != test.wantCount || matched != test.wantMatch {
				t.Fatalf("pair=%+v count=%d selected=%t", pair, count, matched)
			}
		})
	}
}

func TestURLTestLimits(t *testing.T) {
	for _, test := range []struct {
		country, region, city string
		wantPing, wantGap     float64
	}{
		{" hk ", "", "", 50, 40}, {"MO", "", "", 50, 40}, {"TW", "", "", 60, 40},
		{"JP", "", "", 70, 40}, {"KR", "", "", 70, 40}, {"SG", "", "", 80, 40},
		{"MY", "", "", 100, 40}, {"TH", "", "", 100, 40}, {"FR", "", "", 200, 40},
		{"GB", "", "", 200, 60}, {" gb ", "", "", 200, 60},
		{"US", "", "", 160, 40}, {"US", "unknown", "", 160, 40},
		{"US", "CA", "", 160, 130}, {"US", "", "Los Angeles", 160, 130},
		{"US", " IL ", "", 180, 40}, {"US", "Virginia", "Ashburn", 200, 40},
	} {
		ping, gap := ipguard.URLTestLimits(test.country, test.region, test.city)
		if ping != test.wantPing || gap != test.wantGap {
			t.Errorf("%+v: got ping=%v gap=%v", test, ping, gap)
		}
		if !(urlTestPair{ping, ping + gap}).closeToPing(ping, gap) ||
			(urlTestPair{ping + 0.01, ping + 35}).closeToPing(ping, gap) ||
			(urlTestPair{ping - 0.01, ping + gap}).closeToPing(ping, gap) {
			t.Errorf("incorrect selection at limits for %+v", test)
		}
	}
}
