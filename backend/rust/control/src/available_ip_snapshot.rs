//! Rust owner of the existing read-model maintenance schedule.
//! The advisory lock and projection are shared with the rollback Go owner.

use crate::{log_repeated, rest::PROBE_TARGET_POOL};
use deadpool_postgres::Pool;
use std::time::{Duration, Instant};
use tokio_postgres::{Client, IsolationLevel};

const SNAPSHOT: &str = include_str!("../../../internal/ipguard/available_ip_snapshot.sql");
const SIGNATURE: &str =
    include_str!("../../../internal/ipguard/available_ip_snapshot_signature.sql");
const LOCK: &str =
    "SELECT pg_try_advisory_xact_lock(736429103,'available_ip_snapshot'::regclass::oid::int)";
const POLL: Duration = Duration::from_secs(60);
const FORCE_REFRESH: Duration = Duration::from_secs(300);

#[derive(Default)]
struct SnapshotState {
    last: Option<(String, Instant)>,
}

#[derive(Debug, PartialEq, Eq)]
enum Outcome {
    Locked,
    Unchanged,
    Reconciled(i64),
}

impl SnapshotState {
    async fn refresh(
        &mut self,
        db: &mut Client,
        now: Instant,
    ) -> Result<Outcome, tokio_postgres::Error> {
        let tx = db
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .start()
            .await?;
        tx.batch_execute("SET LOCAL statement_timeout='25s'")
            .await?;
        if !tx.query_one(LOCK, &[]).await?.get::<_, bool>(0) {
            return Ok(Outcome::Locked);
        }
        let signature: String = tx.query_one(SIGNATURE, &[]).await?.get(0);
        let reconcile = !self.last.as_ref().is_some_and(|(old, at)| {
            *old == signature && now.saturating_duration_since(*at) < FORCE_REFRESH
        });
        let outcome = if reconcile {
            Outcome::Reconciled(tx.query_one(SNAPSHOT, &[]).await?.get(0))
        } else {
            Outcome::Unchanged
        };
        let counters = format!(
            "INSERT INTO list_counters(name,value,updated_at)
             SELECT 'certificate_issues',count(*),now() FROM node_ip_pool WHERE certificate->>'status'='invalid'
             UNION ALL SELECT 'probe_targets',count(*),now() FROM ({PROBE_TARGET_POOL}) p
             ON CONFLICT(name) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at"
        );
        tx.execute(&counters, &[]).await?;
        tx.commit().await?;
        if reconcile {
            self.last = Some((signature, now));
        }
        Ok(outcome)
    }
}

