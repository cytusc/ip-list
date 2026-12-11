use super::{DNS_STATUS_DETAIL_SQL, DNS_STATUS_SUMMARY_SQL};
use serde_json::{json, Value};

#[tokio::test]
async fn dns_summary_projection_preserves_report_shape() {
    let Ok(dsn) = std::env::var("TEST_DATABASE_URL") else {
        return;
    };
    let cfg: tokio_postgres::Config = dsn.parse().unwrap();
    assert!(cfg.get_dbname().is_some_and(|name| name.ends_with("_test")));
    let (mut c, connection) = cfg.connect(tokio_postgres::NoTls).await.unwrap();
    tokio::spawn(connection);
    let tx = c.transaction().await.unwrap();
    let db = tx.client();
    db.batch_execute(r#"
        CREATE TEMP TABLE dns_settings (id boolean, config jsonb, running boolean, requested text,
                                        next_run_at timestamptz, report jsonb);
        INSERT INTO dns_settings VALUES (true,'{"enabled":true,"website_enabled":true,"domain":"d.invalid"}',
                                         false,'',now(),'{}');
    "#).await.unwrap();
    let report: Value = json!({
        "mode":"sync", "domain":"d.invalid", "candidate_count":-1,
        "candidates": (0..2674).map(|i| json!({"ip": i, "reason": "example"})).collect::<Vec<_>>(),
        "records":[
            {"type":"A","name":"jp.d.invalid","applied":true,
             "current":["192.0.2.3"],"desired":["192.0.2.1"]},
            {"type":"A","name":"url.d.invalid","applied":false,
             "current":["192.0.2.2"],"desired":["192.0.2.3"]},
            {"type":"AAAA","name":"jp.d.invalid","applied":true,"desired":["192.0.2.3"]}
        ],
        "future":{"detail":[null,1,2]}, "interrupted":false
    });
    let cases = [
        json!({}),
        Value::Null,
        json!(false),
        json!(2),
        json!("legacy"),
        json!([1, 2]),
        json!({"candidates":null,"records":"legacy"}),
        json!({"candidates":{"other":1}}),
        json!({"candidate_count":-1,"candidates":[],"keep_null":null}),
        report.clone(),
    ];
    for case in cases {
        db.execute(
            "UPDATE dns_settings SET report=$1::text::jsonb",
            &[&case.to_string()],
        )
        .await
        .unwrap();
        let detail = db.query_one(DNS_STATUS_DETAIL_SQL, &[]).await.unwrap();
        let mut expected: Value = serde_json::from_str(detail.get::<_, &str>(4)).unwrap();
        assert_eq!(expected, case);
        if let Some(o) = expected.as_object_mut() {
            let count = o
                .remove("candidates")
                .and_then(|x| x.as_array().map(Vec::len))
                .unwrap_or(0);
            o.remove("records");
            o.insert("candidate_count".into(), json!(count));
        }
        let summary = db.query_one(DNS_STATUS_SUMMARY_SQL, &[]).await.unwrap();
        assert_eq!(
            serde_json::from_str::<Value>(summary.get::<_, &str>(4)).unwrap(),
            expected
        );
    }
}
