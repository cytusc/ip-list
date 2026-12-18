use super::available_ip_data_for_pair;
use serde_json::{json, Value};

// Exercises the page's production list reader, including filters, page clamping
// and per-page strips. No DNS writes or callbacks: all fixtures are temporary.
#[tokio::test]
async fn four_probe_visibility_counts_before_list_pagination() {
    let Ok(dsn) = std::env::var("TEST_DATABASE_URL") else {
        return;
    };
    let config: tokio_postgres::Config = dsn.parse().unwrap();
    assert!(config
        .get_dbname()
        .is_some_and(|name| name.ends_with("_test")));
    let (mut client, conn) = config.connect(tokio_postgres::NoTls).await.unwrap();
    tokio::spawn(conn);
    let tx = client.transaction().await.unwrap(); // freeze the as-of time for every request
    let db = tx.client();
    db.batch_execute(r#"
        CREATE TEMP TABLE available_ip_snapshot (LIKE public.available_ip_snapshot INCLUDING DEFAULTS);
        CREATE TEMP TABLE latency_probes (LIKE public.latency_probes INCLUDING DEFAULTS);
        CREATE TEMP TABLE latency_probe_results (LIKE public.latency_probe_results INCLUDING DEFAULTS INCLUDING IDENTITY);
        CREATE TEMP TABLE list_counters(name text,value bigint);
        CREATE TEMP TABLE dns_settings(id bool,config jsonb);
        CREATE TEMP TABLE dns_sync_runs(id bigint,report jsonb);
        INSERT INTO dns_settings VALUES(true,'{}');
    "#).await.unwrap();
    db.batch_execute(include_str!("available_ip_visibility_fixture.sql"))
        .await
        .unwrap();

    let list = |query| available_ip_data_for_pair(db, query, "", "");
    let ips = |items: &Value| {
        items
            .as_array()
            .unwrap()
            .iter()
            .map(|row| row["ip"].as_str().unwrap().to_owned())
            .collect::<Vec<_>>()
    };
    let (items, total, page, _, meta) = list("page=1&size=20").await.unwrap();
    assert_eq!((total, page), (21, 1));
    let expected: Vec<_> = (2..=25)
        .filter(|n| ![12, 17, 21, 24].contains(n))
        .map(|n| format!("198.19.82.{n}"))
        .collect();
    assert_eq!(ips(&items), expected); // no underfilled first page
    assert_eq!(meta["allTotal"], 21);
    assert_eq!(meta["tierCounts"]["unknown"], 21);
    assert_eq!(meta["countries"], json!(["HK"]));
    assert_eq!(meta["providers"], json!(["visible"]));
    assert_eq!(items[0]["probe_delays"].as_array().unwrap().len(), 4);
    assert_eq!(items[0]["probe_delays"][3]["fresh"], false);
    assert_eq!(items[2]["probe_delays"][3]["delay_ms"], 500.0);

    let (items, total, page, _, _) =
        list("page=99&size=20&node_dns_status=disabled&protocol=grpc&sort=probe_delay")
            .await
            .unwrap();
    assert_eq!((total, page, items.as_array().unwrap().len()), (21, 2, 1));
    let (items, _, page, _, _) = list("page=2&size=20").await.unwrap();
    assert_eq!(page, 2);
    assert_eq!(ips(&items), ["198.19.82.28"]);
    let (items, total, page, _, meta) = list("region=ZZ&page=2").await.unwrap();
    assert_eq!((total, page, items), (0, 1, json!([])));
    assert_eq!(meta["allTotal"], 21);

    db.batch_execute(r#"
        UPDATE dns_settings SET config='{"enabled":true,"website_enabled":true,"domain":"d.invalid"}';
        INSERT INTO dns_sync_runs VALUES (1, '{"mode":"sync","domain":"d.invalid","records":[
          {"type":"A","name":"hk.d.invalid","applied":true,"desired":["198.19.82.2","198.19.82.3","198.19.82.3","198.19.82.12"]},
          {"type":"A","name":"url.d.invalid","applied":false,"current":["198.19.82.3"],"desired":["198.19.82.2"]}
        ]}');
    "#).await.unwrap();
    let (items, total, _, _, meta) = list("node_dns_status=synced&url_dns_status=not_synced").await.unwrap();
    assert_eq!((total, ips(&items)), (1, vec!["198.19.82.2".to_string()]));
    assert_eq!(items[0]["node_dns_status"], "synced");
    assert_eq!(items[0]["url_dns_status"], "not_synced");
    assert_eq!(meta["allTotal"], 21);
    let (items, total, _, _, _) = list("node_dns_status=synced&url_dns_status=synced").await.unwrap();
    assert_eq!((total, ips(&items)), (1, vec!["198.19.82.3".to_string()]));
    assert_eq!(list("node_dns_status=disabled").await.unwrap().1, 0);
    assert_eq!(list("node_dns_status=not_synced&url_dns_status=not_synced").await.unwrap().1, 19);

    // Search uses the same decision as list/facets; .12 crosses a 1 ms minute
    // boundary, .26 has no current-minute reports, .17 is only just fresh
    // per probe, and .27 has an older success before a new qualifying outage.
    for n in [12, 17, 26, 27] {
        let query = format!("search=198.19.82.{n}");
        let result = available_ip_data_for_pair(db, &query, "", "")
            .await
            .unwrap();
        assert_eq!(result.1, 0, "must hide .{n}");
    }

    for n in [3, 15, 16, 18, 19, 20, 22, 23, 25, 28] {
        let query = format!("search=198.19.82.{n}");
        let result = available_ip_data_for_pair(db, &query, "", "")
            .await
            .unwrap();
        assert_eq!(result.1, 1, "incomplete evidence must retain .{n}");
    }

    // A fifth enabled probe is not silently ignored. It must also agree.
    db.batch_execute(
        "INSERT INTO latency_probes(id,name,token_hash,last_seen,heartbeat_at)
        VALUES('00000000-0000-4000-8000-000000000005','fixture-5',decode('05','hex'),now(),now())",
    )
    .await
    .unwrap();
    assert_eq!(list("").await.unwrap().1, 28);
    db.batch_execute(
        "INSERT INTO latency_probe_results(probe_id,ip,mode,tcp_port,delay_ms,success,checked_at)
        SELECT '00000000-0000-4000-8000-000000000005',ip,mode,tcp_port,delay_ms,success,checked_at
        FROM latency_probe_results WHERE probe_id='00000000-0000-4000-8000-000000000001'",
    )
    .await
    .unwrap();
    assert_eq!(list("").await.unwrap().1, 21);
    db.batch_execute(
        "UPDATE latency_probes SET last_seen=now()-interval '1 day' WHERE name='fixture-5'",
    )
    .await
    .unwrap();
    assert_eq!(list("").await.unwrap().1, 28);
    db.batch_execute("UPDATE latency_probes SET enabled=false WHERE name='fixture-5'")
        .await
        .unwrap();
    assert_eq!(list("").await.unwrap().1, 21);
    db.batch_execute("UPDATE latency_probes SET enabled=false WHERE name='fixture-4'")
        .await
        .unwrap();
    assert_eq!(list("").await.unwrap().1, 28);
    db.batch_execute("UPDATE latency_probes SET enabled=false WHERE name='fixture-3'")
        .await
        .unwrap();
    assert_eq!(list("").await.unwrap().1, 28); // only two enabled
    db.batch_execute(
        "UPDATE latency_probes SET enabled=true WHERE name IN ('fixture-3','fixture-4')",
    )
    .await
    .unwrap();

    // A single success after an otherwise confirmed outage immediately brings
    // the address back on the next list read, not at the next minute boundary.
    db.batch_execute(
        "INSERT INTO latency_probe_results(probe_id,ip,mode,tcp_port,delay_ms,success,checked_at)
         SELECT id,'198.19.82.12',mode,tcp_port,999,true,now() FROM latency_probes WHERE name='fixture-4'",
    )
    .await
    .unwrap();
    let (items, total, _, _, meta) = list("search=198.19.82.12").await.unwrap();
    assert_eq!((total, ips(&items)), (1, vec!["198.19.82.12".to_owned()]));
    assert_eq!(meta["allTotal"], 22);

    assert_eq!(
        db.query_one("SELECT count(*) FROM available_ip_snapshot", &[])
            .await
            .unwrap()
            .get::<_, i64>(0),
        28
    );

    // Exercise the short prefix and the bounded exact path through the list
    // reader, including a 128/129 split and a late sub-millisecond boundary.
    db.batch_execute(include_str!("available_ip_visibility_prefix_fixture.sql"))
        .await
        .unwrap();
    let (items, total, page, _, meta) = list("search=198.19.83.&page=1&size=20").await.unwrap();
    assert_eq!((total, page), (3, 1));
    assert_eq!(ips(&items), ["198.19.83.2", "198.19.83.3", "198.19.83.6"]);
    assert_eq!(meta["allTotal"], 25);

    // Test the global necessary condition in isolation from all other IPs.
    // These temp-table probes have a 126s freshness window. A future failure
    // cannot make an exactly-expired quorum fresh, but 1us inside can.
    db.batch_execute(
        "TRUNCATE latency_probe_results;
         UPDATE latency_probes SET interval_seconds=30 WHERE enabled;
         INSERT INTO latency_probe_results(probe_id,ip,mode,tcp_port,success,checked_at)
         SELECT id,'198.19.83.1',mode,CASE WHEN mode='tcp' THEN tcp_port ELSE 0 END,false,
                now()-age*interval '1 us' FROM latency_probes
                CROSS JOIN unnest(ARRAY[-1,126000000,146000000,166000000,186000000])age WHERE enabled",
    )
    .await
    .unwrap();
    assert_eq!(list("search=198.19.83.1").await.unwrap().1, 1);
    db.batch_execute("UPDATE latency_probe_results SET checked_at=checked_at+interval '1 us' WHERE checked_at<=now()")
        .await.unwrap();
    assert_eq!(list("search=198.19.83.1").await.unwrap().1, 0);

    // A large configured window bypasses the cheap precheck. A complete run
    // older than five minutes is still confirmed by the original per-IP rule.
    db.batch_execute(
        "UPDATE latency_probes SET interval_seconds=600 WHERE enabled;
         UPDATE latency_probe_results SET checked_at=checked_at-interval '10 minutes' WHERE checked_at<=now()",
    )
    .await
    .unwrap();
    assert_eq!(list("search=198.19.83.1").await.unwrap().1, 0);
}
