package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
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
	if err := flushPending(path, server.Client(), server.URL, "test-token", 0); err == nil {
		t.Fatal("missing acknowledgment should retain the batch")
	}
	if err := flushPending(path, server.Client(), server.URL, "test-token", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) || calls != 3 {
		t.Fatalf("confirmed round not removed: calls=%d, err=%v", calls, err)
	}
}

func TestPendingRetriesOnlyUnconfirmedBatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := savePending(path, make([]result, 5001), settings{Mode: "icmp"}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	var lock sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var batch resultBatch
		if err := json.NewDecoder(request.Body).Decode(&batch); err != nil {
			t.Error(err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		lock.Lock()
		defer lock.Unlock()
		ids = append(ids, batch.ID)
		switch len(ids) {
		case 2:
			panic(http.ErrAbortHandler)
		case 3:
			writer.WriteHeader(http.StatusBadGateway)
		default:
			_, _ = writer.Write([]byte(`{"saved":0}`))
		}
	}))
	defer server.Close()
	if err := flushPending(path, server.Client(), server.URL, "test-token", time.Millisecond); err != nil {
		t.Fatal(err)
	}
	lock.Lock()
	defer lock.Unlock()
	if len(ids) != 4 || ids[0] == ids[1] || ids[1] != ids[2] || ids[2] != ids[3] {
		t.Fatalf("unexpected batch sequence: %v", ids)
	}
}
