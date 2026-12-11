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
    let tx = client.transaction().await.unwrap(); // freeze the calendar minute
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
    let expected: Vec<_> = (2..=20)
        .chain([22])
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
    assert_eq!(ips(&items), ["198.19.82.23"]);
    let (items, total, page, _, meta) = list("region=ZZ&page=2").await.unwrap();
    assert_eq!((total, page, items), (0, 1, json!([])));
    assert_eq!(meta["allTotal"], 21);

    // A fifth enabled probe is not silently ignored. It must also agree.
    db.batch_execute(
        "INSERT INTO latency_probes(id,name,token_hash,last_seen,heartbeat_at)
        VALUES('00000000-0000-4000-8000-000000000005','fixture-5',decode('05','hex'),now(),now())",
    )
    .await
    .unwrap();
    assert_eq!(list("").await.unwrap().1, 24);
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
    assert_eq!(list("").await.unwrap().1, 24);
    db.batch_execute("UPDATE latency_probes SET enabled=false WHERE name='fixture-5'")
        .await
        .unwrap();
    assert_eq!(list("").await.unwrap().1, 21);
    db.batch_execute("UPDATE latency_probes SET enabled=false WHERE name='fixture-4'")
        .await
        .unwrap();
    assert_eq!(list("").await.unwrap().1, 24);
    assert_eq!(
        db.query_one("SELECT count(*) FROM available_ip_snapshot", &[])
            .await
            .unwrap()
            .get::<_, i64>(0),
        24
    );
}
