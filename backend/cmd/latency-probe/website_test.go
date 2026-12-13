package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"ipguard/backend/internal/websiteprobe"
)

func TestWebsiteRetryPreservesForbidden(t *testing.T) {
	ok := websiteprobe.Result{Success: true, HTTPStatus: http.StatusOK}
	forbidden := websiteprobe.Result{HTTPStatus: http.StatusForbidden, ErrorKind: "http"}
	for _, tc := range []struct {
		name  string
		first websiteprobe.Result
		want  websiteprobe.Result
		calls int
	}{
		{"403 followed by 200", forbidden, forbidden, 1},
		{"timeout followed by 200", websiteprobe.Result{ErrorKind: "timeout"}, ok, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			got := checkWebsiteWithRetry(context.Background(), func() websiteprobe.Result {
				calls++
				if calls == 1 {
					return tc.first
				}
				return ok
			})
			if got != tc.want || calls != tc.calls {
				t.Fatalf("reported %+v after %d requests, want %+v after %d", got, calls, tc.want, tc.calls)
			}
		})
	}
}

func TestWebsiteRetryCanceledDoesNotIssueSecondCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	got := checkWebsiteWithRetry(ctx, func() websiteprobe.Result {
		calls++
		cancel()
		return websiteprobe.Result{ErrorKind: "connection"}
	})
	if calls != 1 || got.ErrorKind != "connection" {
		t.Fatal("cancellation should stop the measurement retry")
	}
}

type websiteTestTransport func(*http.Request) (*http.Response, error)

