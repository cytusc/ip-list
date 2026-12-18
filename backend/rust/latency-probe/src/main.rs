//! IP Guard latency probe.
//!
//! Measures the physical egress using system ICMP echo or a TCP handshake. The probe
//! never routes through HTTP/SOCKS proxies, and never falls back to the default
//! route when the configured physical interface is unavailable.

use std::collections::BTreeMap;
use std::env;
use std::fs;
use std::io::{self, BufWriter, Read, Write};
use std::net::{IpAddr, Ipv4Addr, SocketAddrV4};
use std::path::{Path, PathBuf};
#[cfg(any(not(windows), test))]
use std::process::Command;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::mpsc;
use std::sync::Arc;
use std::thread;
use std::time::{Duration, Instant, SystemTime};

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine;
use chrono::{DateTime, Utc};
use der::{Decode, Encode};
use rustls::client::danger::{HandshakeSignatureValid, ServerCertVerified, ServerCertVerifier};
use rustls::client::WebPkiServerVerifier;
use rustls::pki_types::{CertificateDer, ServerName, UnixTime};
use rustls::{DigitallySignedStruct, RootCertStore, SignatureScheme};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use socket2::{Domain, Protocol, Socket, Type};
use x509_cert::Certificate;

#[cfg(test)]
mod tests;
#[cfg(windows)]
mod windows;

#[derive(Debug, Clone, Deserialize)]
struct Settings {
    #[serde(default)]
    probe_id: String,
    #[serde(default)]
    mode: String,
    #[serde(default)]
    tcp_port: i32,
    #[serde(default)]
    ips: Vec<String>,
    #[serde(default)]
    interval_seconds: i64,
    #[serde(default)]
    timeout_ms: i64,
    #[serde(default)]
    concurrency: i32,
    #[serde(default)]
    interface_name: String,
}

#[derive(Debug, Deserialize, Serialize, Clone)]
struct ResultItem {
    ip: String,
    delay_ms: f64,
    success: bool,
    checked_at: DateTime<Utc>,
}

#[derive(Debug, Deserialize, Default)]
struct ConfigFile {
    #[serde(default)]
    server: String,
    #[serde(default)]
    token: String,
    #[serde(default)]
    tls_pin: String,
}

struct Args {
    server: String,
    token: String,
    tls_pin: String,
    config: String,
    once: bool,
    check: bool,
}

fn parse_args() -> Args {
    let mut args = Args {
        server: env::var("PROBE_SERVER").unwrap_or_default(),
        token: env::var("PROBE_TOKEN").unwrap_or_default(),
        tls_pin: String::new(),
        config: String::new(),
        once: false,
        check: false,
    };
    let mut iter = env::args().skip(1);
    while let Some(arg) = iter.next() {
        match arg.as_str() {
            "-server" => args.server = iter.next().unwrap_or_default(),
            "-token" => args.token = iter.next().unwrap_or_default(),
            "-tls-pin" => args.tls_pin = iter.next().unwrap_or_default(),
            "-config" => args.config = iter.next().unwrap_or_default(),
            "-once" => args.once = true,
            "-check" => args.check = true,
            other => {
                eprintln!("未知参数：{other}");
                std::process::exit(2);
            }
        }
    }
    args
}

