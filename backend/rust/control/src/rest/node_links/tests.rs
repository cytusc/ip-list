use super::*;

const IP: Ipv4Addr = Ipv4Addr::new(192, 0, 2, 7);
const SOURCE: &str = "original.example";
const ID: &str = "11111111-1111-4111-8111-111111111111"; // same synthetic fixture as Go

#[tokio::test]
async fn blacklist_vetoes_node_cf_and_combined_export_paths() {
    let Ok(dsn) = std::env::var("TEST_DATABASE_URL") else {
        return;
    };
    let config: tokio_postgres::Config = dsn.parse().unwrap();
    assert!(config
        .get_dbname()
        .is_some_and(|name| name.ends_with("_test")));
    let (client, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
    tokio::spawn(connection);
    let fixture =
        include_str!("exportable_ip_test.sql").replace("/* EXPORTABLE_IP */", EXPORTABLE_IP);
    client.batch_execute(&fixture).await.unwrap();
}

fn fields(uri: &Url) -> BTreeMap<String, String> {
    uri.query_pairs().into_owned().collect()
}

#[test]
fn preserves_configuration_for_all_worker_transports() {
    let label = "R&D # 样例 + 50%";
    for (scheme, identity, transports) in [
        (
            "vless",
            ID,
            &["httpupgrade", "xhttp", "grpc", "ws", "tcp"][..],
        ),
        (
            "trojan",
            "fixture%40example%2B1",
            &["grpc", "ws", "tcp"][..],
        ),
    ] {
        for transport in transports {
            for explicit in [false, true] {
                let extra = if explicit {
                    "&host=tls.example&sni=tls.example"
                } else {
                    ""
                };
                let tls = if scheme == "vless" {
                    "&security=tls&encryption=none"
                } else {
                    ""
                };
                let raw = format!("{scheme}://{identity}@{SOURCE}:8443?type={transport}{tls}&path=%2Ffoo%3Fbar%3D1&serviceName=s%2Bv&fp=chrome&alpn=h2%2Chttp%2F1.1{extra}#old");
                let (protocol, output) = export(&raw, label, IP).expect("valid synthetic link");
                let uri = Url::parse(&output).unwrap();
                assert_eq!(protocol, format!("{scheme}/{transport}"));
                assert_eq!(uri.host_str(), Some("192.0.2.7"));
                assert_eq!(uri.port(), Some(8443));
                assert!(uri.username() == identity);
                assert_eq!(
                    decode_component(uri.fragment().unwrap()),
                    format!("{label} · {IP}")
                );
                let source = Url::parse(&raw).unwrap();
                let mut expected = fields(&source);
                let endpoint_name = if explicit { "tls.example" } else { SOURCE };
                expected.insert("sni".into(), endpoint_name.into());
                expected.insert("host".into(), endpoint_name.into());
                expected.insert("security".into(), "tls".into());
                assert_eq!(fields(&uri), expected, "{protocol}, explicit={explicit}");
            }
        }
    }
}

#[test]
fn one_sided_overrides_follow_the_transport_not_the_new_ip() {
    let other = "override.example";
    let cases = [
        ("ws", "", other, other, other),
        ("httpupgrade", "", other, other, other),
        ("xhttp", "", other, SOURCE, other),
        ("tcp", "", other, SOURCE, other),
        ("grpc", "", SOURCE, SOURCE, SOURCE),
        ("ws", other, "", other, SOURCE),
        ("httpupgrade", other, "", other, SOURCE),
        ("xhttp", other, "", other, other),
        ("grpc", other, "", other, other),
        ("tcp", other, "", other, SOURCE),
        ("ws", "tls.example", other, "tls.example", other),
        ("xhttp", "tls.example", other, "tls.example", other),
    ];
    for (transport, sni, host, expected_sni, expected_host) in cases {
        let raw = format!("vless://{ID}@{SOURCE}:443?type={transport}&sni={sni}&host={host}");
        let (_, output) = export(&raw, "", IP).unwrap();
        let q = fields(&Url::parse(&output).unwrap());
        assert_eq!(q["sni"], expected_sni);
        assert_eq!(q["host"], expected_host);
    }
}

#[test]
fn empty_transport_is_tcp_and_original_ipv4_or_idn_is_not_replaced_in_identity() {
    for (original, suffix, expected) in [
        ("192.0.2.1", "", "192.0.2.1"),
        (
            "origin.example",
            "?type=&sni=&host=&security=",
            "origin.example",
        ),
        ("样例.example", "?type=ws", "样例.example"),
    ] {
        let raw = format!("trojan://fixture@{original}:443{suffix}");
        let (protocol, output) = export(&raw, "", IP).unwrap();
        let expected_transport = if suffix.contains("type=ws") {
            "ws"
        } else {
            "tcp"
        };
        assert_eq!(protocol, format!("trojan/{expected_transport}"));
        let q = fields(&Url::parse(&output).unwrap());
        assert_eq!(q["security"], "tls");
        assert_eq!(q["sni"], expected);
        assert_eq!(q["host"], expected);
    }
}

#[test]
fn rejects_unusable_node_configs_without_guessing_ports_or_changing_explicit_grpc_identity() {
    for raw in [
        "https://fixture@original.example:443",
        "trojan://fixture@original.example",
        "trojan://fixture@original.example:0",
        "trojan://fixture@original.example:65536",
        "trojan://fixture@[2001:db8::1]:443",
        "trojan://fixture@[::ffff:192.0.2.1]:443",
        "trojan://fixture@2001:db8::1:443",
        "trojan://fixture@%3A%3A1:443",
        "trojan://fixture@original%2Eexample:443",
        "trojan://original.example:443",
        "trojan://:pass@original.example:443",
        "trojan://fixture:pass@original.example:443",
        "trojan://fixture:@original.example:443",
        "vless://invalid@original.example:443",
        "trojan://fixture@original.example:443/not-a-node-path",
        "trojan://fixture@original.example:443?type=httpupgrade",
        "trojan://fixture@original.example:443?type=xhttp",
        "trojan://fixture@original.example:443?security=none",
        "trojan://fixture@original.example:443?sni=one.example&sni=two.example",
        "trojan://fixture@original.example:443?type=grpc&host=unmatched.example",
        "trojan://fixture@original.example:443?type=grpc&host=one.example&sni=two.example",
        "trojan://fixture@original.example:443?path=%ZZ",
        "trojan://fixture@original.example:443?type=ws;host=one.example",
    ] {
        assert!(
            export(raw, "", IP).is_none(),
            "unsupported node was exported"
        );
    }
    for suffix in [
        "type=quic",
        "security=reality",
        "type=xhttp&mode=invalid",
        "unknown=1",
        "encryption=invalid",
    ] {
        assert!(export(&format!("vless://{ID}@{SOURCE}:443?{suffix}"), "", IP).is_none());
    }
}
