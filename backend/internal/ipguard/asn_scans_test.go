package ipguard

import (
	"context"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

type asnScanSnapshotTimeout struct {
	control int64
	failed  chan struct{}
}

func (hook asnScanSnapshotTimeout) DialHook(next redis.DialHook) redis.DialHook { return next }

func (hook asnScanSnapshotTimeout) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		cmd.(*redis.Cmd).SetVal(hook.control)
		return nil
	}
}

func (hook asnScanSnapshotTimeout) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(context.Context, []redis.Cmder) error {
		select {
		case <-hook.failed:
			return nil
		default:
			close(hook.failed)
			return context.DeadlineExceeded
		}
	}
}

func TestASNScanSnapshotTimeoutRespectsLease(t *testing.T) {
	for _, test := range []struct {
		status  string
		control int64
	}{
		{"completed", 0},
		{"cancelled", 1},
		{"interrupted", -1},
	} {
		t.Run(test.status, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client := redis.NewClient(&redis.Options{})
			defer client.Close()
			failed := make(chan struct{})
			client.AddHook(asnScanSnapshotTimeout{control: test.control, failed: failed})
			a := &app{redis: client}
			input := scanInput{Source: "asn_region", Concurrency: 1, Timeout: 1000}
			job := scanJob{ID: "snapshot-timeout", Input: input, Protocol: connectivityProtocol, StartedAt: time.Now(), Status: "running", Total: 1}
			result := a.runScanTargets(ctx, job, input, map[string]any{"tls": true}, 1, func(yield func(netip.Addr) bool) {
				select {
				case <-failed:
					yield(netip.MustParseAddr("127.0.0.1"))
				case <-ctx.Done():
				}
			}, nil)
			if ctx.Err() != nil || result.Status != test.status {
				t.Fatalf("got %q (%s), want %q", result.Status, result.Error, test.status)
			}
			if test.status == "completed" && result.Completed != 1 {
				t.Fatalf("completed %d addresses, want 1", result.Completed)
			}
		})
	}
}