fn main() {
    let mut args = parse_args();
    if !args.config.is_empty() {
        match fs::read_to_string(&args.config) {
            Ok(content) => match serde_json::from_str::<ConfigFile>(&content) {
                Ok(cfg) => {
                    if !cfg.server.is_empty() {
                        args.server = cfg.server;
                    }
                    if !cfg.token.is_empty() {
                        args.token = cfg.token;
                    }
                    if !cfg.tls_pin.is_empty() {
                        args.tls_pin = cfg.tls_pin;
                    }
                }
                Err(err) => fatal(&format!("配置文件解析失败：{err}")),
            },
            Err(err) => fatal(&format!("读取配置文件失败：{err}")),
        }
    }
    if args.server.is_empty() || args.token.is_empty() {
        fatal("请设置 -server 和 -token，或设置 PROBE_SERVER、PROBE_TOKEN");
    }
    let base = args.server.trim_end_matches('/').to_string();
    let pin = match decode_pin(&args.tls_pin) {
        Ok(value) => value,
        Err(err) => fatal(&err),
    };
    let client = match build_client(pin) {
        Ok(value) => value,
        Err(err) => fatal(&err),
    };

    if args.check {
        let settings = load_settings_with_retry(&client, &base, &args.token);
        let settings = match settings {
            Ok(value) => value,
            Err(err) => fatal(&err),
        };
        #[cfg(not(windows))]
        if settings.mode != "tcp" && Command::new("ping").arg("-h").output().is_err() {
            fatal("The system ping executable is not available");
        }
        let iface = match measurement_interface(&settings.interface_name) {
            Ok(value) => value,
            Err(err) => fatal(&err),
        };
        log_measurement_interface(&settings, &iface);
        log(&format!(
            "连接和鉴权成功：{} 个目标，间隔 {} 秒",
            settings.ips.len(),
            settings.interval_seconds
        ));
        return;
    }

    if !args.once {
        let heartbeat = client.clone();
        let heartbeat_base = base.clone();
        let heartbeat_token = args.token.clone();
        thread::spawn(move || heartbeat_loop(&heartbeat, &heartbeat_base, &heartbeat_token));
    }

    let spool_dir = if args.config.is_empty() {
        env::var_os("LOCALAPPDATA")
            .or_else(|| env::var_os("XDG_CACHE_HOME"))
            .map(PathBuf::from)
            .or_else(|| env::var_os("HOME").map(|home| PathBuf::from(home).join(".cache")))
            .unwrap_or_else(|| fatal("未找到用户缓存目录，请用 -config 配置探针"))
            .join("ip-list-latency-probe")
    } else {
        Path::new(&args.config)
            .parent()
            .filter(|dir| !dir.as_os_str().is_empty())
            .unwrap_or(Path::new("."))
            .to_path_buf()
    };

    loop {
        let round_started = Instant::now();
        let mut settings = match load_settings(&client, &base, &args.token) {
            Ok(value) => value,
            Err(err) => {
                if args.once {
                    fatal(&format!("读取探针任务失败：{err}"));
                }
                log(&format!("读取探针任务失败: {err}"));
                thread::sleep(Duration::from_secs(30));
                continue;
            }
        };
        if settings.probe_id.len() != 36
            || !settings
                .probe_id
                .bytes()
                .all(|value| value.is_ascii_hexdigit() || value == b'-')
        {
            fatal("控制端未返回有效 probe_id，请先升级控制端");
        }
        let pending = spool_dir.join(format!("pending-{}.json", settings.probe_id));
        if let Err(err) = flush_pending(&pending, &client, &base, &args.token) {
            if args.once {
                fatal(&err);
            }
            log(&format!("待补传批次保留：{err}"));
            thread::sleep(Duration::from_secs(15));
            continue;
        }
        let iface = match measurement_interface(&settings.interface_name) {
            Ok(value) => value,
            Err(err) => {
                if args.once {
                    fatal(&err);
                }
                log(&format!("停止本轮检测，未上报延迟：{err}"));
                thread::sleep(Duration::from_secs(30));
                continue;
            }
        };
        settings.interface_name = iface.name.clone();
        log_measurement_interface(&settings, &iface);

        let (results, local_errors) = run_measurements(&settings, &iface);
        if local_errors > 0 {
            log(&format!("{local_errors} targets skipped because local measurement failed; no remote failure reported for them"));
        }
        if !results.is_empty() {
            if let Err(err) = save_pending(&pending, &results, &settings) {
                fatal(&err);
            }
            if let Err(err) = flush_pending(&pending, &client, &base, &args.token) {
                if args.once {
                    fatal(&format!("上报检测结果失败: {err}"));
                }
                log(&format!("上报检测结果失败: {err}"));
            } else {
                let mut ok = 0usize;
                let mut min = f64::INFINITY;
                let mut max = 0.0f64;
                for item in &results {
                    if item.success {
                        ok += 1;
                        min = min.min(item.delay_ms);
                        max = max.max(item.delay_ms);
                    }
                }
                log(&format!(
                    "已检测 {} 个 IP：{} 可达，{} 未响应或不可达",
                    results.len(),
                    ok,
                    results.len() - ok
                ));
                if ok == 0 {
                    log("本轮目标全部未响应；请用系统 ping 检查同一目标，并检查物理出口、VPN/TUN 和防火墙。ICMP 无响应不等于代理端口不可用");
                } else {
                    log(&format!(
                        "物理出口 {} 延迟范围：{:.2}–{:.2} ms",
                        settings.interface_name, min, max
                    ));
                }
            }
        }
        if args.once {
            return;
        }
        let interval = Duration::from_secs(settings.interval_seconds.max(15) as u64);
        let elapsed = round_started.elapsed();
        thread::sleep(interval.saturating_sub(elapsed).max(Duration::from_secs(1)));
    }
}

