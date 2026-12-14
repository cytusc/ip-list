package ipguard

import (
	"context"
	"os"
	"testing"
)

func TestEntryQualityArchive(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	query, err := os.ReadFile("../../../scripts/archive-entries.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := a.db.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO available_ip_snapshot(ip,country,last_checked_at)
 VALUES ('192.0.2.1','HK',now()),('192.0.2.2','NL',now()),('192.0.2.3','JP',now()),('192.0.2.4','US',NULL);
 INSERT INTO ip_blacklist(ip) VALUES ('192.0.2.3');
 INSERT INTO latency_probes(name,token_hash) VALUES('archive','test');
 INSERT INTO urltest_results(probe_id,ip,country,node_hash,assigned_at,measured_at,ping_ms,urltest_ms)
 SELECT id,'192.0.2.1','HK','a',now(),now(),13,45 FROM latency_probes;
 INSERT INTO vmess_urltest_results SELECT * FROM urltest_results;
 UPDATE vmess_urltest_results SET ping_ms=0,urltest_ms=0;`)
	check := func(active, samples int) {
		t.Helper()
		exec(string(query))
		var n, m, failed, formal int
		err := a.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM entry_inventory WHERE inactive_at IS NULL),
 count(*),count(*) FILTER(WHERE urltest_ms=0),(SELECT count(*) FROM route_quality) FROM entry_observations`).Scan(&n, &m, &failed, &formal)
		if err != nil || n != active || m != samples || failed != 1 || formal != 0 {
			t.Fatal(err, n, m, failed, formal)
		}
	}
	check(2, 2)
	check(2, 2)
	exec(`INSERT INTO ip_blacklist(ip) VALUES ('192.0.2.1'); UPDATE urltest_results SET node_hash='b'`)
	check(1, 2)
	exec(`DELETE FROM ip_blacklist WHERE ip='192.0.2.1'`)
	check(2, 3)
	exec(`UPDATE urltest_results SET measured_at=NULL; UPDATE vmess_urltest_results SET country='JP'`)
	check(2, 3)
}