func TestScanFinalRecordWrittenOnce(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	a.redis = redis.NewClient(&redis.Options{})
	defer a.redis.Close()
	ready := make(chan struct{})
	close(ready)
	a.redis.AddHook(asnScanSnapshotTimeout{failed: ready})
	if _, err := a.db.Exec(ctx, `CREATE TABLE writes(job_id text);
 CREATE FUNCTION count_finished() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN INSERT INTO writes VALUES(NEW.job_id); RETURN NEW; END $$;
 CREATE TRIGGER count_finished AFTER INSERT OR UPDATE ON node_scan_rounds
 FOR EACH ROW WHEN (NEW.finished_at IS NOT NULL) EXECUTE FUNCTION count_finished()`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"empty", "failed"} {
		input := scanInput{Concurrency: 1, Timeout: 1000, Source: "asn_region"}
		job := scanJob{ID: id, Protocol: connectivityProtocol, ConfigHash: "stale", Input: input, Status: "running", StartedAt: time.Now()}
		if id == "failed" {
			job.Total = 1
		}
		if err := a.saveScanRecord(ctx, &job, nil); err != nil {
			t.Fatal(err)
		}
		result := a.runScanTargets(ctx, job, input, map[string]any{"tls": true}, job.Total, func(yield func(netip.Addr) bool) {
			if job.Total > 0 {
				yield(netip.MustParseAddr("127.0.0.1"))
			}
		}, nil)
		var writes, details int
		err := a.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM writes WHERE job_id=$1),jsonb_array_length(results)
 FROM node_scan_rounds WHERE job_id=$1 AND status='completed'`, id).Scan(&writes, &details)
		if err != nil || result.Status != "completed" || writes != 1 || details != job.Total {
			t.Fatalf("%s: status=%s writes=%d details=%d err=%v", id, result.Status, writes, details, err)
		}
	}
}

func TestASNRegionScanCoverage(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `INSERT INTO asns(id,asn_number,region_countries)
 VALUES('00000000-0000-4000-8000-000000000001',64512,ARRAY['JP']);
 INSERT INTO asn_prefixes(asn_id,prefix,country)
 SELECT id,'192.0.2.0/26'::cidr,'JP' FROM asns UNION ALL
 SELECT id,'192.0.2.64/26'::cidr,'US' FROM asns;
 INSERT INTO asn_region_scan_chunks(asn_id,cidr,country)
 SELECT id,'192.0.2.0/27'::cidr,'JP' FROM asns UNION ALL
 SELECT id,'192.0.2.32/27'::cidr,'JP' FROM asns UNION ALL
 SELECT id,'192.0.2.64/26'::cidr,'US' FROM asns;
 UPDATE asn_region_scan_chunks SET ping_completed_at=now()-interval '1 minute';`); err != nil {
		t.Fatal(err)
	}
	checkNext := func(want string) asnSeedTarget {
		t.Helper()
		chunk, ok, err := a.nextASNRegionChunk(ctx)
		if err != nil || ok != (want != "") || chunk.cidr != want {
			t.Fatalf("next chunk=%+v, found=%t, err=%v, want %q", chunk, ok, err, want)
		}
		return chunk
	}
	first := checkNext("192.0.2.0/27")
	now := time.Now().UTC()
	job := scanJob{ID: "first", Input: scanInput{Source: "asn_region", ASNID: first.asnID, Country: first.country},
		CIDRs: []string{first.cidr}, Protocol: "grpc", Scope: "full", Status: "interrupted",
		StartedAt: now.Add(-10 * time.Minute), FinishedAt: &now, Total: 32, Completed: 8}
	if err := a.persistScanDatabase(ctx, &job); err != nil {
		t.Fatal(err)
	}
	second := checkNext("192.0.2.32/27")
	for _, chunk := range []asnSeedTarget{second, first} {
		job.ID, job.CIDRs = chunk.cidr, []string{chunk.cidr}
		if err := a.checkEngineScanScope(ctx, &job); err != nil {
			t.Fatal(err)
		}
		job.Status, job.Completed = "completed", job.Total
		if err := a.persistScanDatabase(ctx, &job); err != nil {
			t.Fatal(err)
		}
		if chunk == second {
			checkNext(first.cidr)
		}
	}
	if _, err := a.db.Exec(ctx, `DELETE FROM node_scan_rounds`); err != nil {
		t.Fatal(err)
	}
	checkNext("")
	for _, cidr := range []string{"192.0.2.64/26", "192.0.2.0/25"} {
		job.CIDRs = []string{cidr}
		if allowed, err := a.engineScanScopeAllowed(ctx, &job); err != nil || allowed {
			t.Fatalf("unsafe scope %s: allowed=%t, err=%v", cidr, allowed, err)
		}
	}
}

func TestASNRegionScanCoverageWithPing(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	const silent, responsive = "192.0.2.0/24", "198.51.100.0/24"
	if _, err := a.db.Exec(ctx, `INSERT INTO asns(id,asn_number,region_countries)
 VALUES('00000000-0000-4000-8000-000000000001',64512,ARRAY['JP']);
 INSERT INTO asn_prefixes(asn_id,prefix,country)
 SELECT id,'192.0.2.0/24'::cidr,'JP' FROM asns UNION ALL
 SELECT id,'198.51.100.0/24'::cidr,'JP' FROM asns;
 INSERT INTO asn_region_scan_chunks(asn_id,cidr,country) SELECT asn_id,prefix,country FROM asn_prefixes;`); err != nil {
		t.Fatal(err)
	}
	checkNext := func(want string) {
		t.Helper()
		chunk, ok, err := a.nextASNRegionChunk(ctx)
		if err != nil || ok != (want != "") || chunk.cidr != want {
			t.Fatalf("next chunk=%+v, found=%t, err=%v, want cidr=%q", chunk, ok, err, want)
		}
	}
	save := func(cidr string, input scanInput, finished time.Time, total int) {
		t.Helper()
		input.Source = "asn_region"
		job := scanJob{ID: cidr + finished.Format(time.RFC3339Nano), Input: input,
			CIDRs: []string{cidr}, Protocol: "grpc", Scope: "full", Status: "completed",
			StartedAt: finished.Add(-time.Minute), FinishedAt: &finished, Total: total, Completed: total}
		if err := a.persistScanDatabase(ctx, &job); err != nil {
			t.Fatal(err)
		}
	}
	checkNext(silent)
	now := time.Now().UTC()
	save(silent, scanInput{PingFirst: true, PingChecked: 256, PingSkipped: 256}, now, 0)
	var covered bool
	if err := a.db.QueryRow(ctx, `SELECT last_scan_at IS NOT NULL FROM asn_region_scan_chunks WHERE cidr=$1::text::cidr`, silent).Scan(&covered); err != nil || covered {
		t.Fatalf("ping-only skip advanced coverage: %t, %v", covered, err)
	}
	if _, err := a.db.Exec(ctx, `DELETE FROM node_scan_rounds`); err != nil {
		t.Fatal(err)
	}
	checkNext(silent)
	save(silent, scanInput{}, now.Add(time.Second), 256)
	checkNext(responsive)
	save(responsive, scanInput{PingChecked: 256, PingPassed: 1, PingSkipped: 255}, now, 1)
	if _, err := a.db.Exec(ctx, `DELETE FROM node_scan_rounds`); err != nil {
		t.Fatal(err)
	}
	checkNext(responsive)
	save(responsive, scanInput{}, now.Add(2*time.Second), 256)
	checkNext("")
	if err := a.db.QueryRow(ctx, `SELECT last_scan_at IS NOT NULL AND last_ping_skip_at IS NULL FROM asn_region_scan_chunks WHERE cidr=$1::text::cidr`, silent).Scan(&covered); err != nil || !covered {
		t.Fatalf("direct verification did not finish coverage: %t, %v", covered, err)
	}
	if _, err := a.db.Exec(ctx, `DELETE FROM node_scan_rounds`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(ctx, `UPDATE asn_region_scan_chunks SET last_scan_at=now()-interval '8 days' WHERE cidr=$1::text::cidr`, silent); err != nil {
		t.Fatal(err)
	}
	checkNext(silent)
}

func TestSplitScanCIDRBounded(t *testing.T) {
	tests := []struct {
		cidr string
		want []string
	}{
		{"198.51.100.0/24", []string{"198.51.100.0/24"}},
		{"198.51.100.7/32", []string{"198.51.100.7/32"}},
		{"198.51.0.0/16", []string{
			"198.51.0.0/20", "198.51.16.0/20", "198.51.32.0/20", "198.51.48.0/20",
			"198.51.64.0/20", "198.51.80.0/20", "198.51.96.0/20", "198.51.112.0/20",
			"198.51.128.0/20", "198.51.144.0/20", "198.51.160.0/20", "198.51.176.0/20",
			"198.51.192.0/20", "198.51.208.0/20", "198.51.224.0/20", "198.51.240.0/20",
		}},
	}
	for _, test := range tests {
		got, err := splitScanCIDR(test.cidr, asnRegionScanBatch)
		if err != nil {
			t.Fatalf("%s: %v", test.cidr, err)
		}
		if len(got) != len(test.want) {
			t.Fatalf("%s: got %d chunks, want %d", test.cidr, len(got), len(test.want))
		}
		for i := range got {
			if got[i] != test.want[i] {
				t.Fatalf("%s: chunk %d got %s, want %s", test.cidr, i, got[i], test.want[i])
			}
		}
	}
}

func TestSplitScanCIDRRejectsIPv6(t *testing.T) {
	if _, err := splitScanCIDR("2001:db8::/32", asnRegionScanBatch); err == nil {
		t.Fatal("accepted IPv6 prefix")
	}
}

func TestCIDRAddressCount(t *testing.T) {
	if got := cidrAddressCount("198.51.100.0/24"); got != 256 {
		t.Fatalf("got %d, want 256", got)
	}
	if got := cidrAddressCount("198.51.0.0/16"); got != 65536 {
		t.Fatalf("got %d, want 65536", got)
	}
}

func BenchmarkDesiredASNChunks(b *testing.B) {
	prefixes := make([]asnRegionPrefix, 1000)
	for i := range prefixes {
		addr := uint32ToAddr(0x0a000000 + uint32(i)*512)
		prefixes[i] = asnRegionPrefix{prefix: addr.String() + "/24", country: "JP"}
	}
	b.ResetTimer()
	for range b.N {
		cidrs, _ := desiredASNChunks(prefixes)
		if len(cidrs) != len(prefixes) {
			b.Fatal(len(cidrs))
		}
	}
}

func TestDesiredASNChunksDeduplicates(t *testing.T) {
	cidrs, countries := desiredASNChunks([]asnRegionPrefix{
		{prefix: "198.51.100.0/24", country: "JP"},
		{prefix: "198.51.100.0/24", country: "JP"},
		{prefix: "198.51.101.0/24", country: "HK"},
	})
	if len(cidrs) != 2 || len(countries) != 2 {
		t.Fatalf("got %d cidrs/%d countries, want 2/2", len(cidrs), len(countries))
	}
	if cidrs[0] != "198.51.100.0/24" || countries[0] != "JP" {
		t.Fatalf("unexpected first chunk %s/%s", cidrs[0], countries[0])
	}
	if cidrs[1] != "198.51.101.0/24" || countries[1] != "HK" {
		t.Fatalf("unexpected second chunk %s/%s", cidrs[1], countries[1])
	}
}

func TestDesiredASNChunksSkipsCoveredChild(t *testing.T) {
	cidrs, countries := desiredASNChunks([]asnRegionPrefix{
		{prefix: "203.0.112.0/23", country: "US"},
		{prefix: "203.0.112.0/22", country: "SG"},
	})
	if len(cidrs) != 1 || len(countries) != 1 || cidrs[0] != "203.0.112.0/22" || countries[0] != "SG" {
		t.Fatalf("got %v/%v, want [203.0.112.0/22]/[SG]", cidrs, countries)
	}
}

func TestDesiredASNChunksNestedAndAdjacent(t *testing.T) {
	cidrs, countries := desiredASNChunks([]asnRegionPrefix{
		{prefix: "10.0.31.0/24", country: "JP"},
		{prefix: "10.0.32.0/24", country: "HK"},
		{prefix: "10.0.0.0/24", country: "JP"},
		{prefix: "10.0.0.0/19", country: "SG"},
		{prefix: "10.0.0.0/19", country: "US"},
	})
	if !slices.Equal(cidrs, []string{"10.0.0.0/20", "10.0.16.0/20", "10.0.32.0/24"}) ||
		!slices.Equal(countries, []string{"SG", "SG", "HK"}) {
		t.Fatalf("unexpected chunks %v/%v", cidrs, countries)
	}
}
