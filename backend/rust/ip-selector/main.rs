use std::env;
use std::io::{self, Read};
use std::net::Ipv4Addr;
use std::process::{Command, Stdio};

fn handshake(ip: Ipv4Addr, host: &str) -> Option<f64> {
    let output = Command::new("curl")
        .args([
            "-q",
            "-sI",
            "--noproxy",
            "*",
            "--interface",
            "eth0",
            "--connect-timeout",
            "2",
            "--max-time",
            "3",
            "-o",
            "/dev/null",
            "-w",
            "%{time_connect} %{time_appconnect}",
            "--resolve",
        ])
        .arg(format!("{host}:443:{ip}"))
        .arg(format!("https://{host}/"))
        .output()
        .ok()?;
    let times = String::from_utf8(output.stdout).ok()?;
    let (tcp, tls) = times.split_once(' ')?;
    if tls.parse::<f64>().ok()? <= 0. {
        return None;
    }
    Some(tcp.parse::<f64>().ok()? * 1000.)
}

fn curl(port: u16, args: &[&str]) -> Option<String> {
    let output = Command::new("curl")
        .args(["-q", "-fs", "--max-time", "3", "--noproxy", "", "--proxy"])
        .arg(format!("socks5h://127.0.0.1:{port}"))
        .args(args)
        .output()
        .ok()?;
    output
        .status
        .success()
        .then(|| String::from_utf8_lossy(&output.stdout).into_owned())
}

fn sample(port: u16) -> Option<f64> {
    let result = curl(
        port,
        &[
            "-o",
            "/dev/null",
            "-w",
            "%{http_code} %{time_starttransfer}",
            "https://www.google.com/generate_204",
        ],
    )?;
    verified_delay(&result)
}

fn verified_delay(result: &str) -> Option<f64> {
    let seconds = result.strip_prefix("204 ")?.parse::<f64>().ok()?;
    (seconds.is_finite() && seconds > 0.).then_some(seconds * 1000.)
}

fn score(samples: &mut [f64], tcp: f64) -> Option<f64> {
    if samples.len() < 4 {
        return None;
    }
    samples.sort_by(f64::total_cmp);
    let median = (samples[(samples.len() - 1) / 2] + samples[samples.len() / 2]) / 2.;
    // Five samples give a nearest-rank p95 equal to the slowest success.
    let tail = *samples.last()?;
    let quality = |ms: f64| 1. / (1. + ms / 300.);
    Some(
        7. * samples.len() as f64
            + 25. * quality(median)
            + 20. * quality(tail)
            + 10. * quality(tail - median)
            + if tcp > 0. { 5. * quality(tcp) } else { 0. },
    )
}

const FULL_DOWNLOAD_BYTES: usize = 4 * 1024 * 1024;

fn classify_full(status: u16, bytes: usize, success: bool, timed_out: bool) -> &'static str {
    match status {
        429 => "rate_limited",
        200 if success && bytes == FULL_DOWNLOAD_BYTES => "complete",
        200 if timed_out => "timeout",
        200 if bytes < FULL_DOWNLOAD_BYTES => "short",
        200 => "transport",
        0 if timed_out => "timeout",
        0 => "transport",
        _ => "target",
    }
}

