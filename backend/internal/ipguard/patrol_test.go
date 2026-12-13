package ipguard

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/metacubex/mihomo/listener/inbound"
	"github.com/redis/go-redis/v9"
)

func TestPatrolSelectionAndChanges(t *testing.T) {
	all := []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")}
	previous := map[string]scanResult{all[0].String(): {Status: "success", Delay: 42}, all[1].String(): {Status: "failed"}}
	for _, round := range []int{1, 13, 25} {
		ips, scope := patrolTargets(all, previous, round, 12)
		if len(ips) != 2 || scope != "full" {
			t.Fatal("full round omitted", round)
		}
	}
	ips, scope := patrolTargets(all, previous, 2, 12)
	if len(ips) != 1 || ips[0] != all[0] || scope != "available" {
		t.Fatal("unexpected retest scope")
	}
	if ips, scope = patrolTargets(all, nil, 2, 12); len(ips) != 2 || scope != "full" {
		t.Fatal("empty usable set did not fall back")
	}
	if ips, scope = patrolTargets(all, previous, 2, 1); len(ips) != 2 || scope != "full" {
		t.Fatal("every-round full mode failed")
	}
	for _, c := range []struct{ ip, status, change string }{
		{"192.0.2.1", "failed", "lost"}, {"192.0.2.2", "success", "recovered"},
		{"192.0.2.3", "success", "new"}, {"192.0.2.3", "failed", ""}, {"192.0.2.1", "success", ""},
	} {
		result := compareResult(scanResult{IP: c.ip, Status: c.status}, previous)
		if result.Change != c.change {
			t.Fatalf("unexpected transition: %+v", result)
		}
		if c.ip == "192.0.2.1" && (result.PreviousDelay == nil || *result.PreviousDelay != 42) {
			t.Fatal("previous delay lost")
		}
	}
}

