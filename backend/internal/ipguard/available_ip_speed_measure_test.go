package ipguard

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDownloadThroughputBoundsSampleAndReportsSpeed(t *testing.T) {
	payload := bytes.Repeat([]byte{0x5a}, 4<<20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	result, err := downloadThroughput(context.Background(), server.Client().Transport, server.URL, 2<<20-7)
	if err != nil {
		t.Fatalf("bounded download failed: %v", err)
	}
	if result.bytesRead != 2<<20-7 || result.SpeedMiBs <= 0 {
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

func TestEntryQualityFallback(t *testing.T) {
	var until [2]time.Time
	var m QualityMeasurements
	var used int64
	m.sampleDownloads(&until, func(url string, limit int64) (availableIPSpeedResult, error) {
		if url == availableIPSpeedTestURL {
			return availableIPSpeedResult{status: 429, retryAfter: "600"}, errors.New("secret")
		}
		used += limit
		return availableIPSpeedResult{status: 206, bytesRead: limit, SpeedMiBs: 4}, nil
	})
	if len(m.Attempts) != 4 || m.Attempts[0].Status != 429 || m.Attempts[1].Source != "datapacket" || used != 96<<20 || time.Until(until[0]) < 599*time.Second {
		t.Fatal(m, used, until)
	}
	m = QualityMeasurements{SpeedOnly: true}
	m.sampleDownloads(&until, func(url string, limit int64) (availableIPSpeedResult, error) {
		if url != availableIPSpeedTestFallbackURL {
			t.Fatal(url)
		}
		return availableIPSpeedResult{status: 200, bytesRead: limit, SpeedMiBs: 4}, nil
	})
	if got, ok := m.summarize(); !ok || got.Downloads != 3 || got.Speed != 4 || m.Attempts[0].Reason != "cooldown" {
		t.Fatal(got, m)
	}
	m.Attempts[0].Reason = "secret"
	if _, ok := m.summarize(); ok {
		t.Fatal("accepted arbitrary diagnostic")
	}
	m = QualityMeasurements{}
	until = [2]time.Time{}
	m.sampleDownloads(&until, func(url string, limit int64) (availableIPSpeedResult, error) {
		if url == availableIPSpeedTestURL {
			return availableIPSpeedResult{status: 200, bytesRead: 123}, errors.New("short")
		}
		if limit != 32<<20-123 {
			t.Fatal(limit)
		}
		return availableIPSpeedResult{status: 206, bytesRead: limit, SpeedMiBs: 1}, nil
	})
	if len(m.Attempts) != 6 || !validAttempts(m.Attempts) {
		t.Fatal(m)
	}
}
