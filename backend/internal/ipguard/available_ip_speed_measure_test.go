package ipguard

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDownloadThroughputBoundsSampleAndReportsSpeed(t *testing.T) {
	payload := bytes.Repeat([]byte{0x5a}, 4<<20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	result, err := downloadThroughput(context.Background(), server.Client().Transport, server.URL, 2<<20)
	if err != nil {
		t.Fatalf("bounded download failed: %v", err)
	}
	if result.SpeedMiBs <= 0 {
		t.Fatalf("speed should be positive: %#v", result)
	}
	if result.Duration <= 0 {
		t.Fatalf("duration should be recorded: %#v", result)
	}
}

func TestDownloadThroughputRejectsTinySample(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(bytes.Repeat([]byte{0x33}, 256<<10))
	}))
	defer server.Close()

	if _, err := downloadThroughput(context.Background(), server.Client().Transport, server.URL, 4<<20); err == nil {
		t.Fatal("a sub-megabyte sample must not count as a successful speed test")
	}
}

func TestDownloadThroughputRejectsHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	defer server.Close()

	if _, err := downloadThroughput(context.Background(), server.Client().Transport, server.URL, 2<<20); err == nil {
		t.Fatal("HTTP error status must fail the speed test")
	}
}
