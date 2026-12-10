package ipguard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

type outcomeExec func(context.Context, string, ...any) (pgconn.CommandTag, error)

func (f outcomeExec) Exec(ctx context.Context, q string, args ...any) (pgconn.CommandTag, error) {
	return f(ctx, q, args...)
}

type outcomeProvider struct {
	writes, failAt int
	listErr        error
}

func (p *outcomeProvider) Zone(context.Context, string) (string, error) { return "local", nil }
func (p *outcomeProvider) Records(context.Context, string) ([]dnsRemoteRecord, error) {
	return nil, p.listErr
}
func (p *outcomeProvider) Apply(context.Context, string, dnsPlanRecord, int32) error {
	p.writes++
	if p.writes == p.failAt {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func outcomeReport() dnsReport {
	return dnsReport{Mode: "sync", Domain: "example.test", StartedAt: time.Now().UTC(), Records: []dnsPlanRecord{
		{Name: "a.example.test", Type: "A", Action: "create", Desired: []string{"192.0.2.1"}},
		{Name: "b.example.test", Type: "A", Action: "create", Desired: []string{"192.0.2.2"}},
		{Name: "c.example.test", Type: "A", Action: "create", Desired: []string{"192.0.2.3"}},
	}}
}

func TestDNSOutcomePartialProviderAndBookkeeping(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		failAt                   int
		listErr, dbErr, fenceErr error
		writes, known            int
		held                     bool
	}{
		{"second response lost", 2, nil, nil, nil, 2, 1, true},
		{"provider acknowledged but bookkeeping failed", 0, nil, io.ErrUnexpectedEOF, nil, 1, 1, true},
		{"no provider contact after loss of lock", 0, nil, nil, io.EOF, 0, 0, false},
		{"read-only failure before write", 0, context.DeadlineExceeded, nil, nil, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &outcomeProvider{failAt: tc.failAt, listErr: tc.listErr}
			r := outcomeReport()
			db := outcomeExec(func(context.Context, string, ...any) (pgconn.CommandTag, error) {
				return pgconn.NewCommandTag("INSERT 0 1"), tc.dbErr
			})
			err := applyDNSPlan(context.Background(), dnsTestConfig(), &r, p, "local", nil, db, func(context.Context) error { return tc.fenceErr })
			if err == nil || r.ReconciliationRequired != tc.held || p.writes != tc.writes {
				t.Fatalf("writes=%d held=%t err=%v", p.writes, r.ReconciliationRequired, err)
			}
			h := dnsHistoryReport(r)
			if tc.held && (len(h.Records) != tc.known || h.Error == "" || !h.Records[0].Applied) {
				t.Fatalf("unconfirmed record incorrectly exposed as current: %+v", h)
			}
			if tc.failAt != 0 && (r.Records[1].Applied || !strings.Contains(r.Records[1].Reason, "未确认")) {
				t.Fatalf("lost acknowledgement marked as applied: %+v", r.Records)
			}
		})
	}
}