pub(crate) async fn maintain(pool: Pool) {
    let mut snapshot = SnapshotState::default();
    let mut ticks = tokio::time::interval(POLL);
    ticks.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    loop {
        ticks.tick().await;
        let started = Instant::now();
        let attempt = async {
            let mut db = pool.get().await.map_err(|e| e.to_string())?;
            snapshot
                .refresh(&mut db, started)
                .await
                .map_err(|e| e.to_string())
        };
        match tokio::time::timeout(Duration::from_secs(30), attempt).await {
            Ok(Ok(Outcome::Reconciled(changed))) if started.elapsed() > Duration::from_secs(1) => {
                eprintln!(
                    "rust available IP snapshot: changed={changed} elapsed={:?}",
                    started.elapsed()
                );
            }
            Ok(Ok(_)) => (),
            Ok(Err(err)) => log_repeated("rust available IP snapshot", &err),
            Err(_) => log_repeated("rust available IP snapshot", "timed out after 30 seconds"),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn snapshot_loop_reconciles_changes_preserves_rollback_and_counts() {
        let Ok(dsn) = std::env::var("TEST_DATABASE_URL") else {
            return;
        };
        let config: tokio_postgres::Config = dsn.parse().unwrap();
        assert!(config
            .get_dbname()
            .is_some_and(|name| name.ends_with("_test")));
        let (mut db, conn) = config.connect(tokio_postgres::NoTls).await.unwrap();
        tokio::spawn(conn);
        db.batch_execute(r#"
            CREATE TEMP TABLE available_ip_snapshot (LIKE public.available_ip_snapshot INCLUDING ALL);
            CREATE TEMP TABLE snapshot_source (LIKE public.available_ip_snapshot INCLUDING ALL);
            CREATE TEMP VIEW available_ip_snapshot_source AS
                SELECT ip,asn,provider,country,protocols,checks,last_checked_at FROM snapshot_source;
            CREATE TEMP TABLE node_ip_pool(ip inet,protocol text,config_hash text,delay_ms bigint,checked_at timestamptz,available bool,certificate jsonb);
            CREATE TEMP TABLE cf_ip_pool(ip inet,available bool);
            CREATE TEMP TABLE available_node_ip_pool(ip inet);
            CREATE TEMP TABLE shared_node_ip_pool(ip inet,available bool);
            CREATE TEMP TABLE ip_location_overrides(ip inet,country text);
            CREATE TEMP TABLE dns_ip_locations(ip inet,country text,policy_version int);
            CREATE TEMP TABLE ip_blacklist(ip inet);
            CREATE TEMP TABLE nodes (enabled bool, share_uri text);
            CREATE TEMP TABLE networks(id int);
            CREATE TEMP TABLE asns(id int);
            CREATE TEMP TABLE asn_prefixes(id int);
            CREATE TEMP TABLE list_counters(name text PRIMARY KEY,value bigint,updated_at timestamptz);
            INSERT INTO snapshot_source(ip,country) VALUES ('192.0.2.1','HK');
            INSERT INTO node_ip_pool VALUES ('192.0.2.2','grpc','node',1,now(),true,'{"status":"invalid"}');
            INSERT INTO shared_node_ip_pool VALUES ('192.0.2.1',true);
            INSERT INTO cf_ip_pool VALUES ('192.0.2.1',true),('192.0.2.2',true);
        "#).await.unwrap();
        let mut state = SnapshotState::default();
        let now = Instant::now();
        assert_eq!(
            state.refresh(&mut db, now).await.unwrap(),
            Outcome::Reconciled(1)
        );
        // Use a new session-local stats snapshot before checking the unchanged path;
        // assigning no source rows changes none of the signature inputs.
        assert_eq!(
            state
                .refresh(&mut db, now + Duration::from_secs(60))
                .await
                .unwrap(),
            Outcome::Unchanged
        );
        assert_eq!(
            db.query_one(
                "SELECT value FROM list_counters WHERE name='probe_targets'",
                &[]
            )
            .await
            .unwrap()
            .get::<_, i64>(0),
            2
        );
        assert_eq!(
            db.query_one(
                "SELECT value FROM list_counters WHERE name='certificate_issues'",
                &[]
            )
            .await
            .unwrap()
            .get::<_, i64>(0),
            1
        );
        db.batch_execute("DELETE FROM snapshot_source; INSERT INTO snapshot_source(ip,country) VALUES ('192.0.2.3','SG');").await.unwrap();
        assert_eq!(
            state.refresh(&mut db, now + FORCE_REFRESH).await.unwrap(),
            Outcome::Reconciled(2)
        );
        assert_eq!(
            db.query_one("SELECT host(ip) FROM available_ip_snapshot", &[])
                .await
                .unwrap()
                .get::<_, String>(0),
            "192.0.2.3"
        );
        // On a failed transaction the in-memory marker must not advance.
        db.batch_execute("INSERT INTO snapshot_source(ip,country) VALUES ('192.0.2.4','JP');
            ALTER TABLE list_counters RENAME TO lost_counters; CREATE TEMP TABLE list_counters(unrelated int);").await.unwrap();
        assert!(state
            .refresh(&mut db, now + 2 * FORCE_REFRESH)
            .await
            .is_err());
        assert_eq!(state.last.as_ref().unwrap().1, now + FORCE_REFRESH);
        assert_eq!(
            db.query_one("SELECT count(*) FROM available_ip_snapshot", &[])
                .await
                .unwrap()
                .get::<_, i64>(0),
            1
        );
    }
}