func (f websiteTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

const testWebsiteSecret = "SENSITIVE-DO-NOT-LOG"

// No network sockets: run the same producer, streaming batcher and HTTP encoding
// used by the probe; substitute only the target measurement and API transport.
func websiteTestRound(t *testing.T, ctx context.Context, n, certificateAt int, handle func(*http.Request, []websiteprobe.Result) (*http.Response, error)) error {
	t.Helper()
	ips := make([]string, n)
	for i := range ips {
		ips[i] = fmt.Sprintf("192.0.2.%d", i+1)
	}
	const endpoint = "https://controller.invalid"
	cfg := settings{Concurrency: 1, Website: &websiteprobe.Task{IPs: ips, URL: "https://example.invalid/" + testWebsiteSecret}}
	client := &http.Client{Transport: websiteTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.String() != endpoint+"/api/probe-agent/results" || r.Header.Get("Authorization") != "Bearer "+testWebsiteSecret ||
			r.Header.Get("X-Probe-Features") != "tcp-ping-v1,website-https-v1" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" {
			t.Fatal("unexpected reporting endpoint, method or headers")
		}
		defer r.Body.Close()
		var input struct {
			Items []websiteprobe.Result `json:"website_results"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Items) == 0 {
			t.Fatal("invalid or empty reporting payload")
		}
		return handle(r, input.Items)
	})}
	return runWebsiteRound(ctx, client, endpoint, testWebsiteSecret, cfg, func(_ context.Context, ip string) websiteprobe.Result {
		item := websiteprobe.Result{IP: ip, URL: cfg.Website.URL, Success: true, HTTPStatus: 200}
		if certificateAt > 0 && ip == ips[certificateAt-1] {
			item.Success, item.HTTPStatus, item.ErrorKind = false, 0, "certificate"
		}
		return item
	})
}

func websiteTestResponse(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func checkWebsiteTestSummary(t *testing.T, err error, labels ...string) {
	t.Helper()
	if err == nil || strings.Contains(err.Error(), testWebsiteSecret) || strings.Contains(err.Error(), "example.invalid") {
		t.Fatal("missing or unsanitized reporting summary")
	}
	for _, label := range labels {
		if !strings.Contains(err.Error(), label) {
			t.Errorf("summary %q missing %q", err, label)
		}
	}
}

func TestWebsiteReportContinuesAfterBatchFailureWithoutReplay(t *testing.T) {
	var sizes []int
	next := 1
	err := websiteTestRound(t, context.Background(), 70, 35, func(_ *http.Request, items []websiteprobe.Result) (*http.Response, error) {
		sizes = append(sizes, len(items))
		for _, item := range items {
			if item.IP != fmt.Sprintf("192.0.2.%d", next) {
				t.Fatalf("target out of order, repeated, or missing at %d", next)
			}
			next++
		}
		switch len(sizes) {
		case 1:
			return websiteTestResponse(422, testWebsiteSecret)
		case 2:
			if items[len(items)-1].ErrorKind != "certificate" {
				t.Fatal("certificate no longer flushed immediately")
			}
		case 3:
			return nil, errors.New(testWebsiteSecret)
		}
		return websiteTestResponse(200, fmt.Sprintf(`{"saved":%d}`, len(items)))
	})
	if !reflect.DeepEqual(sizes, []int{32, 3, 32, 3}) || next != 71 {
		t.Fatalf("unexpected partition or extra traffic: batches=%v next=%d", sizes, next)
	}
	checkWebsiteTestSummary(t, err, "4 批/70 条", "服务端确认 6 条", "尝试未确认 64 条", "未尝试 0 条", "HTTP_422:1", "transport:1")
}

func TestWebsiteReportStopsOnControlPlaneAuthFailure(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			calls := 0
			err := websiteTestRound(t, context.Background(), 70, 0, func(_ *http.Request, items []websiteprobe.Result) (*http.Response, error) {
				calls++
				if calls == 1 {
					return websiteTestResponse(200, fmt.Sprintf(`{"saved":%d}`, len(items)))
				}
				return websiteTestResponse(status, testWebsiteSecret)
			})
			if calls != 2 {
				t.Fatalf("made %d calls", calls)
			}
			checkWebsiteTestSummary(t, err, "2 批/64 条", "服务端确认 32 条", "尝试未确认 32 条", "未尝试 6 条", fmt.Sprintf("HTTP_%d:1", status))
		})
	}
}

func TestWebsiteReportCancellationClosesRound(t *testing.T) {
	for _, before := range []bool{false, true} {
		t.Run(fmt.Sprintf("before=%v", before), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if before {
				cancel()
			}
			calls := 0
			err := websiteTestRound(t, ctx, 70, 0, func(r *http.Request, _ []websiteprobe.Result) (*http.Response, error) {
				calls++
				cancel()
				if !errors.Is(r.Context().Err(), context.Canceled) {
					t.Fatal("round cancellation did not reach the active request")
				}
				return nil, context.Canceled
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("not a cancellation: %v", err)
			}
			if before {
				if calls != 0 {
					t.Fatalf("sent %d requests after cancellation", calls)
				}
				checkWebsiteTestSummary(t, err, "0 批/0 条", "未尝试 70 条")
			} else {
				if calls != 1 {
					t.Fatalf("sent %d requests", calls)
				}
				checkWebsiteTestSummary(t, err, "1 批/32 条", "尝试未确认 32 条", "未尝试 38 条")
			}
		})
	}
}

func TestWebsiteReportValidatesAcknowledgements(t *testing.T) {
	for _, tc := range []struct {
		body, why string
		confirmed int
	}{
		{`{"saved":15}`, "partial_ack", 16}, {`{"saved":0}`, "partial_ack", 1},
		{`{}`, "invalid_ack", 1}, {`{"saved":33}`, "invalid_ack", 1}, {`{"saved":-1}`, "invalid_ack", 1},
		{`{"saved":1}trailing`, "invalid_ack", 1}, {strings.Repeat(" ", 4097) + testWebsiteSecret, "invalid_ack", 1},
		{`{"saved":32}`, "", 33},
	} {
		calls := 0
		err := websiteTestRound(t, context.Background(), 33, 0, func(_ *http.Request, _ []websiteprobe.Result) (*http.Response, error) {
			calls++
			if calls == 1 {
				return websiteTestResponse(200, tc.body)
			}
			return websiteTestResponse(200, `{"saved":1}`)
		})
		if calls != 2 {
			t.Fatalf("made %d calls", calls)
		}
		if tc.why == "" {
			if err != nil {
				t.Fatal(err)
			}
		} else {
			checkWebsiteTestSummary(t, err, tc.why, fmt.Sprintf("服务端确认 %d 条", tc.confirmed), fmt.Sprintf("尝试未确认 %d 条", 33-tc.confirmed), "未尝试 0 条")
		}
	}
}

func TestWebsiteSkipsUnsupportedTargets(t *testing.T) {
	cfg := settings{Website: &websiteprobe.Task{IPs: []string{"::1", "::ffff:192.0.2.1", "invalid"}}}
	err := runWebsiteRound(context.Background(), nil, "", "", cfg, func(context.Context, string) websiteprobe.Result {
		t.Error("unsupported target reached HTTPS check")
		return websiteprobe.Result{}
	})
	if err != nil {
		t.Fatal(err)
	}
}
