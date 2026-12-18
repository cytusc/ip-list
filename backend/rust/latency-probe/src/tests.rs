use super::*;
use std::io::{BufRead, BufReader};
use std::net::{TcpListener, TcpStream};

#[test]
fn filtered_interfaces_and_bounded_runs() {
    for name in [
        "lo",
        "vEthernet (WSL VPN)",
        "wg0",
        "Mihomo-TUN",
        "tailscale0",
        "docker0",
    ] {
        assert!(!physical_name(name), "{name}");
    }
    for name in ["eth0", "en0", "Ethernet", "Local Area Connection", "以太网"] {
        assert!(physical_name(name), "{name}");
    }
    let ips = vec![
        "::1".into(),
        "127.0.0.1".into(),
        "127.0.0.2".into(),
        "127.0.0.3".into(),
    ];
    let peak = AtomicUsize::new(0);
    let active = AtomicUsize::new(0);
    let (mut results, failures) = measure_parallel(&ips, 2, &|ip| {
        let count = active.fetch_add(1, Ordering::SeqCst) + 1;
        peak.fetch_max(count, Ordering::SeqCst);
        thread::sleep(Duration::from_millis(10));
        active.fetch_sub(1, Ordering::SeqCst);
        match ip.octets()[3] {
            1 => Ok(Some(0.01)),
            2 => Ok(None),
            _ => Err(io::ErrorKind::AddrNotAvailable.into()),
        }
    });
    results.sort_by_key(|r| r.ip.clone());
    assert_eq!(failures, 1);
    assert_eq!(results.len(), 2);
    assert!(results[0].success);
    assert!(!results[1].success);
    assert!(peak.load(Ordering::SeqCst) <= 2);
}

fn request(stream: &TcpStream) -> (String, String) {
    stream
        .set_read_timeout(Some(Duration::from_secs(5)))
        .unwrap();
    let mut reader = BufReader::new(stream);
    let mut headers = String::new();
    let mut size = 0;
    loop {
        let mut line = String::new();
        assert!(reader.read_line(&mut line).unwrap() > 0);
        if let Some(value) = line.to_ascii_lowercase().strip_prefix("content-length:") {
            size = value.trim().parse().unwrap();
        }
        headers += &line;
        if line == "\r\n" {
            break;
        }
    }
    let mut body = vec![0; size];
    reader.read_exact(&mut body).unwrap();
    (headers, String::from_utf8(body).unwrap())
}

fn reply(mut stream: &TcpStream, status: u16, body: &str) {
    write!(stream, "HTTP/1.1 {status} Fixture\r\nConnection: close\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{body}", body.len()).unwrap();
}

#[test]
fn cloud_speed_task_and_retry_use_production_wire_format() {
    const ID: &str = "00000000-0000-4000-8000-000000000001";
    const TOKEN: &str = "synthetic-probe-token-000000000000";
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base = format!("http://{}", listener.local_addr().unwrap());
    let (tx, rx) = mpsc::channel::<String>();
    let fixture = thread::spawn(move || {
        let (conn, _) = listener.accept().unwrap();
        let (headers, _) = request(&conn);
        assert!(headers.starts_with("GET /api/probe-agent/targets "));
        let headers = headers.to_ascii_lowercase();
        assert!(headers.contains("x-probe-features: tcp-ping-v1"));
        assert!(headers.contains(&format!("authorization: bearer {TOKEN}")));
        reply(
            &conn,
            200,
            &serde_json::json!({
                "probe_id": ID, "ips": ["127.0.0.1"], "mode": "icmp", "interval_seconds": 1800,
                "timeout_ms": 250, "concurrency": 8
            })
            .to_string(),
        );
        for (status, saved) in [(200, 5000), (503, 0), (200, 1)] {
            let (conn, _) = listener.accept().unwrap();
            let (headers, body) = request(&conn);
            assert!(headers.starts_with("POST /api/probe-agent/results "));
            let batch: ReportBatch = serde_json::from_str(&body).unwrap();
            assert_eq!(batch.mode, "icmp");
            assert_eq!(batch.tcp_port, 0);
            assert_eq!(batch.batch_id.len(), 32);
            assert_eq!(batch.results.len(), if saved == 5000 { 5000 } else { 1 });
            tx.send(batch.batch_id).unwrap();
            reply(&conn, status, &format!("{{\"saved\":{saved}}}"));
        }
    });
    let client = reqwest::blocking::Client::builder()
        .no_proxy()
        .timeout(Duration::from_secs(4))
        .build()
        .unwrap();
    let settings = load_settings(&client, &base, TOKEN).unwrap();
    assert_eq!(settings.probe_id, ID);
    assert_eq!(settings.interval_seconds, 1800);
    assert_eq!(settings.ips, ["127.0.0.1"]);
    let dir = env::temp_dir().join(format!("ip-list-rust-probe-fixture-{}", std::process::id()));
    let path = dir.join(format!("pending-{ID}.json"));
    let items: Vec<_> = (1..=5001u32)
        .map(|i| ResultItem {
            ip: Ipv4Addr::from(u32::from(Ipv4Addr::new(198, 18, 0, 0)) + i).to_string(),
            delay_ms: 0.01,
            success: true,
            checked_at: Utc::now(),
        })
        .collect();
    save_pending(&path, &items, &settings).unwrap();
    assert!(flush_pending(&path, &client, &base, TOKEN)
        .unwrap_err()
        .starts_with("HTTP 503:"));
    let pending: Vec<ReportBatch> = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
    assert_eq!(pending.len(), 1);
    assert_eq!(pending[0].results.len(), 1);
    flush_pending(&path, &client, &base, TOKEN).unwrap();
    assert!(!path.exists());
    fs::remove_dir(&dir).unwrap();
    fixture.join().unwrap();
    let ids: Vec<_> = rx.into_iter().collect();
    assert_ne!(ids[0], ids[1]);
    assert_eq!(ids[1], ids[2], "a resend must reuse its original batch ID");
}