func TestDNSOutcomeSaveDeadlineAndNoBlindRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := outcomeReport()
	for _, tc := range []struct {
		name, tag string
		outcome   error
		wantErr   bool
	}{
		{"cancelled parent", "INSERT 0 1", nil, false}, {"ambiguous commit", "", io.EOF, true}, {"wrong owner", "INSERT 0 0", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			db := outcomeExec(func(c context.Context, q string, args ...any) (pgconn.CommandTag, error) {
				calls++
				d, ok := c.Deadline()
				if c.Err() != nil || !ok || time.Until(d) > dnsOutcomeTimeout || time.Until(d) <= 0 {
					t.Fatalf("no independent deadline: %v %v", d, c.Err())
				}
				if q != saveDNSOutcomeSQL || len(args) != 6 {
					t.Fatal("outcome was not a single fenced statement")
				}
				return pgconn.NewCommandTag(tc.tag), tc.outcome
			})
			if err := saveDNSOutcome(ctx, db, r, 300, "active"); (err != nil) != tc.wantErr || calls != 1 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestDNSOutcomeAbandonedPreviewAndLegacy(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		mode                 string
		previouslyHeld, held bool
	}{{"preview", false, false}, {"preview", true, true}, {"sync", false, true}, {"", false, true}} {
		r := dnsAbandonedReport(dnsTestConfig(), tc.mode, "", tc.previouslyHeld, now)
		if r.ReconciliationRequired != tc.held || !r.Interrupted || r.StartedAt != now || dnsRunAllowed("", true, r.ReconciliationRequired) == tc.held {
			t.Fatalf("mode=%s report=%+v", tc.mode, r)
		}
	}
}

func TestDNSOutcomeRecoveryBlocksAutomaticWrite(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	t.Setenv("CLOUDFLARE_API_TOKEN", "local-test-only")
	var reads, writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
			http.Error(w, "unexpected mutation", 500)
			return
		}
		reads.Add(1)
		if r.URL.Path == "/zones" {
			fmt.Fprint(w, `{"success":true,"result":[{"id":"mock","name":"reiiv.com","status":"active"}]}`)
			return
		}
		fmt.Fprint(w, `{"success":true,"result":[]}`)
	}))
	defer server.Close()
	t.Setenv("CLOUDFLARE_API_BASE", server.URL)
	cfg := dnsTestConfig()
	cfg.Provider = "cloudflare"
	cfg.Enabled = true
	raw, _ := json.Marshal(cfg)
	if _, e := a.db.Exec(ctx, `UPDATE dns_settings SET config=$1,requested='sync',running=true,next_run_at=now()-interval '1 minute',report='{"active_mode":"sync","active_started_at":"2024-01-01T00:00:00Z"}'`, string(raw)); e != nil {
		t.Fatal(e)
	}
	state := func(wantHeld bool, wantN int) {
		t.Helper()
		var running, held bool
		var n int
		e := a.db.QueryRow(ctx, `SELECT running,COALESCE((report->>'reconciliation_required')::boolean,false),(SELECT count(*) FROM dns_sync_runs) FROM dns_settings WHERE id`).Scan(&running, &held, &n)
		if e != nil || running || held != wantHeld || n != wantN {
			t.Fatalf("running=%t held=%t history=%d err=%v", running, held, n, e)
		}
	}
	a.runDNSOnce(ctx)
	state(true, 1)
	if _, e := a.db.Exec(ctx, "UPDATE dns_settings SET next_run_at=now()-interval '1 minute'"); e != nil {
		t.Fatal(e)
	}
	a.runDNSOnce(ctx)
	state(true, 1)
	if reads.Load() != 0 || writes.Load() != 0 {
		t.Fatalf("stale run touched provider: reads=%d writes=%d", reads.Load(), writes.Load())
	}
	if _, e := a.db.Exec(ctx, "UPDATE dns_settings SET requested='preview'"); e != nil {
		t.Fatal(e)
	}
	a.runDNSOnce(ctx)
	state(true, 2)
	if reads.Load() == 0 || writes.Load() != 0 {
		t.Fatalf("preview reads=%d writes=%d", reads.Load(), writes.Load())
	}
	if _, e := a.db.Exec(ctx, "UPDATE dns_settings SET requested='sync'"); e != nil {
		t.Fatal(e)
	}
	a.runDNSOnce(ctx)
	state(false, 3)
	if writes.Load() != 0 {
		t.Fatalf("empty fixture caused %d writes", writes.Load())
	}
}

