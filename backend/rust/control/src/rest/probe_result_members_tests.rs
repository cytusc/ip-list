use super::*;

// The Rust endpoint accepts repeated measurements for an IP (unlike Go).
// Membership is deduplicated, not the incoming observations.
#[tokio::test]
async fn agent_results_keeps_rust_batch_semantics() {
    let Ok(dsn) = std::env::var("TEST_DATABASE_URL") else {
        return;
    };
    let cfg: tokio_postgres::Config = dsn.parse().unwrap();
    assert!(cfg.get_dbname().is_some_and(|n| n.ends_with("_test")));
    let pool = Pool::builder(Manager::new(cfg, NoTls))
        .max_size(1)
        .build()
        .unwrap();
    let conn = pool.get().await.unwrap();
    conn.batch_execute(r#"
        CREATE TEMP TABLE latency_probes (id uuid PRIMARY KEY,token_hash bytea,mode text,tcp_port int,enabled boolean,last_seen timestamptz,interval_seconds int DEFAULT 30);
        CREATE TEMP TABLE latency_probe_batches (probe_id uuid,batch_id text,PRIMARY KEY(probe_id,batch_id));
        CREATE TEMP TABLE latency_probe_results (probe_id uuid,ip inet,delay_ms float8,success boolean,checked_at timestamptz,mode text,tcp_port int);
        CREATE TEMP TABLE cf_ip_pool(ip inet,available boolean);
        CREATE TEMP TABLE shared_node_ip_pool(ip inet,available boolean);
        CREATE TEMP TABLE available_node_ip_pool(ip inet);
        CREATE TEMP TABLE ip_blacklist(ip inet);
        INSERT INTO cf_ip_pool VALUES('1.1.1.1',true),('1.1.1.3',true),('1.1.1.4',false),('1.1.1.6',true);
        INSERT INTO available_node_ip_pool VALUES('1.1.1.1'),('1.1.1.2'),('1.1.1.2');
        INSERT INTO shared_node_ip_pool VALUES('1.1.1.1',true),('1.1.1.5',true),('1.1.1.7',false);
        INSERT INTO ip_blacklist VALUES('1.1.1.6');
    "#).await.unwrap();
    let token = "isolated-rust-result-membership-fixture";
    conn.execute("INSERT INTO latency_probes(id,token_hash,mode,tcp_port,enabled,last_seen) VALUES('00000000-0000-4000-8000-000000000071',$1,'icmp',443,true,NULL)", &[&probe_token_hash(token)]).await.unwrap();
    drop(conn);
    let state = AppState {
        database: Some(pool.clone()),
        go: String::new(),
        origin: String::new(),
        internal: String::new(),
        web: PathBuf::new(),
        probe_bin: PathBuf::new(),
        probe_scripts: PathBuf::new(),
        redis: None,
        network_progress: Default::default(),
        secure_cookie: false,
        client: reqwest::Client::new(),
    };
    let mut headers = HeaderMap::new();
    headers.insert(
        header::AUTHORIZATION,
        format!("Bearer {token}").parse().unwrap(),
    );
    let post = |body: Value| {
        let state = state.clone();
        let headers = headers.clone();
        async move {
            let r = agent_results(State(state), headers, Bytes::from(body.to_string())).await;
            let code = r.status();
            let bytes = axum::body::to_bytes(r.into_body(), 4096).await.unwrap();
            (code, serde_json::from_slice::<Value>(&bytes).unwrap())
        }
    };
    let time = chrono::Utc::now().to_rfc3339();
    let rows: Vec<_> = [1, 1, 2, 3, 4, 5, 6, 7, 8]
        .map(|n| {
            json!({
                "ip": format!("1.1.1.{n}"),"success":true,"delay_ms":0,"checked_at":time
            })
        })
        .into();
    let batch = json!({"results":rows,"batch_id":"MEMBERTEST01234567890123456789"});
    assert_eq!(
        post(batch.clone()).await,
        (StatusCode::OK, json!({"saved":5}))
    );
    assert_eq!(post(batch).await, (StatusCode::OK, json!({"saved":0})));
    assert_eq!(
        post(json!({"mode":"tcp","tcp_port":443,"results":rows}))
            .await
            .0,
        StatusCode::CONFLICT
    );
    let conn = pool.get().await.unwrap();
    let count: i64 = conn
        .query_one(
            "SELECT count(*) FROM latency_probe_results WHERE ip='1.1.1.1' AND delay_ms=0.01",
            &[],
        )
        .await
        .unwrap()
        .get(0);
    assert_eq!(count, 2);
}
