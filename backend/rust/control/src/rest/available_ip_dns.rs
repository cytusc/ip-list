use super::*;
use std::collections::HashSet;

// A DNS report contains only a few assigned IPs. Apply that sparse set in
// PostgreSQL rather than exporting the entire candidate pool and returning it
// as a CSV substring search for every candidate.
pub(super) const FILTER: &str = r#", dns_filtered AS (
    SELECT c.* FROM filtered c
    WHERE CASE $6::int
        WHEN 0 THEN true
        WHEN 1 THEN host(c.ip) = ANY($7::text[])
        WHEN 2 THEN host(c.ip) <> ALL($7::text[])
        ELSE false END
    AND CASE $8::int
        WHEN 0 THEN true
        WHEN 1 THEN host(c.ip) = ANY($9::text[])
        WHEN 2 THEN host(c.ip) <> ALL($9::text[])
        ELSE false END
)"#;

pub(super) struct Layer {
    default: &'static str,
    synced: HashSet<String>,
}

impl Default for Layer {
    fn default() -> Self {
        Self {
            default: "unknown",
            synced: HashSet::new(),
        }
    }
}

impl Layer {
    pub(super) fn status(&self, ip: &str) -> &'static str {
        if self.synced.contains(ip) {
            "synced"
        } else {
            self.default
        }
    }

    pub(super) fn filter(&self, requested: &str) -> (i32, Vec<&str>) {
        let mode = match requested {
            "" | "all" => 0,
            "synced" => 1,
            default if default == self.default => 2,
            _ => 3,
        };
        let hits = if matches!(mode, 1 | 2) {
            self.synced.iter().map(String::as_str).collect()
        } else {
            Vec::new()
        };
        (mode, hits)
    }
}

#[derive(Default)]
pub(super) struct Projection {
    pub(super) node: Layer,
    pub(super) website: Layer,
}

impl Projection {
    fn from_report(config: &Value, report: &Value) -> Self {
        let mut projection = Self::default();
        if config.get("enabled").and_then(Value::as_bool) != Some(true) {
            projection.node.default = "disabled";
        }
        if config.get("website_enabled").and_then(Value::as_bool) != Some(true) {
            projection.website.default = "disabled";
        }
        let Some(domain) = config
            .get("domain")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
        else {
            return projection;
        };
        if report.get("mode").and_then(Value::as_str) != Some("sync")
            || report.get("domain").and_then(Value::as_str) != Some(domain)
        {
            return projection;
        }
        let default = if report
            .get("error")
            .and_then(Value::as_str)
            .unwrap_or("")
            .is_empty()
        {
            "not_synced"
        } else {
            "unknown"
        };
        projection.node.default = default;
        projection.website.default = default;
        let website = format!("url.{domain}");
        for record in report
            .get("records")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
        {
            if record.get("type").and_then(Value::as_str) != Some("A") {
                continue;
            }
            let layer = if record
                .get("name")
                .and_then(Value::as_str)
                .is_some_and(|name| name.eq_ignore_ascii_case(&website))
            {
                &mut projection.website
            } else {
                &mut projection.node
            };
            let key = if record.get("applied").and_then(Value::as_bool) == Some(true) {
                "desired"
            } else {
                "current"
            };
            for ip in record
                .get(key)
                .and_then(Value::as_array)
                .into_iter()
                .flatten()
                .filter_map(Value::as_str)
            {
                layer.synced.insert(ip.to_string());
            }
        }
        projection
    }