func TestPatrolRedisLifecycle(t *testing.T) {
	redisURL := os.Getenv("TEST_REDIS_URL")
	if redisURL == "" {
		t.Skip("设置 TEST_REDIS_URL 可运行巡检集成测试")
	}
	a := paginationApp(t)
	t.Setenv("PROBE_KERNEL", "mihomo")
	options, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(options)
	defer rdb.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.redis, a.scanContext = rdb, ctx
	server, err := inbound.NewVless(&inbound.VlessOption{AllowInsecure: true, GrpcServiceName: "patrol", BaseOption: inbound.BaseOption{NameStr: "patrol-test", Listen: "127.0.0.1", Port: "0"}, Users: []inbound.VlessUser{{Username: "test", UUID: testUUID}}})
	if err != nil {
		t.Fatal(err)
	}
	tunnel := &probeTestTunnel{}
	tunnel.status.Store(503) // Reachability, not status-code policy.
	if err = server.Listen(tunnel); err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	address := netip.MustParseAddrPort(server.Address())
	raw := fmt.Sprintf("vless://%s@original.invalid:%d?security=none&type=grpc&serviceName=patrol", testUUID, address.Port())
	template, _, err := parseShare(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.db.Exec(ctx, `INSERT INTO asns(asn_number,region_countries) VALUES(64512,ARRAY['JP']);
 INSERT INTO asn_prefixes(asn_id,prefix,country) SELECT id,'127.0.0.0/29','JP' FROM asns;
 INSERT INTO asn_region_scan_chunks(asn_id,cidr,country,ping_completed_at) SELECT asn_id,prefix,country,now() FROM asn_prefixes;
 INSERT INTO asn_ping_candidates(asn_id,cidr,ip,last_ping_at)
 SELECT asn_id,cidr,ip,ping_completed_at FROM asn_region_scan_chunks CROSS JOIN (VALUES ('127.0.0.2'::inet)) v(ip)`); err != nil {
		t.Fatal(err)
	}
	if _, err = a.db.Exec(ctx, `INSERT INTO nodes(name,address,port,share_uri) VALUES('patrol','original.invalid',$1,$2)`, int(address.Port()), raw); err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("%032x", time.Now().UnixNano())
	input := scanInput{URL: "http://probe.example/", Timeout: 1000, Concurrency: 2, IntervalMinutes: 1, FullEvery: 12}
	job := scanJob{ID: id, Input: input, Protocol: connectivityProtocol, ConfigHash: fmt.Sprintf("%x", md5.Sum([]byte(raw))), CIDRs: []string{"127.0.0.0/29"}, Round: 1, Scope: "full", Status: "running", StartedAt: time.Now().UTC()}
	lock := job.lockKey()
	locked, err := rdb.SetNX(ctx, lock, id, 45*time.Second).Result()
	if err != nil || !locked {
		t.Fatal("test Redis has an active scan", err)
	}
	defer rdb.Del(context.Background(), scanKey(id), scanKey(id)+":cancel")
	if _, err = a.db.Exec(ctx, `INSERT INTO node_scan_schedules(protocol,job_id,job) VALUES($1,$2,'{}')`, job.Protocol, id); err != nil {
		t.Fatal(err)
	}
	if !a.savePatrol(&job) {
		t.Fatal("initial save failed")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := a.runPatrol(job, template, 500*time.Millisecond); err != nil {
			t.Error(err)
		}
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("patrol did not stop")
		}
	}()
	wait := func(round int) scanJob {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			data, err := rdb.Get(ctx, scanKey(id)).Bytes()
			var current scanJob
			if err == nil && json.Unmarshal(data, &current) == nil && current.Round == round && current.Status == "waiting" {
				return current
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("round %d did not finish", round)
		return scanJob{}
	}
	first := wait(1)
	var schedule scanJob
	if err = a.db.QueryRow(ctx, `SELECT job FROM node_scan_schedules WHERE job_id=$1`, id).Scan(&schedule); err != nil ||
		len(schedule.Results) != 0 || schedule.NextRunAt == nil || schedule.Completed != first.Completed || len(first.Results) != first.Total {
		t.Fatalf("schedule=%+v live results=%d err=%v", schedule, len(first.Results), err)
	}
	if first.Total != 8 || first.Success != 1 || first.NextRunAt == nil || first.Input.Concurrency != 300 {
		t.Fatalf("first discovery: %+v", first)
	}
	var stored, visible int
	if err = a.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM node_ip_pool),
 (SELECT count(*) FROM available_node_ip_pool WHERE ip='127.0.0.1')`).Scan(&stored, &visible); err != nil || stored != 1 || visible != 1 {
		t.Fatalf("pool rows=%d, visible successes=%d: %v", stored, visible, err)
	}
	_ = server.Close()
	second := wait(2)
	if second.Scope != "available" || second.Total != 1 || second.Success != 0 || second.Results[0].Change != "lost" {
		t.Fatalf("retest: %+v", second)
	}
	if _, err = a.db.Exec(ctx, `UPDATE asn_region_scan_chunks SET ping_completed_at=now()`); err != nil {
		t.Fatal(err)
	}
	third := wait(3)
	if third.Scope != "full" || third.Total != 8 || third.Completed != 8 {
		t.Fatalf("missing Ping candidates prevented discovery: %+v", third)
	}
	if err = a.db.QueryRow(ctx, `SELECT count(*) FROM available_node_ip_pool WHERE ip='127.0.0.1'`).Scan(&visible); err != nil || visible != 1 {
		t.Fatalf("previous success was lost: visible=%d err=%v", visible, err)
	}
	if err = rdb.Set(ctx, scanKey(id)+":cancel", "1", scanTTL).Err(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("waiting patrol failed to cancel")
	}
	data, _ := rdb.Get(ctx, scanKey(id)).Bytes()
	if err = json.Unmarshal(data, &job); err != nil || job.Status != "cancelled" || job.NextRunAt != nil {
		t.Fatalf("cancel state: %+v %v", job, err)
	}
	if rdb.Exists(ctx, lock).Val() != 0 {
		t.Fatal("lease was not released")
	}
}
