package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"ipguard/backend/internal/ipguard"
)

func TestURLTestBatch(t *testing.T) {
	sample := ipguard.URLTestSample{IP: "192.0.2.1", Ping: 43, Delay: 63}
	reported := make(chan bool, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer test" || r.URL.Query().Get("protocol") != "vmess" {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/claim":
			if len(reported) == 0 {
				json.NewEncoder(w).Encode(ipguard.URLTestTask{Batch: "batch", Interface: "eth0",
					Targets: []ipguard.URLTestTarget{{IP: sample.IP, Node: "vmess://template"}}})
			} else {
				json.NewEncoder(w).Encode(ipguard.URLTestTask{})
			}
		case "/results":
			var report ipguard.URLTestReport
			if json.NewDecoder(r.Body).Decode(&report) != nil || report.Batch != "batch" ||
				len(report.Samples) != 1 || report.Samples[0] != sample || len(reported) != 0 {
				w.WriteHeader(422)
				return
			}
			reported <- true
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	measure := func(task ipguard.URLTestTask) ([]ipguard.URLTestSample, error) {
		if task.Interface != "eth0" || len(task.Targets) != 1 || task.Targets[0].IP != sample.IP || task.Targets[0].Node != "vmess://template" {
			t.Fatal("invalid task")
		}
		return []ipguard.URLTestSample{sample}, nil
	}
	for _, want := range []time.Duration{5 * time.Second, time.Minute} {
		delay, err := runURLTestBatch(server.Client(), server.URL+"/", "test", "vmess", measure)
		if err != nil || delay != want || len(reported) != 1 {
			t.Fatalf("delay=%v err=%v reported=%d", delay, err, len(reported))
		}
	}
}

func TestURLTestReportRetry(t *testing.T) {
	if !retryableReportError(context.DeadlineExceeded) || retryableReportError(context.Canceled) {
		t.Fatal("only a deadline should retry among context errors")
	}
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusConflict} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var reports []ipguard.URLTestReport
			claims, measurements := 0, 0
			sample := ipguard.URLTestSample{IP: "192.0.2.1", Ping: 20, Delay: 40}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/claim" {
					claims++
					json.NewEncoder(w).Encode(ipguard.URLTestTask{Batch: "original", Targets: []ipguard.URLTestTarget{{IP: sample.IP, Node: "vmess://template"}}})
					return
				}
				var report ipguard.URLTestReport
				if r.URL.Path != "/results" || json.NewDecoder(r.Body).Decode(&report) != nil {
					t.Error("invalid report")
				}
				reports = append(reports, report)
				if len(reports) == 1 {
					w.WriteHeader(status)
				}
			}))
			client := server.Client()
			client.Timeout = time.Second
			_, err := runURLTestBatch(client, server.URL+"/", "test", "vmess", func(ipguard.URLTestTask) ([]ipguard.URLTestSample, error) {
				measurements++
				return []ipguard.URLTestSample{sample}, nil
			})
			server.Close()
			want := 2
			if status == http.StatusConflict {
				want = 1
			}
			if claims != 1 || measurements != 1 || len(reports) != want || (err != nil) != (status == http.StatusConflict) {
				t.Fatalf("claims=%d measurements=%d reports=%d err=%v", claims, measurements, len(reports), err)
			}
			for _, report := range reports {
				if report.Batch != "original" || len(report.Samples) != 1 || report.Samples[0] != sample {
					t.Fatal("report changed on retry")
				}
			}
		})
	}
}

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