    pub(super) async fn load(client: &tokio_postgres::Client) -> Result<Self, Response> {
        let row = client.query_opt(
            "SELECT config::text,COALESCE((SELECT report::text FROM dns_sync_runs WHERE report->>'mode'='sync' ORDER BY id DESC LIMIT 1),'{}') FROM dns_settings WHERE id",
            &[],
        ).await.map_err(db_failure)?;
        let Some(row) = row else {
            return Ok(Self::default());
        };
        let config: Value = serde_json::from_str(row.get(0)).unwrap_or(Value::Null);
        let report: Value = serde_json::from_str(row.get(1)).unwrap_or(Value::Null);
        Ok(Self::from_report(&config, &report))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn projection_preserves_current_desired_failures_and_domain_scope() {
        let config = json!({"enabled": true, "website_enabled": false, "domain": "d.invalid"});
        let old = Projection::from_report(&config, &json!({"mode":"sync","domain":"old.invalid"}));
        assert_eq!(
            (
                old.node.status("192.0.2.1"),
                old.website.status("192.0.2.1")
            ),
            ("unknown", "disabled")
        );
        let report = json!({"mode":"sync","domain":"d.invalid","error":"partial","records":[
            {"type":"A","name":"jp.d.invalid","applied":true,"current":["192.0.2.9"],"desired":["192.0.2.1"]},
            {"type":"A","name":"URL.D.INVALID","applied":false,"current":["192.0.2.2"],"desired":["192.0.2.8"]},
            {"type":"AAAA","name":"jp.d.invalid","applied":true,"desired":["192.0.2.3"]}
        ]});
        let view = Projection::from_report(&config, &report);
        assert_eq!(view.node.status("192.0.2.1"), "synced");
        assert_eq!(view.website.status("192.0.2.2"), "synced");
        for ip in ["192.0.2.3", "192.0.2.8", "192.0.2.9"] {
            assert_eq!(
                (view.node.status(ip), view.website.status(ip)),
                ("unknown", "unknown")
            );
        }
        assert_eq!(view.node.filter("synced"), (1, vec!["192.0.2.1"]));
        assert_eq!(view.node.filter("unknown"), (2, vec!["192.0.2.1"]));
        assert_eq!(view.node.filter("disabled"), (3, vec![]));
        assert_eq!(view.node.filter("all"), (0, vec![]));
    }

    #[tokio::test]
    #[ignore = "explicit PostgreSQL microbenchmark on a disposable loopback database"]
    async fn dns_filter_stage_benchmark() {
        let dsn =
            std::env::var("TEST_DATABASE_URL").expect("a disposable test PostgreSQL is required");
        let config: tokio_postgres::Config = dsn.parse().unwrap();
        assert!(config
            .get_dbname()
            .is_some_and(|name| name.ends_with("_test")));
        assert!(config
            .get_hosts()
            .iter()
            .all(|h| matches!(h, tokio_postgres::config::Host::Tcp(h) if h == "127.0.0.1")));
        let (mut client, conn) = config.connect(tokio_postgres::NoTls).await.unwrap();
        tokio::spawn(conn);
        let tx = client.transaction().await.unwrap();
        let db = tx.client();
        db.batch_execute(
            "SET LOCAL statement_timeout='30s'; CREATE TEMP TABLE bench_ips(ip inet PRIMARY KEY)",
        )
        .await
        .unwrap();
        let baseline = db.prepare(
            "SELECT count(*) FROM bench_ips c WHERE position(','||host(c.ip)||',' in ','||$1::text||',')>0"
        ).await.unwrap();
        // Same filter fragment used by both production list and tier queries.
        let mut sql = FILTER.to_string();
        for (old, new) in [("$6", "$1"), ("$7", "$2"), ("$8", "$3"), ("$9", "$4")] {
            sql = sql.replace(old, new);
        }
        let sparse = db
            .prepare(&format!(
                "WITH filtered AS (SELECT * FROM bench_ips){sql} SELECT count(*) FROM dns_filtered"
            ))
            .await
            .unwrap();
        for size in [5_000_i64, 20_000] {
            db.execute("INSERT INTO bench_ips SELECT inet '198.18.0.0'+i FROM generate_series(1,$1::bigint) AS i ON CONFLICT DO NOTHING", &[&size]).await.unwrap();
            db.batch_execute("ANALYZE bench_ips").await.unwrap();
            let csv: String = db.query_one("SELECT string_agg(host(ip),',' ORDER BY ip) FROM bench_ips WHERE ip<>inet '198.18.0.1'", &[]).await.unwrap().get(0);
            let hits = ["198.18.0.1"];
            let no_hits: [&str; 0] = [];
            let mut old_time = Vec::new();
            let mut new_time = Vec::new();
            for round in 0..6 {
                for old in if round % 2 == 0 {
                    [true, false]
                } else {
                    [false, true]
                } {
                    let start = Instant::now();
                    let result = if old {
                        db.query_one(&baseline, &[&csv]).await
                    } else {
                        db.query_one(&sparse, &[&2_i32, &&hits[..], &0_i32, &&no_hits[..]])
                            .await
                    }
                    .unwrap();
                    assert_eq!(result.get::<_, i64>(0), size - 1);
                    if round > 0 {
                        if old { &mut old_time } else { &mut new_time }.push(start.elapsed());
                    }
                }
            }
            old_time.sort_unstable();
            new_time.sort_unstable();
            println!(
                "{size} candidates: baseline={:?}; sparse={:?}; {:.2}x median",
                old_time[2],
                new_time[2],
                old_time[2].as_secs_f64() / new_time[2].as_secs_f64()
            );
        }
    }
}
