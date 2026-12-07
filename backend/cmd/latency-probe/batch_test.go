package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPendingRoundReplaysIdenticalBatchesAfterLostAck(t *testing.T) {
	checkedAt := time.Now().UTC()
	results := make([]result, 5001)
	for index := range results {
		results[index] = result{IP: "192.0.2.1", CheckedAt: checkedAt}
	}
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := savePending(path, results, settings{Mode: "icmp"}); err != nil {
		t.Fatal(err)
	}
	var firstID string
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var batch resultBatch
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
			t.Error(err)
			return
		}
		if len(batch.Results) == 0 || !batch.Results[0].CheckedAt.Equal(checkedAt) {
			t.Error("measurement timestamp was not preserved")
		}
		if calls == 1 {
			firstID = batch.ID
			w.WriteHeader(http.StatusOK)
			return
		}
		if (calls == 2 && (len(batch.Results) != 5000 || batch.ID != firstID)) ||
			(calls == 3 && (len(batch.Results) != 1 || batch.ID == firstID)) || batch.ID == "" {
			t.Errorf("call %d: batch %s has %d results", calls, batch.ID, len(batch.Results))
		}
		_, _ = w.Write([]byte(`{"saved":0}`))
	}))
	defer server.Close()
	if err := flushPending(path, server.Client(), server.URL, "test-token"); err == nil {
		t.Fatal("missing acknowledgment should retain the batch")
	}
	if err := flushPending(path, server.Client(), server.URL, "test-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) || calls != 3 {
		t.Fatalf("confirmed round not removed: calls=%d, err=%v", calls, err)
	}
}