fn download_full(port: u16) {
    let expected = FULL_DOWNLOAD_BYTES.to_string();
    let child = Command::new("curl")
        .args(["-q", "-fs", "--max-time", "12", "--noproxy", "", "--proxy"])
        .arg(format!("socks5h://127.0.0.1:{port}"))
        .args([
            "--max-filesize",
            &expected,
            "-o",
            "-",
            "-w",
            "%{stderr}%{http_code} %{time_total}",
            &format!("https://speed.cloudflare.com/__down?bytes={expected}"),
        ])
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn();
    if let Ok(mut child) = child {
        // Older curl versions only enforce --max-filesize when the server
        // announces a length. Cap an unknown/chunked response here too.
        let body = child.stdout.take().unwrap();
        let received = io::copy(
            &mut body.take((FULL_DOWNLOAD_BYTES + 1) as u64),
            &mut io::sink(),
        );
        let bytes = received.as_ref().copied().unwrap_or_default() as usize;
        if received.is_err() || bytes > FULL_DOWNLOAD_BYTES {
            let _ = child.kill();
        }
        if let Ok(output) = child.wait_with_output() {
            let text = String::from_utf8_lossy(&output.stderr);
            let mut values = text.split_whitespace();
            let status = values
                .next()
                .and_then(|v| v.parse::<u16>().ok())
                .unwrap_or(0);
            let elapsed = values
                .next()
                .and_then(|v| v.parse::<f64>().ok())
                .unwrap_or(0.);
            let outcome = classify_full(
                status,
                bytes,
                received.is_ok() && output.status.success(),
                output.status.code() == Some(28),
            );
            println!("{status} {bytes} {:.0} {outcome}", elapsed * 1000.);
            return;
        }
    }
    println!("0 0 0 probe");
}

fn main() {
    let args: Vec<_> = env::args().collect();
    if args[2] == "tls" {
        let ip = args[1].parse().unwrap();
        let mut times: Vec<_> = (0..2).filter_map(|_| handshake(ip, &args[3])).collect();
        times.sort_by(f64::total_cmp);
        println!("{}", times.first().copied().unwrap_or_default());
        return;
    }
    let port = args[1].parse().unwrap();
    match args[2].as_str() {
        "check" => println!("{}", sample(port).is_some()),
        "download-full" => download_full(port),
        "download" => {
            let bytes = args[3].parse::<usize>().unwrap().min(524288);
            let speed = curl(
                port,
                &[
                    "--max-filesize",
                    &bytes.to_string(),
                    "-o",
                    "/dev/null",
                    "-w",
                    "%{http_code} %{size_download} %{speed_download}",
                    &format!("https://speed.cloudflare.com/__down?bytes={bytes}"),
                ],
            )
            .unwrap_or_else(|| "0".into());
            println!(
                "{}",
                speed.strip_prefix(&format!("200 {bytes} ")).unwrap_or("0")
            );
        }
        "test" => {
            let tcp = args[3].parse().unwrap();
            let mut samples: Vec<_> = (0..5).filter_map(|_| sample(port)).collect();
            let exit = curl(
                port,
                &[
                    "--max-filesize",
                    "4096",
                    "https://www.cloudflare.com/cdn-cgi/trace",
                ],
            )
            .and_then(|body| {
                body.lines()
                    .find_map(|line| line.strip_prefix("loc=").map(str::to_owned))
            })
            .unwrap_or_default();
            let points = score(&mut samples, tcp).unwrap_or_default();
            println!("{points:.2} {samples:?} {exit}");
        }
        _ => panic!("unknown measurement"),
    }
}

#[test]
fn requires_four_successes_and_penalizes_tail_latency() {
    assert!(score(&mut [100.; 3], 50.).is_none());
    assert!(score(&mut [100.; 5], 50.) > score(&mut [100., 100., 100., 100., 900.], 50.));
}

#[test]
fn status_and_latency_must_come_from_the_same_success() {
    for value in ["200 0.01", "302 0.01", "503 0.01", "204 NaN", "204 0"] {
        assert_eq!(verified_delay(value), None);
    }
    assert_eq!(verified_delay("204 0.125"), Some(125.));
    assert!(
        score(&mut [1201., 163., 167., 168., 170.], 30.)
            < score(&mut [180., 176., 171., 178., 180.], 30.)
    );
}

#[test]
fn full_download_requires_exact_byte_count_and_success() {
    assert_eq!(
        classify_full(200, FULL_DOWNLOAD_BYTES, true, false),
        "complete"
    );
    assert_eq!(classify_full(200, 3 << 20, true, false), "short");
    assert_eq!(
        classify_full(200, FULL_DOWNLOAD_BYTES, false, true),
        "timeout"
    );
    assert_eq!(classify_full(429, 0, false, false), "rate_limited");
    assert_eq!(classify_full(503, 0, false, false), "target");
}