func TestDNSOutcomeAtomicWithIsolatedPostgres(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	exec := func(s string) {
		t.Helper()
		if _, e := a.db.Exec(ctx, s); e != nil {
			t.Fatal(e)
		}
	}
	state := func(wantRunning bool, wantN int) {
		t.Helper()
		var running bool
		var n int
		e := a.db.QueryRow(ctx, "SELECT running,(SELECT count(*) FROM dns_sync_runs) FROM dns_settings WHERE id").Scan(&running, &n)
		if e != nil || running != wantRunning || n != wantN {
			t.Fatalf("running=%v history=%d err=%v", running, n, e)
		}
	}
	exec(`UPDATE dns_settings SET running=true, report='{"active_started_at":"active"}';
 CREATE FUNCTION reject_dns_test() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'isolated injected failure'; END $$;
 CREATE TRIGGER fail_history_insert BEFORE INSERT ON dns_sync_runs FOR EACH STATEMENT EXECUTE FUNCTION reject_dns_test()`)
	r := outcomeReport()
	if e := saveDNSOutcome(ctx, a.db, r, 300, "active"); e == nil {
		t.Fatal("injected insertion failure not reported")
	}
	state(true, 0)
	exec("DROP TRIGGER fail_history_insert ON dns_sync_runs")
	if e := saveDNSOutcome(ctx, a.db, r, 300, "previous"); e == nil {
		t.Fatal("stale owner changed state")
	}
	state(true, 0)
	exec("CREATE TRIGGER fail_retention BEFORE DELETE ON dns_sync_runs FOR EACH STATEMENT EXECUTE FUNCTION reject_dns_test()")
	a.finishDNSRun(ctx, a.db, r, 300, "active")
	state(false, 1)
	// Simulate a real COMMIT followed by a lost acknowledgement. The caller
	// never retries persistence or Apply. The next tick sees the committed flag.
	exec(`UPDATE dns_settings SET running=true,report='{"active_started_at":"second"}'`)
	calls := 0
	lost := outcomeExec(func(ctx context.Context, q string, args ...any) (pgconn.CommandTag, error) {
		calls++
		tag, e := a.db.Exec(ctx, q, args...)
		if e != nil {
			return tag, e
		}
		return tag, io.EOF
	})
	a.finishDNSRun(ctx, lost, r, 300, "second")
	a.runDNSOnce(ctx)
	state(false, 2)
	if calls != 1 {
		t.Fatalf("ambiguous acknowledgement retried %d times", calls)
	}
	// Rust control may enqueue a request without taking the worker's session
	// lock. A successful ordinary finish must not erase that new request.
	exec(`UPDATE dns_settings SET requested='preview',running=true,report='{"active_started_at":"third"}'`)
	if e := saveDNSOutcome(ctx, a.db, r, 300, "third"); e != nil {
		t.Fatal(e)
	}
	var queued string
	if e := a.db.QueryRow(ctx, "SELECT requested FROM dns_settings WHERE id").Scan(&queued); e != nil || queued != "preview" {
		t.Fatalf("queued=%q err=%v", queued, e)
	}
}

// Hit the actual scheduled worker and Cloudflare client, but all HTTP endpoints
// are loopback mocks. The provider receives a mutation and loses the response.
func TestDNSOutcomeLostProviderReplyFromWorker(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	cfg := dnsTestConfig()
	cfg.Provider = "cloudflare"
	cfg.Enabled = true
	raw, _ := json.Marshal(cfg)
	if _, err := a.db.Exec(ctx, "UPDATE dns_settings SET config=$1,requested='sync'", string(raw)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUDFLARE_API_TOKEN", "local-test-only")
	var effects atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.URL.Path == "/zones" {
				fmt.Fprint(w, `{"success":true,"result":[{"id":"mock","name":"reiiv.com","status":"active"}]}`)
				return
			}
			fmt.Fprint(w, `{"success":true,"result":[]}`)
			return
		}
		effects.Add(1)
		// Rust control can accept an extra request while the Go worker is busy.
		if _, err := a.db.Exec(ctx, "UPDATE dns_settings SET requested='sync'"); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, "{")
	}))
	defer server.Close()
	t.Setenv("CLOUDFLARE_API_BASE", server.URL)
	a.runDNSOnce(ctx)
	var held bool
	var pending string
	if err := a.db.QueryRow(ctx, `SELECT COALESCE((report->>'reconciliation_required')::boolean,false),requested FROM dns_settings WHERE id AND NOT running`).Scan(&held, &pending); err != nil || !held || pending != "" || effects.Load() != 1 {
		t.Fatalf("held=%v pending=%q writes=%d err=%v", held, pending, effects.Load(), err)
	}
	if _, err := a.db.Exec(ctx, "UPDATE dns_settings SET next_run_at=now()-interval '1 minute'"); err != nil {
		t.Fatal(err)
	}
	a.runDNSOnce(ctx)
	if effects.Load() != 1 {
		t.Fatalf("worker replayed uncertain mutation, writes=%d", effects.Load())
	}
}
