//! Bounded, process-local timings for the admin UI. Never use a request string as a label.
use axum::{
    extract::{MatchedPath, Request, State},
    http::Method,
    middleware::{self, Next},
    response::Response,
    Router,
};
use serde_json::{json, Value};
use std::{
    io::Write,
    mem,
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};

#[derive(Clone, Copy)]
enum Route {
    Available,
    Links,
    Locations,
    DnsSummary,
    DnsFull,
    DnsRecords,
    DnsCandidates,
    DnsHistory,
    ProbeList,
    ProbeHistory,
    Other,
}
const LABELS: [&str; Route::Other as usize + 1] = [
    "available_ips",
    "available_links",
    "available_locations",
    "dns_summary",
    "dns_full",
    "dns_records",
    "dns_candidates",
    "dns_history",
    "probe_list",
    "probe_history",
    "managed_other",
];
const CLASSES: [&str; 6] = ["other", "1xx", "2xx", "3xx", "4xx", "5xx"];
const LIMITS_MS: [u32; 20] = [
    1, 3, 5, 10, 20, 35, 50, 75, 100, 150, 250, 500, 750, 1000, 2000, 3000, 5000, 10000, 30000,
    60000,
];
const WINDOW: Duration = Duration::from_secs(60);

/// Same raw-key / first-value / form-decoded "1" semantics as rest::query_value, without
/// allocating memory proportional to an untrusted query (the only encoding of "1" is %31).
pub(crate) fn dns_summary_requested(query: &str) -> bool {
    let value = query
        .split('&')
        .filter_map(|s| s.split_once('='))
        .find(|(key, _)| *key == "summary")
        .map(|(_, value)| value);
    matches!(value, Some("1" | "%31"))
}

fn classify(req: &Request) -> Option<Route> {
    if req.method() != Method::GET {
        return None;
    }
    let matched = req.extensions().get::<MatchedPath>()?.as_str();
    let last = || req.uri().path().rsplit('/').next().unwrap_or("");
    Some(match matched {
        "/api/available-ips" => Route::Available,
        "/api/available-ips/links" => Route::Links,
        "/api/available-ips/location" | "/api/available-ips/locations" => Route::Locations,
        "/api/dns" if dns_summary_requested(req.uri().query().unwrap_or("")) => Route::DnsSummary,
        "/api/dns" => Route::DnsFull,
        "/api/dns/:kind" => match last() {
            "records" => Route::DnsRecords,
            "candidates" => Route::DnsCandidates,
            "history" => Route::DnsHistory,
            _ => Route::Other,
        },
        "/api/lists/:kind" => match last() {
            "available-ips" => Route::Available,
            "dns-records" => Route::DnsRecords,
            "dns-candidates" => Route::DnsCandidates,
            "dns-history" => Route::DnsHistory,
            "latency-probes" => Route::ProbeList,
            _ => Route::Other,
        },
        "/api/latency-probes" => Route::ProbeList,
        "/api/latency-probes/:id/history" => Route::ProbeHistory,
        // These are not dashboard reads. Static pages, health and unmatched paths have no layer.
        path if path.starts_with("/api/probe-agent/") => return None,
        _ => Route::Other,
    })
}

#[derive(Clone, Copy, Default)]
struct Histogram {
    bins: [u64; LIMITS_MS.len() + 1],
}

impl Histogram {
    fn record(&mut self, duration: Duration) {
        let millis = duration.as_nanos().div_ceil(1_000_000);
        let i = LIMITS_MS.partition_point(|&upper| (upper as u128) < millis);
        self.bins[i] = self.bins[i].saturating_add(1);
    }
    fn upper(&self, count: u64, percent: u64) -> Option<u32> {
        let rank = (u128::from(count) * u128::from(percent)).div_ceil(100);
        let mut seen = 0u128;
        for (i, &n) in self.bins.iter().enumerate() {
            seen += u128::from(n);
            if seen >= rank {
                return LIMITS_MS.get(i).copied();
            }
        }
        None
    }
}

#[derive(Default)]
struct ReadTimings(Mutex<[[Histogram; CLASSES.len()]; LABELS.len()]>);

impl ReadTimings {
    fn record(&self, route: Route, status: u16, duration: Duration) {
        let class = usize::from(status / 100);
        let mut window = self.0.lock().unwrap_or_else(|e| e.into_inner());
        window[route as usize][if class < CLASSES.len() { class } else { 0 }].record(duration);
    }

    fn drain(&self, elapsed: Duration) -> Option<Value> {
        // Release the request-side lock before any formatting or journal I/O.
        let window = mem::take(&mut *self.0.lock().unwrap_or_else(|e| e.into_inner()));
        let mut groups = Vec::new();
        for (route, classes) in LABELS.iter().zip(window) {
            for (status, hist) in CLASSES.iter().zip(classes) {
                let count: u64 = hist.bins.iter().sum();
                if count == 0 {
                    continue;
                }
                groups.push(
                    json!({"route":route, "status":status, "n":count, "buckets":hist.bins,
                    "p50_le_ms":hist.upper(count,50), "p95_le_ms":hist.upper(count,95)}),
                );
            }
        }
        (!groups.is_empty()).then(|| {
            json!({"event":"admin_get_timing", "window_ms":elapsed.as_millis(),
            "bucket_le_ms":LIMITS_MS, "groups":groups})
        })
    }
}

async fn observe(State(stats): State<Arc<ReadTimings>>, req: Request, next: Next) -> Response {
    let Some(route) = classify(&req) else {
        return next.run(req).await;
    };
    let start = Instant::now();
    let response = next.run(req).await;
    stats.record(route, response.status().as_u16(), start.elapsed());
    response
}

pub(super) fn instrument<S: Clone + Send + Sync + 'static>(api: Router<S>) -> Router<S> {
    let stats = Arc::new(ReadTimings::default());
    let reporter = stats.clone();
    tokio::spawn(async move {
        let mut last = tokio::time::Instant::now();
        loop {
            // Never catch up by emitting back-to-back records after a delayed journal write.
            tokio::time::sleep(WINDOW).await;
            let now = tokio::time::Instant::now();
            let line = reporter.drain(now - last);
            last = now;
            if let Some(line) = line {
                // At most one journal write in flight, even if the sink stalls.
                let _ = tokio::task::spawn_blocking(move || {
                    let _ = writeln!(std::io::stderr().lock(), "{line}");
                })
                .await;
            }
        }
    });
    api.route_layer(middleware::from_fn_with_state(stats, observe))
}

#[cfg(test)]
mod tests;