#[test]
fn tcp_configuration_errors_are_not_remote_failures() {
    let dummy = Interface {
        name: "unused".into(),
        #[cfg(any(windows, target_os = "macos"))]
        index: 0,
        v4: vec![],
    };
    assert!(tcp_ping(Ipv4Addr::LOCALHOST, 443, 250, &dummy).is_err());
}

#[cfg(windows)]
#[test]
#[ignore = "manual Windows benchmark; uses loopback only"]
fn benchmark_native_icmp_against_process() {
    const ROUNDS: usize = 5;
    const TARGETS: usize = 128;
    const WORKERS: usize = 8;
    let ips = vec![Ipv4Addr::LOCALHOST.to_string(); TARGETS];
    let native = |ip| windows::echo(ip, Ipv4Addr::LOCALHOST, 1000);
    // Previous Rust Windows path used one system ping() process per address.
    // TTL= confirms replies independent of the localized latency text.
    let process = |ip: Ipv4Addr| {
        let result = Command::new("ping")
            .args([
                "-4",
                "-n",
                "1",
                "-w",
                "1000",
                "-S",
                "127.0.0.1",
                &ip.to_string(),
            ])
            .env("LC_ALL", "C")
            .env("LANG", "C")
            .output()?;
        let output = String::from_utf8_lossy(&result.stdout);
        Ok(output.contains("TTL=").then_some(0.01))
    };
    let bench = |engine: &(dyn Fn(Ipv4Addr) -> io::Result<Option<f64>> + Sync)| {
        let start = Instant::now();
        let (items, errors) = measure_parallel(&ips, WORKERS, &|ip| engine(ip));
        assert_eq!(errors, 0);
        assert_eq!(items.len(), TARGETS);
        assert!(items.iter().all(|item| item.success));
        start.elapsed().as_secs_f64() * 1000.0
    };
    let _ = bench(&process);
    let _ = bench(&native);
    let (mut old, mut new) = (Vec::new(), Vec::new());
    for trial in 0..ROUNDS {
        if trial % 2 == 0 {
            old.push(bench(&process));
            new.push(bench(&native));
        } else {
            new.push(bench(&native));
            old.push(bench(&process));
        }
    }
    println!("Windows loopback targets={TARGETS}, concurrency={WORKERS}, rounds={ROUNDS}");
    println!("ping.exe ms: {old:?}");
    println!("native ms: {new:?}");
    old.sort_by(f64::total_cmp);
    new.sort_by(f64::total_cmp);
    let old = old[ROUNDS / 2];
    let new = new[ROUNDS / 2];
    println!(
        "median old={old:.3}ms new={new:.3}ms speedup={:.2}x",
        old / new
    );
}