fn fatal(message: &str) -> ! {
    log(message);
    std::process::exit(1)
}

fn log(message: &str) {
    eprintln!("{} {message}", Utc::now().format("%Y/%m/%d %H:%M:%S"));
}

fn decode_pin(raw: &str) -> Result<Option<[u8; 32]>, String> {
    if raw.is_empty() {
        return Ok(None);
    }
    let bytes = BASE64
        .decode(raw)
        .map_err(|_| "服务器公钥指纹格式无效".to_string())?;
    let array: [u8; 32] = bytes
        .as_slice()
        .try_into()
        .map_err(|_| "服务器公钥指纹格式无效".to_string())?;
    Ok(Some(array))
}

#[derive(Debug)]
struct PinVerifier {
    inner: Arc<dyn ServerCertVerifier>,
    pin: Option<[u8; 32]>,
}

impl ServerCertVerifier for PinVerifier {
    fn verify_server_cert(
        &self,
        end_entity: &CertificateDer<'_>,
        intermediates: &[CertificateDer<'_>],
        server_name: &ServerName<'_>,
        ocsp_response: &[u8],
        now: UnixTime,
    ) -> Result<ServerCertVerified, rustls::Error> {
        if let Some(expected) = self.pin {
            let certificate = Certificate::from_der(end_entity.as_ref())
                .map_err(|_| rustls::Error::General("证书无法解析".into()))?;
            let spki = certificate
                .tbs_certificate
                .subject_public_key_info
                .to_der()
                .map_err(|_| rustls::Error::General("公钥无法编码".into()))?;
            let actual = Sha256::digest(spki);
            if actual.as_slice() != expected {
                return Err(rustls::Error::General("服务器公钥指纹不匹配".into()));
            }
            return Ok(ServerCertVerified::assertion());
        }
        self.inner
            .verify_server_cert(end_entity, intermediates, server_name, ocsp_response, now)
    }

    fn verify_tls12_signature(
        &self,
        message: &[u8],
        cert: &CertificateDer<'_>,
        dss: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, rustls::Error> {
        self.inner.verify_tls12_signature(message, cert, dss)
    }

    fn verify_tls13_signature(
        &self,
        message: &[u8],
        cert: &CertificateDer<'_>,
        dss: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, rustls::Error> {
        self.inner.verify_tls13_signature(message, cert, dss)
    }

    fn supported_verify_schemes(&self) -> Vec<SignatureScheme> {
        self.inner.supported_verify_schemes()
    }
}

fn build_client(pin: Option<[u8; 32]>) -> Result<reqwest::blocking::Client, String> {
    let roots: RootCertStore = webpki_roots::TLS_SERVER_ROOTS.iter().cloned().collect();
    let inner = WebPkiServerVerifier::builder(Arc::new(roots))
        .build()
        .map_err(|_| "初始化 TLS 校验失败".to_string())?;
    let verifier = Arc::new(PinVerifier { inner, pin });
    let tls = rustls::ClientConfig::builder()
        .dangerous()
        .with_custom_certificate_verifier(verifier)
        .with_no_client_auth();
    reqwest::blocking::Client::builder()
        .timeout(Duration::from_secs(30))
        .redirect(reqwest::redirect::Policy::none())
        .use_preconfigured_tls(tls)
        .build()
        .map_err(|err| format!("创建 HTTPS 客户端失败：{err}"))
}

fn load_settings_with_retry(
    client: &reqwest::blocking::Client,
    base: &str,
    token: &str,
) -> Result<Settings, String> {
    let mut last = String::new();
    for attempt in 0..3 {
        match load_settings(client, base, token) {
            Ok(value) => return Ok(value),
            Err(err) => {
                last = err;
                if attempt < 2 {
                    thread::sleep(Duration::from_secs(2));
                }
            }
        }
    }
    Err(last)
}

fn load_settings(
    client: &reqwest::blocking::Client,
    base: &str,
    token: &str,
) -> Result<Settings, String> {
    let response = client
        .get(format!("{base}/api/probe-agent/targets"))
        .header("Authorization", format!("Bearer {token}"))
        .header("Accept", "application/json")
        .header("X-Probe-Features", "tcp-ping-v1")
        .send()
        .map_err(|err| format!("请求探针任务失败：{err}"))?;
    let status = response.status();
    if !status.is_success() {
        let mut body = String::new();
        let _ = response.take(4096).read_to_string(&mut body);
        return Err(format!("HTTP {}: {}", status.as_u16(), body.trim()));
    }
    response
        .json::<Settings>()
        .map_err(|err| format!("探针任务无法解析：{err}"))
}

#[derive(Debug, Deserialize, Serialize)]
struct ReportBatch {
    batch_id: String,
    mode: String,
    tcp_port: i32,
    results: Vec<ResultItem>,
}

fn save_pending(path: &Path, results: &[ResultItem], settings: &Settings) -> Result<(), String> {
    let mode = if settings.mode.is_empty() {
        "icmp"
    } else {
        settings.mode.as_str()
    };
    let port = if mode == "tcp" { settings.tcp_port } else { 0 };
    let mut batches = Vec::new();
    for chunk in results.chunks(5000) {
        let mut random = [0u8; 16];
        rustls::crypto::ring::default_provider()
            .secure_random
            .fill(&mut random)
            .map_err(|_| "Could not generate report batch ID".to_string())?;
        let id: String = random.iter().map(|byte| format!("{byte:02X}")).collect();
        batches.push(ReportBatch {
            batch_id: id,
            mode: mode.to_owned(),
            tcp_port: port,
            results: chunk.to_vec(),
        });
    }
    write_batches(path, &batches)
}

// Match the Go spool format and ensure that a failed write cannot overwrite
// the previous durable batch.
fn write_batches(path: &Path, batches: &[ReportBatch]) -> Result<(), String> {
    let timestamp = SystemTime::now()
        .duration_since(SystemTime::UNIX_EPOCH)
        .unwrap_or_default()
        .as_nanos();
    let temp = path.with_extension(format!("{}.{timestamp}.tmp", std::process::id()));
    let persist = || -> std::io::Result<()> {
        fs::create_dir_all(path.parent().unwrap_or(Path::new(".")))?;
        let mut options = fs::OpenOptions::new();
        options.write(true).create_new(true);
        #[cfg(unix)]
        std::os::unix::fs::OpenOptionsExt::mode(&mut options, 0o600);
        let file = options.open(&temp)?;
        let mut writer = BufWriter::new(file);
        serde_json::to_writer(&mut writer, batches)?;
        writer.flush()?;
        writer.get_ref().sync_all()?;
        drop(writer);
        fs::rename(&temp, path)
    };
    persist().map_err(|err| {
        // Do not delete a temp file owned by another process.
        if err.kind() != io::ErrorKind::AlreadyExists {
            let _ = fs::remove_file(&temp);
        }
        format!("Could not persist the measurement batch: {err}")
    })
}

fn flush_pending(
    path: &Path,
    client: &reqwest::blocking::Client,
    base: &str,
    token: &str,
) -> Result<(), String> {
    let file = match fs::File::open(path) {
        Ok(file) => file,
        Err(err) if err.kind() == io::ErrorKind::NotFound => return Ok(()),
        Err(err) => return Err(err.to_string()),
    };
    let batches: Vec<ReportBatch> =
        serde_json::from_reader(io::BufReader::new(file)).map_err(|err| err.to_string())?;
    for (index, batch) in batches.iter().enumerate() {
        match report(client, base, token, batch) {
            Ok(true) => (),
            Ok(false) => log("Probe mode changed; dropped only the rejected batch"),
            Err(err) => {
                if index > 0 {
                    write_batches(path, &batches[index..])?;
                }
                return Err(err);
            }
        }
    }
    fs::remove_file(path).map_err(|err| err.to_string())
}

fn report(
    client: &reqwest::blocking::Client,
    base: &str,
    token: &str,
    body: &ReportBatch,
) -> Result<bool, String> {
    let response = client
        .post(format!("{base}/api/probe-agent/results"))
        .header("Authorization", format!("Bearer {token}"))
        .header("Accept", "application/json")
        .header("X-Probe-Features", "tcp-ping-v1")
        .json(body)
        .send()
        .map_err(|err| format!("Report connection failed: {err}"))?;
    let status = response.status();
    if status == reqwest::StatusCode::CONFLICT {
        return Ok(false);
    }
    if !status.is_success() {
        let mut body = String::new();
        let _ = response.take(4096).read_to_string(&mut body);
        return Err(format!("HTTP {}: {}", status.as_u16(), body.trim()));
    }
    #[derive(Deserialize)]
    struct Ack {
        saved: u64,
    }
    let ack: Ack = response
        .json()
        .map_err(|err| format!("Invalid report acknowledgement: {err}"))?;
    if ack.saved > body.results.len() as u64 {
        return Err("Invalid report acknowledgement count".into());
    }
    Ok(true)
}

fn heartbeat_loop(client: &reqwest::blocking::Client, base: &str, token: &str) {
    loop {
        let result = client
            .post(format!("{base}/api/probe-agent/heartbeat"))
            .header("Authorization", format!("Bearer {token}"))
            .send();
        if let Err(err) = result {
            log(&format!("心跳失败: {err}"));
        }
        thread::sleep(Duration::from_secs(20));
    }
}

struct Interface {
    name: String,
    #[cfg(any(windows, target_os = "macos"))]
    index: u32,
    v4: Vec<Ipv4Addr>,
}

fn measurement_interface(configured: &str) -> Result<Interface, String> {
    let candidates = physical_interfaces();
    let configured = configured.trim();
    if !configured.is_empty() {
        return candidates
            .into_iter()
            .find(|iface| iface.name == configured)
            .ok_or_else(|| {
                format!("出口网卡 \"{configured}\" 不存在、未连接或属于虚拟隧道；请填写已连接的物理网卡")
            });
    }
    match candidates.len() {
        1 => Ok(candidates.into_iter().next().unwrap()),
        0 => Err("未找到可用物理网卡，拒绝使用系统默认路由；请在探针编辑中配置出口网卡".into()),
        _ => Err(format!(
            "存在多个物理出口（{}），请在探针编辑中明确选择出口网卡",
            candidates
                .iter()
                .map(|iface| iface.name.as_str())
                .collect::<Vec<_>>()
                .join(", ")
        )),
    }
}

fn physical_name(name: &str) -> bool {
    let lower = name.to_ascii_lowercase();
    const PREFIXES: &[&str] = &[
        "utun",
        "tun",
        "tap",
        "wg",
        "tailscale",
        "docker",
        "veth",
        "br-",
        "bridge",
        "virbr",
        "vmnet",
        "awdl",
        "llw",
        "anpi",
        "gif",
        "stf",
        "ipsec",
        "zt",
    ];
    const MARKERS: &[&str] = &[
        "clash",
        "mihomo",
        "sing-box",
        "wintun",
        "wireguard",
        "vpn",
        "loopback",
    ];
    lower != "lo"
        && !PREFIXES.iter().any(|prefix| lower.starts_with(prefix))
        && !MARKERS.iter().any(|marker| lower.contains(marker))
}

fn physical_interfaces() -> Vec<Interface> {
    use network_interface::{NetworkInterface, NetworkInterfaceConfig};
    let mut grouped: BTreeMap<String, Interface> = BTreeMap::new();
    for iface in NetworkInterface::show().unwrap_or_default() {
        if iface.internal
            || iface.mac_addr.is_none()
            || iface.index == 0
            || !physical_name(&iface.name)
        {
            continue;
        }
        let ipv4 = iface
            .addr
            .into_iter()
            .filter_map(|addr| match addr.ip() {
                IpAddr::V4(ip) if !ip.is_loopback() && !ip.is_unspecified() => Some(ip),
                _ => None,
            })
            .collect::<Vec<_>>();
        if ipv4.is_empty() {
            continue;
        }
        grouped
            .entry(iface.name.clone())
            .or_insert_with(|| Interface {
                name: iface.name,
                #[cfg(any(windows, target_os = "macos"))]
                index: iface.index,
                v4: Vec::new(),
            })
            .v4
            .extend(ipv4);
    }
    grouped.into_values().collect()
}

fn log_measurement_interface(settings: &Settings, iface: &Interface) {
    let engine = if settings.mode == "tcp" {
        "TCP socket"
    } else if cfg!(windows) {
        "Windows ICMP API"
    } else {
        "系统 ping"
    };
    let label = if settings.mode == "tcp" {
        format!("TCP Ping :{}", settings.tcp_port)
    } else {
        "ICMP Ping".to_string()
    };
    let v4 = iface
        .v4
        .first()
        .map(|ip| ip.to_string())
        .unwrap_or_default();
    log(&format!(
        "{label} 检测绑定出口网卡：{}（IPv4={}，{}）",
        iface.name, v4, engine
    ));
}

fn run_measurements(settings: &Settings, iface: &Interface) -> (Vec<ResultItem>, usize) {
    let timeout = if settings.timeout_ms < 250 {
        1000
    } else {
        settings.timeout_ms.min(10000)
    } as u64;
    let configured_workers = if settings.concurrency < 1 {
        64
    } else {
        settings.concurrency.min(512)
    };
    measure_parallel(&settings.ips, configured_workers as usize, &|ip| {
        if settings.mode == "tcp" {
            tcp_ping(ip, settings.tcp_port, timeout, iface)
        } else {
            icmp_ping(ip, timeout, iface)
        }
    })
}

// Local errors must not be recorded as dead addresses. Only completed
// measurements (including genuine non-response) can enter the upload batch.
fn measure_parallel(
    ips: &[String],
    limit: usize,
    measure: &(impl Fn(Ipv4Addr) -> io::Result<Option<f64>> + Sync),
) -> (Vec<ResultItem>, usize) {
    let workers = ips.len().min(limit);
    let next = AtomicUsize::new(0);
    let failures = AtomicUsize::new(0);
    let (tx, rx) = mpsc::channel();
    let items = thread::scope(|scope| {
        for _ in 0..workers {
            let tx = tx.clone();
            let next = &next;
            let failures = &failures;
            scope.spawn(move || loop {
                let index = next.fetch_add(1, Ordering::Relaxed);
                let Some(raw) = ips.get(index) else { return };
                let Ok(ip) = raw.parse::<Ipv4Addr>() else {
                    continue;
                };
                let checked_at: DateTime<Utc> = SystemTime::now().into();
                match measure(ip) {
                    Ok(delay) => {
                        let _ = tx.send(ResultItem {
                            ip: ip.to_string(),
                            delay_ms: delay.unwrap_or(0.0),
                            success: delay.is_some(),
                            checked_at,
                        });
                    }
                    Err(_) => {
                        failures.fetch_add(1, Ordering::Relaxed);
                    }
                }
            });
        }
        drop(tx);
        rx.into_iter().collect()
    });
    (items, failures.into_inner())
}

fn tcp_ping(
    ip: Ipv4Addr,
    port: i32,
    timeout_ms: u64,
    iface: &Interface,
) -> io::Result<Option<f64>> {
    if !(1..=65535).contains(&port) {
        return Err(io::ErrorKind::InvalidInput.into());
    }
    let source = iface
        .v4
        .first()
        .copied()
        .ok_or(io::ErrorKind::AddrNotAvailable)?;
    let socket = Socket::new(Domain::IPV4, Type::STREAM, Some(Protocol::TCP))?;
    #[cfg(windows)]
    windows::bind_interface(&socket, iface.index)?;
    #[cfg(target_os = "linux")]
    socket.bind_device(Some(iface.name.as_bytes()))?;
    #[cfg(target_os = "macos")]
    socket.bind_device_by_index_v4(std::num::NonZeroU32::new(iface.index))?;
    #[cfg(not(any(windows, target_os = "linux", target_os = "macos")))]
    return Err(io::ErrorKind::Unsupported.into());
    socket.bind(&SocketAddrV4::new(source, 0).into())?;
    let started = Instant::now();
    match socket.connect_timeout(
        &SocketAddrV4::new(ip, port as u16).into(),
        Duration::from_millis(timeout_ms),
    ) {
        Ok(()) => Ok(Some((started.elapsed().as_secs_f64() * 1000.0).max(0.01))),
        Err(err)
            if matches!(
                err.kind(),
                io::ErrorKind::TimedOut | io::ErrorKind::ConnectionRefused
            ) =>
        {
            Ok(None)
        }
        Err(err) => Err(err),
    }
}

#[cfg(windows)]
fn icmp_ping(ip: Ipv4Addr, timeout_ms: u64, iface: &Interface) -> io::Result<Option<f64>> {
    let source = iface
        .v4
        .first()
        .copied()
        .ok_or(io::ErrorKind::AddrNotAvailable)?;
    windows::echo(ip, source, timeout_ms)
}

#[cfg(not(windows))]
fn icmp_ping(ip: Ipv4Addr, timeout_ms: u64, iface: &Interface) -> io::Result<Option<f64>> {
    if iface.name.is_empty() || iface.v4.is_empty() {
        return Err(io::ErrorKind::AddrNotAvailable.into());
    }
    let mut command = Command::new("ping");
    if cfg!(target_os = "macos") {
        command.args([
            "-n",
            "-c",
            "1",
            "-W",
            &timeout_ms.to_string(),
            "-b",
            &iface.name,
        ]);
    } else {
        let seconds = timeout_ms.div_ceil(1000).max(1);
        command.args([
            "-n",
            "-c",
            "1",
            "-W",
            &seconds.to_string(),
            "-I",
            &iface.name,
        ]);
    }
    command
        .arg(ip.to_string())
        .env("LC_ALL", "C")
        .env("LANG", "C");
    let output = command.output()?;
    let text = String::from_utf8_lossy(&output.stdout);
    if let Some(delay) = parse_delay(&text) {
        return Ok(Some(delay));
    }
    if text.contains("0 received") || text.contains("0 packets received") {
        return Ok(None);
    }
    Err(io::Error::other(
        "the local ping command returned no usable measurement",
    ))
}

#[cfg(not(windows))]
fn parse_delay(output: &str) -> Option<f64> {
    for marker in ["time=", "时间=", "time<", "时间<"] {
        if let Some(position) = output.find(marker) {
            let rest = &output[position + marker.len()..];
            let digits: String = rest
                .chars()
                .skip_while(|c| c.is_whitespace() || *c == '<' || *c == '=')
                .take_while(|c| c.is_ascii_digit() || *c == '.')
                .collect();
            if let Ok(value) = digits.parse::<f64>() {
                if value.is_finite() {
                    return Some(if value <= 0.0 { 0.01 } else { value });
                }
            }
        }
    }
    None
}
