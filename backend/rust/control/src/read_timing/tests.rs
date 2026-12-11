use super::*;
use axum::{
    http::StatusCode,
    routing::{get, post},
};
use std::collections::BTreeMap;

#[test]
fn summary_value_agrees_with_handler_legacy_decoding() {
    for raw in [
        "",
        "summary",
        "summary=",
        "summary=1",
        "summary=%31",
        "summary=%2531",
        "summary=1+",
        "other=1&summary=1",
        "summary=0&summary=1",
        "summary&summary=1",
        "%73ummary=1",
        "summary=%FF",
        "summary=1=0",
        "summary=1&summary=0",
        "summary=%2b",
    ] {
        assert_eq!(
            dns_summary_requested(raw),
            crate::rest::query_value(raw, "summary") == "1"
        );
    }
}

#[test]
fn buckets_include_upper_bound_and_separate_overflow_without_rounding_down() {
    let stats = ReadTimings::default();
    for millis in [0, 1, 1, 10, 20, 60001] {
        stats.record(Route::Available, 200, Duration::from_millis(millis));
    }
    stats.record(
        Route::Available,
        200,
        Duration::from_millis(1) + Duration::from_nanos(1),
    );
    stats.record(Route::Available, 401, Duration::from_secs(61));
    let data = stats.drain(WINDOW).unwrap();
    let ok = &data["groups"][0];
    assert_eq!(ok["n"], 7);
    assert_eq!(ok["buckets"][0], 3);
    assert_eq!(ok["buckets"][1], 1);
    assert_eq!(ok["buckets"][LIMITS_MS.len()], 1);
    assert_eq!(ok["p50_le_ms"], 3);
    assert!(ok["p95_le_ms"].is_null());
    assert_eq!(data["groups"][1]["status"], "4xx");
    assert!(stats.drain(WINDOW).is_none());
}

#[tokio::test]
async fn real_nested_http_counts_completed_gets_unchanged_with_only_fixed_labels() {
    let stats = Arc::new(ReadTimings::default());
    let api = Router::new()
        .route(
            "/dns",
            get(|| async { (StatusCode::UNAUTHORIZED, [("x-check", "kept")], "login") }),
        )
        .route("/dns/:kind", get(|| async { StatusCode::OK }))
        .route("/lists/:kind", get(|| async { StatusCode::OK }))
        .route(
            "/available-ips",
            get(|| async { StatusCode::SERVICE_UNAVAILABLE }),
        )
        .route("/available-ips/links", get(|| async { StatusCode::OK }))
        .route("/available-ips/locations", get(|| async { StatusCode::OK }))
        .route(
            "/latency-probes/:id/history",
            get(|| async { StatusCode::OK }),
        )
        .route("/probe-agent/targets", get(|| async { StatusCode::OK }))
        .route("/other", post(|| async { StatusCode::CREATED }))
        .fallback(|| async { StatusCode::NOT_FOUND })
        .route_layer(middleware::from_fn_with_state(stats.clone(), observe));
    let app = Router::new().nest("/api", api);
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let base = format!("http://{}", listener.local_addr().unwrap());
    let server = tokio::spawn(async move { axum::serve(listener, app).await.unwrap() });
    let client = reqwest::Client::builder().no_proxy().build().unwrap();
    let tests = [
        ("GET", "/api/dns?summary=%31&secret=never_report", 401),
        ("GET", "/api/dns?summary=0", 401),
        ("GET", "/api/dns/records", 200),
        ("GET", "/api/dns/candidates", 200),
        ("GET", "/api/lists/dns-history", 200),
        ("GET", "/api/lists/available-ips?ip=192.0.2.4", 200),
        ("GET", "/api/available-ips", 503),
        ("GET", "/api/available-ips/links", 200),
        ("GET", "/api/available-ips/locations", 200),
        (
            "GET",
            "/api/latency-probes/private-probe-id/history?ip=198.51.100.7",
            200,
        ),
        ("GET", "/api/lists/unknown-sensitive-list", 200),
        ("GET", "/api/lists/latency-probes", 200),
        ("GET", "/api/probe-agent/targets", 200),
        ("GET", "/api/not-a-route", 404),
        ("HEAD", "/api/available-ips", 503),
        ("POST", "/api/other", 201),
    ];
    for (method, path, status) in tests {
        let res = client
            .request(method.parse().unwrap(), format!("{base}{path}"))
            .send()
            .await
            .unwrap();
        assert_eq!(res.status().as_u16(), status);
        if status == 401 {
            assert_eq!(res.headers()["x-check"], "kept");
            assert_eq!(res.text().await.unwrap(), "login");
        }
    }
    server.abort();
    let window = stats.drain(WINDOW).unwrap();
    let mut counts = BTreeMap::new();
    for g in window["groups"].as_array().unwrap() {
        counts.insert(
            (g["route"].as_str().unwrap(), g["status"].as_str().unwrap()),
            g["n"].as_u64().unwrap(),
        );
    }
    for group in [
        ("dns_summary", "4xx"),
        ("dns_full", "4xx"),
        ("dns_records", "2xx"),
        ("dns_candidates", "2xx"),
        ("dns_history", "2xx"),
        ("available_ips", "2xx"),
        ("available_ips", "5xx"),
        ("available_links", "2xx"),
        ("available_locations", "2xx"),
        ("probe_history", "2xx"),
        ("managed_other", "2xx"),
        ("probe_list", "2xx"),
    ] {
        assert_eq!(counts.remove(&group), Some(1), "{group:?}");
    }
    assert!(counts.is_empty());
    let text = window.to_string();
    for secret in [
        "never_report",
        "192.0.2.4",
        "198.51.100.7",
        "private-probe-id",
        "unknown-sensitive-list",
        "secret=",
        "/api/",
        "login",
    ] {
        assert!(!text.contains(secret));
    }
    assert!(stats.drain(WINDOW).is_none());
}
