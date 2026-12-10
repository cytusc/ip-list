package ipguard

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

type snapshotFixture struct {
	t     *testing.T
	a     *app
	state availableIPSnapshotState
	now   time.Time
}

func newSnapshotFixture(t *testing.T) *snapshotFixture {
	f := &snapshotFixture{t: t, a: paginationApp(t), now: time.Now()}
	f.exec(`INSERT INTO nodes(name,address,share_uri) VALUES ('base','fixture.invalid','vless://base@fixture.invalid?type=grpc');
 INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at,config_hash,certificate)
 SELECT 'grpc',ip::inet,true,12,'2026-01-01 00:00:00+00',md5('vless://base@fixture.invalid?type=grpc'),'{"status":"passed"}'
 FROM unnest(ARRAY['192.0.2.1','192.0.2.2','192.0.2.3']) ip`)
	return f
}
func (f *snapshotFixture) exec(query string) {
	f.t.Helper()
	// Use one writer connection, flush this transaction's PG table statistics
	// to avoid sleeping or depending on another idle backend's flush schedule.
	tx, e := f.a.db.Begin(context.Background())
	if e != nil {
		f.t.Fatal(e)
	}
	defer tx.Rollback(context.Background())
	if _, e = tx.Exec(context.Background(), query); e != nil {
		f.t.Fatal(e)
	}
	if _, e = tx.Exec(context.Background(), `SELECT pg_stat_force_next_flush()`); e != nil {
		f.t.Fatal(e)
	}
	if e = tx.Commit(context.Background()); e != nil {
		f.t.Fatal(e)
	}
}
func (f *snapshotFixture) text(sql string) string {
	f.t.Helper()
	var s string
	if e := f.a.db.QueryRow(context.Background(), sql).Scan(&s); e != nil {
		f.t.Fatal(e)
	}
	return s
}
func (f *snapshotFixture) sync(want int64) {
	f.t.Helper()
	f.now = f.now.Add(time.Second)
	got, err := f.a.syncAvailableIPSnapshot(context.Background(), &f.state, f.now)
	if err != nil || got != want {
		f.t.Fatalf("snapshot delta=%d want=%d err=%v", got, want, err)
	}
	// Compare the complete externally served row shape (including per-protocol
	// JSON and ownership fields) in both directions.
	if diff := f.text(`WITH stored AS (SELECT ip,asn,provider,country,protocols,checks,last_checked_at FROM available_ip_snapshot),
 d AS ((TABLE stored EXCEPT TABLE available_ip_snapshot_source)
 UNION ALL (TABLE available_ip_snapshot_source EXCEPT TABLE stored))
 SELECT count(*)::text FROM d`); diff != "0" {
		f.t.Fatalf("snapshot differs from source by %s rows", diff)
	}
}
func TestAvailableIPSnapshotMembershipAndEvidence(t *testing.T) {
	f := newSnapshotFixture(t)
	f.sync(3)
	rev := f.text(`SELECT xmin::text FROM available_ip_snapshot WHERE ip='192.0.2.3'`)
	f.exec(`UPDATE node_ip_pool SET certificate='{"status":"invalid"}' WHERE ip='192.0.2.1'`)
	f.sync(1)
	f.exec(`UPDATE node_ip_pool SET certificate='{"status":"not_required"}' WHERE ip='192.0.2.1'`)
	f.sync(1)
	f.exec(`UPDATE node_ip_pool SET delay_ms=95 WHERE ip='192.0.2.1'`)
	f.sync(1)
	f.exec(`UPDATE node_ip_pool SET config_hash=md5('retired') WHERE ip='192.0.2.1'`)
	f.sync(1)
	f.exec(`UPDATE node_ip_pool SET config_hash=md5('vless://base@fixture.invalid?type=grpc') WHERE ip='192.0.2.1'`)
	f.sync(1)
	f.exec(`INSERT INTO ip_blacklist(ip) VALUES ('192.0.2.1')`)
	f.sync(1)
	f.exec(`UPDATE ip_blacklist SET ip='192.0.2.2' WHERE ip='192.0.2.1'`)
	f.sync(2)
	f.exec(`DELETE FROM ip_blacklist`)
	f.sync(1)
	if got := f.text(`SELECT xmin::text FROM available_ip_snapshot WHERE ip='192.0.2.3'`); got != rev {
		t.Fatal("unchanged tuple rewritten")
	}
	f.exec(`INSERT INTO nodes(name,address,share_uri) VALUES('second','other.invalid','trojan://other@other.invalid?type=ws')`)
	f.sync(3)
	f.exec(`UPDATE nodes SET enabled=false WHERE name='second'`)
	f.sync(3)
	f.exec(`UPDATE nodes SET share_uri='trojan://new@other.invalid?type=xhttp',enabled=true WHERE name='second'`)
	f.sync(3)
	f.exec(`DELETE FROM nodes WHERE name='second'`)
	f.sync(3)
	f.exec(`UPDATE nodes SET share_uri='vless://rotated@fixture.invalid?type=grpc'`)
	f.sync(3)
	f.exec(`UPDATE nodes SET share_uri='vless://base@fixture.invalid?type=grpc'`)
	f.sync(3)
	f.exec(`UPDATE nodes SET enabled=false`)
	f.sync(3)
	f.exec(`UPDATE nodes SET enabled=true`)
	f.sync(3)
	f.exec(`DELETE FROM nodes`)
	f.sync(3)
}
func TestAvailableIPSnapshotCountryAndOwnership(t *testing.T) {
	f := newSnapshotFixture(t)
	f.sync(3)
	ip1 := ` FROM available_ip_snapshot WHERE ip='192.0.2.1'`
	f.exec(`INSERT INTO dns_ip_locations(ip,country,policy_version) VALUES ('192.0.2.1','GB',3)`)
	f.sync(1)
	f.exec(`INSERT INTO ip_location_overrides(ip,country) VALUES ('192.0.2.1','HK')`)
	f.sync(1)
	if f.text("SELECT country"+ip1) != "HK" {
		t.Fatal("manual override not preferred")
	}
	f.exec(`UPDATE dns_ip_locations SET country='CA'`)
	f.sync(0)
	f.exec(`DELETE FROM ip_location_overrides`)
	f.sync(1)
	if f.text("SELECT country"+ip1) != "CA" {
		t.Fatal("automatic country not restored")
	}
	f.exec(`UPDATE dns_ip_locations SET policy_version=2`)
	f.sync(1)
	f.exec(`INSERT INTO asns(asn_number,name,holder) VALUES (64500,'fallback','first holder');
 INSERT INTO asn_prefixes(asn_id,prefix) SELECT id,'192.0.2.0/24' FROM asns`)
	f.sync(3)
	f.exec(`UPDATE asns SET holder='renamed'`)
	f.sync(3)
	f.exec(`UPDATE asns SET holder='',name='fallback name',asn_number=64501`)
	f.sync(3)
	if f.text("SELECT asn||'/'||provider"+ip1) != "AS64501/fallback name" {
		t.Fatal("ASN rename/holder precedence lost")
	}
	f.exec(`UPDATE asn_prefixes SET prefix='192.0.2.1/32'`)
	f.sync(2)
	f.exec(`INSERT INTO networks(name,cidr,asn,provider) VALUES ('manual','192.0.2.1/32','AS64510','override')`)
	f.sync(1)
	f.exec(`UPDATE networks SET asn='AS64511',provider='changed'`)
	f.sync(1)
	if f.text("SELECT asn||'/'||provider"+ip1) != "AS64511/changed" {
		t.Fatal("manual ownership not preferred")
	}
	f.exec(`UPDATE networks SET enabled=false`)
	f.sync(1)
	f.exec(`DELETE FROM asn_prefixes`)
	f.sync(1)
	f.exec(`INSERT INTO asn_prefixes(asn_id,prefix) SELECT id,'192.0.2.2/32' FROM asns`)
	f.sync(1)
	f.exec(`TRUNCATE asn_prefixes`)
	f.sync(1)
}
func TestAvailableIPSnapshotFallbackAndFailure(t *testing.T) {
	f := newSnapshotFixture(t)
	ctx := context.Background()
	f.sync(3)
	last := f.state.reconciledAt
	f.sync(0)
	if !f.state.reconciledAt.Equal(last) {
		t.Fatal("idle tick unnecessarily reconciled")
	}
	// Simulate identical hints after reset, delayed stats, or a collision. A real
	// out-of-band edit of the projection then must heal without new scan input.
	f.exec(`UPDATE available_ip_snapshot SET country='XX' WHERE ip='192.0.2.1'`)
	f.now = last.Add(availableIPSnapshotMaxAge)
	f.sync(1)
	stable := f.text(`SELECT xmin::text FROM available_ip_snapshot WHERE ip='192.0.2.1'`)
	f.now = f.now.Add(availableIPSnapshotMaxAge)
	f.sync(0)
	if f.text(`SELECT xmin::text FROM available_ip_snapshot WHERE ip='192.0.2.1'`) != stable {
		t.Fatal("safety pass rewrote identical row")
	}

	f.exec(`INSERT INTO ip_location_overrides(ip,country) VALUES('192.0.2.1','ZZ');
 INSERT INTO ip_blacklist(ip) VALUES('192.0.2.2');
 ALTER TABLE available_ip_snapshot ADD CHECK(country<>'ZZ')`)
	saved := f.state
	if _, e := f.a.syncAvailableIPSnapshot(ctx, &f.state, f.now.Add(time.Second)); e == nil {
		t.Fatal("snapshot write should fail")
	}
	if f.state != saved || f.text(`SELECT count(*)::text FROM available_ip_snapshot`) != "3" {
		t.Fatal("failed write advanced guard or partially published")
	}
	f.exec(`ALTER TABLE available_ip_snapshot DROP CONSTRAINT available_ip_snapshot_country_check`)
	// Another maintainer owns this projection. No-op without advancing the
	// skipped writer's guard; once released the original pending delta commits.
	tx, e := f.a.db.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(736429103,'available_ip_snapshot'::regclass::oid::int)`); e != nil {
		t.Fatal(e)
	}
	n, e := f.a.syncAvailableIPSnapshot(ctx, &f.state, f.now.Add(time.Second))
	if e != nil || n != 0 || f.state != saved {
		t.Fatalf("skipped concurrent writer n=%d err=%v", n, e)
	}
	if e = tx.Rollback(ctx); e != nil {
		t.Fatal(e)
	}
	f.sync(2)
}

func TestAvailableIPSnapshotWithDisabledWriterStats(t *testing.T) {
	f := newSnapshotFixture(t)
	ctx := context.Background()
	f.exec(`INSERT INTO asns(asn_number,holder) VALUES (64512,'old');
 INSERT INTO asn_prefixes(asn_id,prefix) SELECT id,'192.0.2.1/32' FROM asns`)
	f.sync(3)
	// Some CI roles cannot change track_counts. The regular safety-pass and
	// identical-hints test above does not require this privilege.
	conn, err := f.a.db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if f.text(`SELECT current_setting('is_superuser')`) != "on" {
		t.Skip("needs session permission to disable writer statistics")
	}
	if _, err = conn.Exec(ctx, "SET track_counts=off"); err != nil {
		t.Fatal(err)
	}
	defer conn.Exec(ctx, "RESET track_counts")
	if _, err = conn.Exec(ctx, `UPDATE asns SET holder='new' WHERE asn_number=64512`); err != nil {
		t.Fatal(err)
	}
	saved := f.state
	n, err := f.a.syncAvailableIPSnapshot(ctx, &f.state, f.now.Add(time.Second))
	if err != nil || n != 0 || saved != f.state {
		t.Fatalf("expected invisible metadata-only write; changed=%d err=%v", n, err)
	}
	f.now = f.now.Add(availableIPSnapshotMaxAge)
	f.sync(1)
	if f.text(`SELECT provider FROM available_ip_snapshot WHERE ip='192.0.2.1'`) != "new" {
		t.Fatal("safety pass missed untracked write")
	}
}

func TestAvailableIPSnapshotListEndpoint(t *testing.T) {
	f := newSnapshotFixture(t)
	f.exec(`INSERT INTO networks(name,cidr,provider) VALUES('manual','192.0.2.1/32','fixture provider')`)
	f.sync(3)
	list := func(want int) {
		t.Helper()
		w := pageRequest(t, f.a.availableIPs, "/available-ips?search=192.0.2.1", 200)
		var rows []availableIP
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
			t.Fatal(err)
		}
		if len(rows) != want {
			t.Fatalf("rows=%d want=%d", len(rows), want)
		}
		if want > 0 && (rows[0].IP != "192.0.2.1" || rows[0].Provider != "fixture provider" || len(rows[0].Checks) != 1 || rows[0].Checks[0].Delay != 12) {
			t.Errorf("unexpected available-IP list: %+v", rows)
		}
	}
	list(1)
	f.exec(`UPDATE node_ip_pool SET certificate='{"status":"invalid"}' WHERE ip='192.0.2.1'`)
	f.sync(1)
	list(0)
}

func TestAvailableIPSnapshotSelectiveProbe(t *testing.T) {
	f := newSnapshotFixture(t)
	// Three available IPs out of 24,003 scan results; large registries must not
	// be streamed and hashed every minute. Avoid elapsed-time assertions on CI.
	f.exec(`INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at,config_hash)
 SELECT 'grpc',inet '198.18.0.0'+i,false,0,now(),md5('other') FROM generate_series(1,24000) AS i;
 INSERT INTO dns_ip_locations(ip,country,policy_version)
 SELECT inet '198.18.0.0'+i,'GB',3 FROM generate_series(1,24000) AS i;
 INSERT INTO ip_location_overrides(ip,country)
 SELECT inet '198.18.0.0'+i,'DE' FROM generate_series(1,24000) AS i;
 INSERT INTO asns(asn_number) VALUES(64512);
 INSERT INTO asn_prefixes(asn_id,prefix)
 SELECT a.id,(inet '198.18.0.0'+i)::cidr FROM asns a,generate_series(1,24000) AS i;
 ANALYZE node_ip_pool; ANALYZE ip_location_overrides; ANALYZE dns_ip_locations; ANALYZE asn_prefixes`)
	var raw []byte
	if e := f.a.db.QueryRow(context.Background(), "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+availableIPSnapshotSignatureSQL).Scan(&raw); e != nil {
		t.Fatal(e)
	}
	type node struct {
		Type     string `json:"Node Type"`
		Rel      string `json:"Relation Name"`
		Index    string `json:"Index Name"`
		Rows     int    `json:"Actual Rows"`
		Hits     int    `json:"Shared Hit Blocks"`
		Children []node `json:"Plans"`
	}
	var plans []struct {
		Plan   node
		Millis float64 `json:"Execution Time"`
	}
	if e := json.Unmarshal(raw, &plans); e != nil || len(plans) != 1 {
		t.Fatalf("could not decode PG plan: %v", e)
	}
	var visit func(node)
	visit = func(n node) {
		switch n.Rel {
		case "asn_prefixes", "asns", "networks":
			t.Fatalf("minute probe scanned ownership data: %s/%s", n.Rel, n.Type)
		case "node_ip_pool", "ip_location_overrides", "dns_ip_locations":
			if n.Type == "Seq Scan" {
				t.Fatalf("minute probe sequentially scanned %s", n.Rel)
			}
			t.Logf("%s: %s %s rows=%d", n.Rel, n.Type, n.Index, n.Rows)
		}
		for _, c := range n.Children {
			visit(c)
		}
	}
	visit(plans[0].Plan)
	t.Logf("fixture: available=3 scans=24003 locations/overrides/prefixes=24000 each; guard %.3fms, shared hits=%d", plans[0].Millis, plans[0].Plan.Hits)
}
