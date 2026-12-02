package ipguard

import (
	"context"
	"net/netip"
	"testing"
	"time"
)

func TestASNPingBatchClaims(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `INSERT INTO asns(asn_number,region_countries) VALUES(64512,ARRAY['JP']);
 INSERT INTO asn_prefixes(asn_id,prefix,country) SELECT id,'198.18.0.0/16','JP' FROM asns;
 INSERT INTO asn_region_scan_chunks(asn_id,cidr,country)
 SELECT id,('198.18.'||n||'.0/24')::cidr,'JP' FROM asns CROSS JOIN generate_series(0,60) n`); err != nil {
		t.Fatal(err)
	}
	batches, err := a.claimASNPingBatches(ctx)
	if err != nil || len(batches) != 60 {
		t.Fatalf("claimed %d batches: %v", len(batches), err)
	}
	if more, err := a.claimASNPingBatches(ctx); err != nil || len(more) != 0 {
		t.Fatalf("exceeded 60 active batches: %v, %v", more, err)
	}
	if err := a.saveASNPingCandidates(ctx, batches[0], nil); err != nil {
		t.Fatal(err)
	}
	more, err := a.claimASNPingBatches(ctx)
	if err != nil || len(more) != 1 || more[0].cidr == batches[0].cidr {
		t.Fatalf("did not refill freed slot: %v, %v", more, err)
	}
	if _, err := a.db.Exec(ctx, `UPDATE asn_region_scan_chunks SET ping_started_at=now()-interval '4 minutes'
 WHERE ping_completed_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	resumed, err := a.claimASNPingBatches(ctx)
	if err != nil || len(resumed) != 60 {
		t.Fatalf("did not recover interrupted batches: %d, %v", len(resumed), err)
	}
	if err := a.saveASNPingCandidates(ctx, batches[1], nil); err == nil {
		t.Fatal("stale batch overwrote a new claim")
	}
}

func TestASNPingCandidatesPersistAndFilter(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `INSERT INTO asns(asn_number,region_countries) VALUES(64512,ARRAY['JP']);
 INSERT INTO asn_prefixes(asn_id,prefix,country) SELECT id,'192.0.2.0/24','JP' FROM asns;
 INSERT INTO asn_region_scan_chunks(asn_id,cidr,country) SELECT asn_id,prefix,country FROM asn_prefixes`); err != nil {
		t.Fatal(err)
	}
	batches, err := a.claimASNPingBatches(ctx)
	if err != nil || len(batches) != 1 {
		t.Fatalf("claim: %v, %v", batches, err)
	}
	batch := batches[0]
	first, second := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	job := scanJob{CIDRs: []string{batch.cidr}, Input: scanInput{ASNID: batch.asnID, Country: "JP"}}
	check := func(want ...netip.Addr) {
		t.Helper()
		got, err := a.loadPingCandidates(ctx, job)
		if err != nil || len(got) != len(want) {
			t.Fatalf("candidates: %v, %v, want %v", got, err, want)
		}
		for _, ip := range want {
			if !got[ip] {
				t.Fatalf("missing %s in %v", ip, got)
			}
		}
	}
	check()
	if err := a.saveASNPingCandidates(ctx, batch, []netip.Addr{first, second, netip.MustParseAddr("::1"), netip.MustParseAddr("::ffff:192.0.2.1")}); err != nil {
		t.Fatal(err)
	}
	check(first, second)
	if _, err := a.db.Exec(ctx, `INSERT INTO ip_blacklist(ip) VALUES('192.0.2.2')`); err != nil {
		t.Fatal(err)
	}
	check(first)
	job.CIDRs = []string{"198.51.100.0/24"}
	check()
	job.CIDRs = []string{batch.cidr}
	job.Input.Country = "US"
	check()
	job.Input.Country = "JP"
	if _, err := a.db.Exec(ctx, `UPDATE asns SET region_countries='{}'`); err != nil {
		t.Fatal(err)
	}
	check()
	if err := a.saveASNPingCandidates(ctx, batch, []netip.Addr{first}); err == nil {
		t.Fatal("saved results after region was deselected")
	}
	if _, err := a.db.Exec(ctx, `UPDATE asns SET region_countries=ARRAY['JP'];
 UPDATE asn_region_scan_chunks SET ping_started_at=clock_timestamp()`); err != nil {
		t.Fatal(err)
	}
	if err := a.db.QueryRow(ctx, `SELECT ping_started_at FROM asn_region_scan_chunks`).Scan(&batch.at); err != nil {
		t.Fatal(err)
	}
	if err := a.saveASNPingCandidates(ctx, batch, []netip.Addr{netip.MustParseAddr("198.51.100.1")}); err == nil {
		t.Fatal("accepted a response outside the batch")
	}
	check(first)
	if err := a.saveASNPingCandidates(ctx, batch, nil); err != nil {
		t.Fatal(err)
	}
	check()
	var historical int
	if err := a.db.QueryRow(ctx, `SELECT count(*) FROM asn_ping_candidates`).Scan(&historical); err != nil || historical != 2 {
		t.Fatalf("lost historical ping responses: %d, %v", historical, err)
	}
	var covered bool
	if err := a.db.QueryRow(ctx, `SELECT last_scan_at IS NOT NULL FROM asn_region_scan_chunks`).Scan(&covered); err != nil || covered {
		t.Fatalf("ping alone advanced connectivity coverage: %t, %v", covered, err)
	}
	if _, err := a.db.Exec(ctx, `UPDATE asn_region_scan_chunks SET ping_completed_at=now()-interval '8 days',ping_started_at=now()-interval '8 days'`); err != nil {
		t.Fatal(err)
	}
	if batches, err := a.claimASNPingBatches(ctx); err != nil || len(batches) != 1 || time.Since(batches[0].at) > time.Minute {
		t.Fatalf("expired snapshot not scheduled again: %v, %v", batches, err)
	}
}
