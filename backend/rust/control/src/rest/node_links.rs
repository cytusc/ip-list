use std::{collections::BTreeMap, net::Ipv4Addr};
use url::Url;

// The blacklist is live policy, not evidence from the last successful probe or snapshot.
pub(super) const EXPORTABLE_IP: &str = include_str!("node_links/exportable_ip.sql");

// Unlike query values, userinfo and host strings treat '+' and '&' literally.
fn decode_component(value: &str) -> String {
    super::url_decode(&value.replace('+', "%2B").replace('&', "%26"))
}

/// Mirror the Go worker's parseShare/nodeLink contract without opening a connection.
/// Only the connection IP and label change; pin the upstream identity *before* replacing the host.
pub(super) fn export(raw: &str, name: &str, ip: Ipv4Addr) -> Option<(String, String)> {
    if raw.len() > 8192 || raw.chars().any(|c| c.is_whitespace() || c.is_control()) {
        return None;
    }
    // Url tolerates malformed percent escapes, unlike Go's url.Parse/ParseQuery.
    let bytes = raw.as_bytes();
    if bytes.iter().enumerate().any(|(i, &byte)| {
        byte == b'%'
            && !bytes
                .get(i + 1..i + 3)
                .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
    }) {
        return None;
    }
    let mut uri = Url::parse(raw).ok()?;
    let scheme = uri.scheme();
    // Url drops an explicitly empty password ("user:@"); the worker rejects that form too.
    let authority = raw.split_once("://")?.1.split(['/', '?', '#']).next()?;
    let (userinfo, _) = authority.rsplit_once('@')?;
    if !matches!(scheme, "vless" | "trojan")
        || uri.username().is_empty()
        || userinfo.contains(':')
        || !uri.path().is_empty()
        || uri.port()? == 0
        || uri.query().is_some_and(|q| q.contains(';'))
    {
        return None;
    }
    if scheme == "vless" {
        let id = decode_component(uri.username());
        if id.len() != 36
            || !id.bytes().enumerate().all(|(i, b)| match i {
                8 | 13 | 18 | 23 => b == b'-',
                _ => b.is_ascii_hexdigit(),
            })
        {
            return None;
        }
    }
    let host = uri.host_str()?;
    // Go's url.Parse forbids %-encoded ASCII in a hostname except a literal %25.
    // Opaque hosts in the url crate also retain IDNs as encoded UTF-8.
    if matches!(uri.host()?, url::Host::Ipv6(_))
        || host
            .as_bytes()
            .windows(3)
            .any(|p| matches!(p, [b'%', b'0'..=b'7', _]) && p != b"%25")
    {
        return None;
    }
    let original = decode_component(host);

    let mut query = BTreeMap::new();
    for (key, value) in uri.query_pairs() {
        if !matches!(
            key.as_ref(),
            "encryption"
                | "security"
                | "sni"
                | "type"
                | "path"
                | "host"
                | "mode"
                | "alpn"
                | "serviceName"
                | "fp"
        ) || query.insert(key.into_owned(), value.into_owned()).is_some()
        {
            return None;
        }
    }
    let get = |key: &str| query.get(key).map(String::as_str).unwrap_or("");
    let transport = match get("type") {
        "" => "tcp",
        other => other,
    };
    if !matches!(transport, "tcp" | "ws" | "grpc" | "httpupgrade" | "xhttp")
        || !matches!(get("encryption"), "" | "none")
        || !matches!(get("security"), "" | "none" | "tls")
        || (scheme == "trojan"
            && (!matches!(transport, "tcp" | "ws" | "grpc") || get("security") == "none"))
        || (transport == "xhttp"
            && !matches!(
                get("mode"),
                "" | "auto" | "packet-up" | "stream-up" | "stream-one"
            ))
    {
        return None;
    }
    let sni = match (get("sni"), get("host"), transport) {
        ("", host, "ws" | "httpupgrade") if !host.is_empty() => host,
        ("", _, _) => &original,
        (explicit, _, _) => explicit,
    };
    let host = match (get("host"), transport) {
        ("", "xhttp" | "grpc") => sni,
        ("", _) => &original,
        (explicit, _) => explicit,
    };
    if transport == "grpc" && host != sni {
        return None;
    }
    let protocol = format!("{scheme}/{transport}");
    let (sni, host) = (sni.to_owned(), host.to_owned());
    query.insert("sni".into(), sni);
    query.insert("host".into(), host);
    if scheme == "trojan" {
        query.insert("security".into(), "tls".into());
    }
    uri.query_pairs_mut().clear().extend_pairs(query);
    uri.set_host(Some(&ip.to_string())).ok()?;
    // Encode the complete new label (including literal '#', '%' and '+') exactly once.
    let label = format!("{name} · {ip}");
    let label: String = url::form_urlencoded::byte_serialize(label.as_bytes()).collect();
    uri.set_fragment(Some(&label.replace('+', "%20")));
    Some((protocol, uri.into()))
}

#[cfg(test)]
mod tests;
