//! ASN management: fetch ASN overview and announced IPv4 prefixes from
//! RIPEstat, cache MaxMind geo blocks, and group IPv4 prefixes by region.
//!
//! The browser list uses the shared `/api/lists/asns` envelope, while the
//! detail page reads `/api/asns/{id}`. All mutations stay on the Rust control
//! plane; the Go worker is not involved.

use super::*;
use crate::rest::{
    database, db_failure, json_rows, normalized_page, page_headers, page_number, page_object,
    page_offset, query_value,
};
use serde::de::DeserializeOwned;
use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::net::Ipv4Addr;
use std::sync::{Mutex, OnceLock};
use std::time::{Duration, Instant};
use tokio::task::JoinSet;

const PAGE_SIZE: i64 = 50;
const GEO_CACHE_DAYS: i64 = 7;
/// At most 32 individual prefix lookups after block lookups, so a single
/// sync cannot fan out into hundreds of RIPEstat requests.
const DIRECT_GEO_LIMIT: usize = 32;
const GEO_BUDGET: Duration = Duration::from_secs(24);

// ---------------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------------

#[derive(Deserialize, Default)]
struct AsnInput {
    #[serde(default)]
    asn: Value,
    #[serde(default)]
    name: String,
    #[serde(default)]
    description: String,
}

#[derive(Deserialize, Default)]
struct AsnEditInput {
    #[serde(default)]
    name: String,
    #[serde(default)]
    description: String,
}

#[derive(Deserialize, Default)]
struct AsnConfigInput {
    #[serde(default)]
    countries: Vec<String>,
}

#[derive(Deserialize)]
struct RipeEnvelope<T> {
    #[serde(default)]
    status: String,
    data: Option<T>,
}

#[derive(Deserialize, Default)]
struct AsOverview {
    #[serde(default, deserialize_with = "lenient_string")]
    holder: String,
    #[serde(default)]
    announced: Option<bool>,
}

#[derive(Deserialize, Default)]
struct AnnouncedData {
    #[serde(default, deserialize_with = "lenient_vec")]
    prefixes: Vec<AnnouncedPrefix>,
}

#[derive(Deserialize, Default)]
struct AnnouncedPrefix {
    #[serde(default, deserialize_with = "lenient_string")]
    prefix: String,
}

#[derive(Deserialize, Default)]
struct WhoisEntry {
    #[serde(default, deserialize_with = "lenient_string")]
    key: String,
    #[serde(default, deserialize_with = "lenient_string")]
    value: String,
}

#[derive(Deserialize, Default)]
struct WhoisData {
    #[serde(default, deserialize_with = "lenient_vec")]
    records: Vec<Vec<WhoisEntry>>,
}

#[derive(Deserialize, Default, Serialize, Clone)]
struct GeoLocation {
    #[serde(default, deserialize_with = "lenient_string")]
    country: String,
    #[serde(default, deserialize_with = "lenient_string")]
    city: String,
    #[serde(default, deserialize_with = "lenient_vec")]
    resources: Vec<String>,
    #[serde(default)]
    covered_percentage: Option<f64>,
}

fn lenient_string<'de, D>(deserializer: D) -> Result<String, D::Error>
where
    D: serde::Deserializer<'de>,
{
    Ok(Option::<String>::deserialize(deserializer)?.unwrap_or_default())
}

fn lenient_vec<'de, D, T>(deserializer: D) -> Result<Vec<T>, D::Error>
where
    D: serde::Deserializer<'de>,
    T: Deserialize<'de>,
{
    Ok(Option::<Vec<T>>::deserialize(deserializer)?.unwrap_or_default())
}

#[derive(Deserialize, Default)]
struct GeoResource {
    #[serde(default, deserialize_with = "lenient_vec")]
    locations: Vec<GeoLocation>,
}

#[derive(Deserialize, Default)]
struct GeoData {
    #[serde(default, deserialize_with = "lenient_vec")]
    located_resources: Vec<GeoResource>,
}

#[derive(Default)]
struct WhoisInfo {
    registry: String,
    country: String,
    registered_on: String,
}

/// One canonical IPv4 prefix. Only IPv4 prefixes are accepted or stored.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord)]
struct V4Prefix {
    addr: u32,
    last: u32,
    bits: u8,
    text: String,
}

struct RangeGeo {
    start: u32,
    end: u32,
    bits: u8,
    coverage: f64,
    country: String,
    city: String,
}

// ---------------------------------------------------------------------------
// Parsing helpers
// ---------------------------------------------------------------------------

pub(crate) fn normalize_v4_prefix(raw: &str) -> Option<String> {
    parse_v4_prefix(raw).map(|prefix| prefix.text)
}

fn parse_v4_prefix(raw: &str) -> Option<V4Prefix> {
    let (ip, bits) = raw.trim().split_once('/')?;
    let bits: u8 = bits.parse().ok()?;
    if bits > 32 {
        return None;
    }
    let addr = u32::from(ip.parse::<Ipv4Addr>().ok()?);
    let mask = if bits == 0 {
        0
    } else {
        u32::MAX << (32 - bits)
    };
    let addr = addr & mask;
    let size = 1u64 << (32 - bits);
    let last = (addr as u64 + size - 1) as u32;
    Some(V4Prefix {
        addr,
        last,
        bits,
        text: format!("{}/{}", Ipv4Addr::from(addr), bits),
    })
}

fn normalize_asn(raw: &str) -> Option<i64> {
    let value = raw.trim().to_ascii_uppercase();
    let number = value.strip_prefix("AS").unwrap_or(&value).trim();
    if number.is_empty() || !number.bytes().all(|byte| byte.is_ascii_digit()) {
        return None;
    }
    let parsed: u64 = number.parse().ok()?;
    if parsed == 0 || parsed > 4_294_967_295 {
        return None;
    }
    Some(parsed as i64)
}

fn asn_from_value(value: &Value) -> Option<String> {
    match value {
        Value::String(text) => Some(text.clone()),
        Value::Number(number) => Some(number.to_string()),
        _ => None,
    }
}

fn country_code(raw: &str) -> String {
    let code = raw.trim().to_ascii_uppercase();
    if code.len() == 2 && code.bytes().all(|byte| byte.is_ascii_uppercase()) {
        code
    } else {
        String::new()
    }
}

fn truncate_chars(raw: &str, limit: usize) -> String {
    raw.trim().chars().take(limit).collect()
}

/// Union of IPv4 intervals. Overlapping announcements (a parent /19 plus a
/// more-specific /20) must not inflate the address total.
fn union_address_count(mut ranges: Vec<(u32, u32)>) -> u64 {
    if ranges.is_empty() {
        return 0;
    }
    ranges.sort_unstable();
    let mut total = 0u64;
    let (mut start, mut end) = ranges[0];
    for (next_start, next_end) in ranges.into_iter().skip(1) {
        if next_start <= end.saturating_add(1) {
            end = end.max(next_end);
        } else {
            total += u64::from(end - start) + 1;
            start = next_start;
            end = next_end;
        }
    }
    total + u64::from(end - start) + 1
}

fn unique_address_count(prefixes: &[V4Prefix]) -> u64 {
    union_address_count(
        prefixes
            .iter()
            .map(|prefix| (prefix.addr, prefix.last))
            .collect(),
    )
}

fn block_for(prefix: &V4Prefix) -> String {
    if prefix.bits < 12 {
        return prefix.text.clone();
    }
    let first = (prefix.addr >> 24) as u8;
    let second = ((prefix.addr >> 16) as u8) & 0xf0;
    format!("{first}.{second}.0.0/12")
}

fn geo_ranges(locations: &[GeoLocation]) -> Vec<RangeGeo> {
    let mut ranges = Vec::new();
    for location in locations {
        let country = country_code(&location.country);
        if country.is_empty() {
            continue;
        }
        let city = truncate_chars(&location.city, 100);
        for resource in &location.resources {
            let Some(prefix) = parse_v4_prefix(resource) else {
                continue;
            };
            ranges.push(RangeGeo {
                start: prefix.addr,
                end: prefix.last,
                bits: prefix.bits,
                coverage: location.covered_percentage.unwrap_or(0.0),
                country: country.clone(),
                city: city.clone(),
            });
        }
    }
    ranges
}

/// Pick the advertised range covering the most addresses of the prefix. A
/// /16 can span several countries; assigning the whole prefix to its largest
/// covered region is more useful than dropping it into "unknown". A more
/// specific range wins when the covered address count is equal.
fn locate(prefix: &V4Prefix, ranges: &[RangeGeo]) -> Option<(String, String)> {
    fn overlap(range: &RangeGeo, prefix: &V4Prefix) -> u64 {
        let start = range.start.max(prefix.addr);
        let end = range.end.min(prefix.last);
        if start <= end {
            u64::from(end - start) + 1
        } else {
            0
        }
    }
    ranges
        .iter()
        .filter(|range| overlap(range, prefix) > 0)
        .max_by(|left, right| {
            overlap(left, prefix)
                .cmp(&overlap(right, prefix))
                .then_with(|| left.bits.cmp(&right.bits))
                .then_with(|| {
                    left.coverage
                        .partial_cmp(&right.coverage)
                        .unwrap_or(std::cmp::Ordering::Equal)
                })
        })
        .map(|range| (range.country.clone(), range.city.clone()))
}

// ---------------------------------------------------------------------------
// RIPEstat
// ---------------------------------------------------------------------------

fn ripe_url(endpoint: &str, resource: &str) -> String {
    let mut url = url::Url::parse(&format!("https://stat.ripe.net/data/{endpoint}/data.json"))
        .expect("static RIPEstat URL");
    url.query_pairs_mut().append_pair("resource", resource);
    url.to_string()
}

async fn ripe_json<T: DeserializeOwned>(
    client: &reqwest::Client,
    endpoint: &str,
    resource: &str,
) -> Result<T, String> {
    let response = client
        .get(ripe_url(endpoint, resource))
        .header(reqwest::header::USER_AGENT, "ip-list-asn/1.0")
        .timeout(Duration::from_secs(10))
        .send()
        .await
        .map_err(|error| format!("请求 RIPEstat 失败：{error}"))?;
    let status = response.status();
    if !status.is_success() {
        return Err(format!("RIPEstat 返回 HTTP {status}"));
    }
    let envelope: RipeEnvelope<T> = response
        .json()
        .await
        .map_err(|error| format!("RIPEstat 返回内容无法解析：{error}"))?;
    if envelope.status != "ok" {
        return Err("RIPEstat 未返回有效数据".into());
    }
    envelope
        .data
        .ok_or_else(|| "RIPEstat 返回空数据".to_string())
}

async fn fetch_overview(client: &reqwest::Client, number: i64) -> Result<AsOverview, String> {
    ripe_json(client, "as-overview", &format!("AS{number}")).await
}

async fn fetch_announced(client: &reqwest::Client, number: i64) -> Result<AnnouncedData, String> {
    ripe_json(client, "announced-prefixes", &format!("AS{number}")).await
}

async fn fetch_whois_info(client: &reqwest::Client, number: i64) -> Result<WhoisInfo, String> {
    let data: WhoisData = ripe_json(client, "whois", &format!("AS{number}")).await?;
    let mut info = WhoisInfo::default();
    for record in data.records {
        for entry in record {
            let key = entry.key.to_ascii_lowercase();
            let value = entry.value.trim();
            if info.registered_on.is_empty() && key == "regdate" {
                if let Some(date) = value.get(..10) {
                    if date
                        .bytes()
                        .all(|byte| byte.is_ascii_digit() || byte == b'-')
                    {
                        info.registered_on = date.to_string();
                    }
                }
            }
            if info.registry.is_empty() && key == "source" {
                info.registry = truncate_chars(&value.to_ascii_uppercase(), 32);
            }
            if info.country.is_empty() && key == "country" {
                info.country = country_code(value);
            }
        }
    }
    Ok(info)
}

async fn fetch_geo_locations(
    client: &reqwest::Client,
    resource: &str,
) -> Result<Vec<GeoLocation>, String> {
    let data: GeoData = ripe_json(client, "maxmind-geo-lite", resource).await?;
    let mut locations = Vec::new();
    for item in data.located_resources {
        locations.extend(item.locations);
    }
    if locations.is_empty() {
        return Err("未返回归属地信息".into());
    }
    Ok(locations)
}

// ---------------------------------------------------------------------------
// Geo cache
// ---------------------------------------------------------------------------

fn db_message(error: tokio_postgres::Error) -> String {
    let detail = match error.as_db_error() {
        Some(db) => format!("{}: {}", db.code().code(), db.message()),
        None => error.to_string(),
    };
    crate::log_repeated("asn database error", &detail);
    detail
}

async fn load_block_locations(
    client: &tokio_postgres::Client,
    blocks: &[String],
) -> Result<HashMap<String, Vec<GeoLocation>>, String> {
    let mut result = HashMap::new();
    if blocks.is_empty() {
        return Ok(result);
    }
    let rows = client
        .query(
            "SELECT block::text, locations::text FROM ip_block_locations \
             WHERE block::text=ANY($1::text[]) \
             AND checked_at > now() - make_interval(days => $2)",
            &[&blocks.to_vec(), &(GEO_CACHE_DAYS as i32)],
        )
        .await
        .map_err(db_message)?;
    for row in rows {
        let block: String = row.get(0);
        let raw: String = row.get(1);
        if let Ok(locations) = serde_json::from_str::<Vec<GeoLocation>>(&raw) {
            result.insert(block, locations);
        }
    }
    Ok(result)
}

async fn save_block_locations(
    client: &tokio_postgres::Client,
    block: &str,
    locations: &[GeoLocation],
) {
    let raw = match serde_json::to_string(locations) {
        Ok(value) => value,
        Err(_) => return,
    };
    if let Err(error) = client
        .execute(
            "INSERT INTO ip_block_locations(block,locations,checked_at) \
             VALUES($1::text::cidr,$2::text::jsonb,now()) \
             ON CONFLICT(block) DO UPDATE SET locations=excluded.locations,checked_at=now()",
            &[&block, &raw],
        )
        .await
    {
        crate::log_repeated("asn geo cache write", &error.to_string());
    }
}

async fn fetch_block_locations(
    state: &AppState,
    client: &tokio_postgres::Client,
    blocks: &[String],
    deadline: Instant,
) -> HashMap<String, Vec<GeoLocation>> {
    let mut result = HashMap::new();
    for chunk in blocks.chunks(4) {
        if Instant::now() >= deadline {
            break;
        }
        let mut tasks = JoinSet::new();
        for block in chunk {
            let http = state.client.clone();
            let resource = block.clone();
            tasks.spawn(async move {
                let value = fetch_geo_locations(&http, &resource).await;
                (resource, value)
            });
        }
        while let Some(joined) = tasks.join_next().await {
            let Ok((block, value)) = joined else {
                continue;
            };
            match value {
                Ok(locations) => {
                    save_block_locations(client, &block, &locations).await;
                    result.insert(block, locations);
                }
                Err(error) => crate::log_repeated("asn geo lookup", &format!("{block}: {error}")),
            }
        }
    }
    result
}

async fn fetch_prefix_locations(
    state: &AppState,
    client: &tokio_postgres::Client,
    prefixes: &[V4Prefix],
    deadline: Instant,
) -> Vec<(String, Vec<GeoLocation>)> {
    let mut result = Vec::new();
    for chunk in prefixes.chunks(4) {
        if Instant::now() >= deadline {
            break;
        }
        let mut tasks = JoinSet::new();
        for prefix in chunk {
            let http = state.client.clone();
            let resource = prefix.text.clone();
            tasks.spawn(async move {
                let value = fetch_geo_locations(&http, &resource).await;
                (resource, value)
            });
        }
        while let Some(joined) = tasks.join_next().await {
            let Ok((prefix, value)) = joined else {
                continue;
            };
            if let Ok(locations) = value {
                save_block_locations(client, &prefix, &locations).await;
                result.push((prefix, locations));
            }
        }
    }
    result
}

// ---------------------------------------------------------------------------
// Sync
// ---------------------------------------------------------------------------

static SYNCING: OnceLock<Mutex<HashSet<String>>> = OnceLock::new();

fn begin_sync(id: &str) -> bool {
    let set = SYNCING.get_or_init(|| Mutex::new(HashSet::new()));
    let mut guard = set.lock().unwrap_or_else(|poisoned| poisoned.into_inner());
    guard.insert(id.to_string())
}

struct SyncGuard {
    id: String,
}

impl Drop for SyncGuard {
    fn drop(&mut self) {
        if let Some(set) = SYNCING.get() {
            let mut guard = set.lock().unwrap_or_else(|poisoned| poisoned.into_inner());
            guard.remove(&self.id);
        }
    }
}

async fn mark_sync_error(client: &tokio_postgres::Client, id: &str, message: &str) {
    let detail = truncate_chars(message, 500);
    if let Err(error) = client
        .execute(
            "UPDATE asns SET last_error=$2,updated_at=now() WHERE id=$1::text::uuid",
            &[&id, &detail],
        )
        .await
    {
        crate::log_repeated("asn sync error write", &error.to_string());
    }
}

async fn refresh_asn(
    state: &AppState,
    client: &tokio_postgres::Client,
    id: &str,
    number: i64,
) -> Result<Option<String>, String> {
    match refresh_asn_inner(state, client, id, number).await {
        Ok(warning) => Ok(warning),
        Err(error) => {
            mark_sync_error(client, id, &error).await;
            Err(error)
        }
    }
}

async fn refresh_asn_inner(
    state: &AppState,
    client: &tokio_postgres::Client,
    id: &str,
    number: i64,
) -> Result<Option<String>, String> {
    let (overview, announced, whois) = tokio::join!(
        fetch_overview(&state.client, number),
        fetch_announced(&state.client, number),
        fetch_whois_info(&state.client, number),
    );

    let announced = announced.map_err(|error| format!("获取宣告前缀失败：{error}"))?;
    let mut unique = BTreeMap::<(u32, u8), V4Prefix>::new();
    for item in announced.prefixes {
        if let Some(prefix) = parse_v4_prefix(&item.prefix) {
            unique.entry((prefix.addr, prefix.bits)).or_insert(prefix);
        }
    }
    let prefixes: Vec<V4Prefix> = unique.into_values().collect();
    let address_count = unique_address_count(&prefixes) as i64;
    let prefix_count = prefixes.len() as i32;

    let mut warnings = Vec::new();
    let (holder, announced_flag, overview_warning) = match overview {
        Ok(value) => (
            truncate_chars(&value.holder, 200),
            value.announced.unwrap_or(false) || !prefixes.is_empty(),
            None,
        ),
        Err(error) => {
            let message = format!("ASN 概况暂未获取：{error}");
            (String::new(), !prefixes.is_empty(), Some(message))
        }
    };
    if let Some(message) = overview_warning {
        warnings.push(message);
    }
    if prefixes.is_empty() {
        warnings.push("该 ASN 当前没有 IPv4 宣告网段".into());
    }

    let (registry, registry_country, registered_on) = match whois {
        Ok(info) => (info.registry, info.country, info.registered_on),
        Err(_) => (String::new(), String::new(), String::new()),
    };

    // Load cached /12 MaxMind data, then fetch only the missing blocks. A
    // /12 response lists all city ranges it covers, so most ASN prefixes are
    // resolved without one request per prefix.
    let block_set: BTreeSet<String> = prefixes.iter().map(block_for).collect();
    let blocks: Vec<String> = block_set.into_iter().collect();
    let cached = load_block_locations(client, &blocks).await?;
    let missing_blocks: Vec<String> = blocks
        .iter()
        .filter(|block| !cached.contains_key(*block))
        .cloned()
        .collect();
    let deadline = Instant::now() + GEO_BUDGET;
    let fetched = fetch_block_locations(state, client, &missing_blocks, deadline).await;

    let mut locations = Vec::<GeoLocation>::new();
    for values in cached.values().chain(fetched.values()) {
        locations.extend(values.clone());
    }
    let mut ranges = geo_ranges(&locations);
    let mut located = HashMap::<(u32, u8), (String, String)>::new();
    for prefix in &prefixes {
        if let Some((country, city)) = locate(prefix, &ranges) {
            located.insert((prefix.addr, prefix.bits), (country, city));
        }
    }

    let unmatched: Vec<V4Prefix> = prefixes
        .iter()
        .filter(|prefix| !located.contains_key(&(prefix.addr, prefix.bits)))
        .take(DIRECT_GEO_LIMIT)
        .cloned()
        .collect();
    if !unmatched.is_empty() && Instant::now() < deadline {
        let direct = fetch_prefix_locations(state, client, &unmatched, deadline).await;
        for (resource, values) in direct {
            ranges.extend(geo_ranges(&values));
            if let Some(prefix) = parse_v4_prefix(&resource) {
                if let Some((country, city)) = locate(&prefix, &ranges) {
                    located.insert((prefix.addr, prefix.bits), (country, city));
                }
            }
        }
        for prefix in &unmatched {
            if located.contains_key(&(prefix.addr, prefix.bits)) {
                continue;
            }
            if let Some((country, city)) = locate(prefix, &ranges) {
                located.insert((prefix.addr, prefix.bits), (country, city));
            }
        }
    }

    let missing_geo = prefixes
        .iter()
        .filter(|prefix| !located.contains_key(&(prefix.addr, prefix.bits)))
        .count();
    if missing_geo > 0 {
        warnings.push(format!(
            "{missing_geo} 个网段暂未获取归属地，可稍后再次同步"
        ));
    }

    let mut prefix_texts = Vec::with_capacity(prefixes.len());
    let mut prefix_countries = Vec::with_capacity(prefixes.len());
    let mut prefix_cities = Vec::with_capacity(prefixes.len());
    let mut regions = BTreeSet::<String>::new();
    for prefix in &prefixes {
        let (country, city) = located
            .get(&(prefix.addr, prefix.bits))
            .cloned()
            .unwrap_or_default();
        regions.insert(country.clone());
        prefix_texts.push(prefix.text.clone());
        prefix_countries.push(country);
        prefix_cities.push(city);
    }
    let region_count = regions.len() as i32;

    client
        .execute(
            "WITH removed AS (DELETE FROM asn_prefixes WHERE asn_id=$1::text::uuid) \
             INSERT INTO asn_prefixes(asn_id,prefix,country,city) \
             SELECT $1::text::uuid,t.prefix::cidr,t.country,t.city \
             FROM ROWS FROM (unnest($2::text[]),unnest($3::text[]),unnest($4::text[])) AS t(prefix,country,city)",
            &[
                &id,
                &prefix_texts,
                &prefix_countries,
                &prefix_cities,
            ],
        )
        .await
        .map_err(db_message)?;

    client
        .execute(
            "UPDATE asns SET holder=$2,registry=$3,registry_country=$4,registered_on=$5,announced=$6,\
             prefix_count=$7,address_count=$8,region_count=$9,synced_at=now(),\
             last_error='',updated_at=now() WHERE id=$1::text::uuid",
            &[
                &id,
                &holder,
                &registry,
                &registry_country,
                &registered_on,
                &announced_flag,
                &prefix_count,
                &address_count,
                &region_count,
            ],
        )
        .await
        .map_err(db_message)?;

    if warnings.is_empty() {
        Ok(None)
    } else {
        Ok(Some(warnings.join("；")))
    }
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

async fn load_asn_json(client: &tokio_postgres::Client, id: &str) -> Result<Option<Value>, String> {
    let row = client
        .query_opt(
            "SELECT row_to_json(t)::text FROM (\
             SELECT id::text,asn_number,name,holder,registry,registry_country,registered_on,announced,\
             prefix_count,address_count,region_count,region_countries,description,last_error,synced_at,\
             created_at,updated_at FROM asns WHERE id=$1::text::uuid) t",
            &[&id],
        )
        .await
        .map_err(db_message)?;
    let Some(row) = row else {
        return Ok(None);
    };
    let raw: String = row.get(0);
    serde_json::from_str(&raw)
        .map(Some)
        .map_err(|_| "数据库返回内容无法解析".to_string())
}

pub(crate) async fn asn_list_payload(client: &tokio_postgres::Client, uri: &str) -> Response {
    let search = query_value(uri, "search");
    let predicate = " FROM asns a WHERE ($1='' OR position(lower($1) in lower(\
         'AS'||a.asn_number::text||' '||a.name||' '||a.holder||' '||a.registry||' '||a.description))>0)";
    let count_sql = format!("SELECT count(*){predicate}");
    let requested = match page_number(uri) {
        Ok(value) => value,
        Err(response) => return response,
    };
    let total: i64 = match client.query_one(&count_sql, &[&search]).await {
        Ok(row) => row.get(0),
        Err(error) => return db_failure(error),
    };
    let page = normalized_page(requested, total, PAGE_SIZE);
    let data_sql = format!(
        "SELECT COALESCE(json_agg(t),'[]'::json)::text FROM (\
         SELECT id::text,asn_number,name,holder,registry,registry_country,registered_on,announced,\
         prefix_count,address_count,region_count,region_countries,description,last_error,synced_at,\
         created_at,updated_at{predicate} ORDER BY created_at DESC,id DESC \
         LIMIT $2 OFFSET $3) t"
    );
    let items = match json_rows(
        client,
        &data_sql,
        &[&search, &PAGE_SIZE, &page_offset(page, PAGE_SIZE)],
    )
    .await
    {
        Ok(value) => value,
        Err(response) => return response,
    };
    let aggregate = client
        .query_one(
            "SELECT count(*),COALESCE(sum(prefix_count),0)::bigint,\
             COALESCE(sum(address_count),0)::bigint FROM asns",
            &[],
        )
        .await;
    let (all_total, prefix_total, address_total) = match aggregate {
        Ok(row) => (
            row.get::<_, i64>(0),
            row.get::<_, i64>(1),
            row.get::<_, i64>(2),
        ),
        Err(error) => return db_failure(error),
    };
    let mut body = page_object(items, total, page, PAGE_SIZE);
    if let Value::Object(map) = &mut body {
        map.insert("allTotal".into(), json!(all_total));
        map.insert("prefixTotal".into(), json!(prefix_total));
        map.insert("addressTotal".into(), json!(address_total));
    }
    page_headers(Json(body), total, page, PAGE_SIZE)
}

async fn asn_list(
    State(state): State<AppState>,
    OriginalUri(uri): OriginalUri,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    asn_list_payload(&client, uri.query().unwrap_or("")).await
}

async fn asn_detail(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !valid_uuid(&id) {
        return error(StatusCode::BAD_REQUEST, "ASN 配置 ID 无效");
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let asn = match load_asn_json(&client, &id).await {
        Ok(Some(value)) => value,
        Ok(None) => return error(StatusCode::NOT_FOUND, "ASN 配置不存在或已删除"),
        Err(_) => {
            return error(
                StatusCode::SERVICE_UNAVAILABLE,
                "数据库暂时不可用，请稍后重试",
            )
        }
    };

    let rows = match client
        .query(
            "SELECT prefix::text,country,city FROM asn_prefixes \
             WHERE asn_id=$1::text::uuid ORDER BY prefix",
            &[&id],
        )
        .await
    {
        Ok(value) => value,
        Err(error) => return db_failure(error),
    };
    struct Region {
        country: String,
        prefix_count: i64,
        address_count: i64,
        prefixes: Vec<Value>,
        ranges: Vec<(u32, u32)>,
    }
    let mut groups = BTreeMap::<String, Region>::new();
    for row in rows {
        let prefix: String = row.get(0);
        let country: String = row.get(1);
        let city: String = row.get(2);
        let Some(parsed) = parse_v4_prefix(&prefix) else {
            continue;
        };
        let entry = groups.entry(country.clone()).or_insert_with(|| Region {
            country: country.clone(),
            prefix_count: 0,
            address_count: 0,
            prefixes: Vec::new(),
            ranges: Vec::new(),
        });
        entry.prefix_count += 1;
        entry.ranges.push((parsed.addr, parsed.last));
        entry.prefixes.push(json!({"prefix": prefix, "city": city}));
    }
    let mut regions: Vec<Region> = groups.into_values().collect();
    for region in &mut regions {
        region.address_count = union_address_count(std::mem::take(&mut region.ranges)) as i64;
    }
    regions.sort_by(|left, right| {
        left.country
            .is_empty()
            .cmp(&right.country.is_empty())
            .then_with(|| right.address_count.cmp(&left.address_count))
            .then_with(|| right.prefix_count.cmp(&left.prefix_count))
            .then_with(|| left.country.cmp(&right.country))
    });
    let regions: Vec<Value> = regions
        .into_iter()
        .map(|region| {
            json!({
                "country": region.country,
                "prefix_count": region.prefix_count,
                "address_count": region.address_count,
                "prefixes": region.prefixes,
            })
        })
        .collect();
    let dead_prefix_count: i64 = client
        .query_one(
            "SELECT count(*) FROM dead_prefixes d \
             WHERE d.enabled AND d.retry_at>now() \
             AND EXISTS(SELECT 1 FROM asn_prefixes p \
                        WHERE p.asn_id=$1::text::uuid AND d.cidr <<= p.prefix)",
            &[&id],
        )
        .await
        .map(|row| row.get(0))
        .unwrap_or(0);
    Json(json!({
        "asn": asn,
        "regions": regions,
        "dead_prefix_count": dead_prefix_count
    }))
    .into_response()
}

async fn create_asn(State(state): State<AppState>, headers: HeaderMap, body: Bytes) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    let input: AsnInput = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => {
            return error(
                StatusCode::BAD_REQUEST,
                "请求格式错误，请检查字段类型和内容",
            )
        }
    };
    let Some(raw_asn) = asn_from_value(&input.asn) else {
        return error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查表单中的内容",
            "asn",
            "请输入有效的 ASN 号，例如 AS906",
        );
    };
    let Some(number) = normalize_asn(&raw_asn) else {
        return error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查表单中的内容",
            "asn",
            "请输入有效的 ASN 号，例如 AS906",
        );
    };
    let name = input.name.trim();
    if name.chars().count() > 80 {
        return error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查表单中的内容",
            "name",
            "名称最多 80 个字符",
        );
    }
    let description = input.description.trim();
    if description.chars().count() > 500 {
        return error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查表单中的内容",
            "description",
            "备注最多 500 个字符",
        );
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let id: Option<String> = match client
        .query_opt(
            "INSERT INTO asns(asn_number,name,description) VALUES($1,$2,$3) \
             ON CONFLICT(asn_number) DO NOTHING RETURNING id::text",
            &[&number, &name, &description],
        )
        .await
    {
        Ok(row) => row.map(|value| value.get(0)),
        Err(error) => return db_failure(error),
    };
    let Some(id) = id else {
        return error(StatusCode::CONFLICT, "该 ASN 已在管理列表中");
    };
    if !begin_sync(&id) {
        return error(StatusCode::CONFLICT, "该 ASN 正在同步，请稍候");
    }
    let _guard = SyncGuard { id: id.clone() };
    let warning = match refresh_asn(&state, &client, &id, number).await {
        Ok(value) => value,
        Err(message) => Some(format!("已添加，但自动获取失败：{message}")),
    };
    (
        StatusCode::CREATED,
        Json(json!({"id": id, "warning": warning.unwrap_or_default()})),
    )
        .into_response()
}

async fn update_asn_config(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !valid_uuid(&id) {
        return error(StatusCode::BAD_REQUEST, "ASN 配置 ID 无效");
    }
    let input: AsnConfigInput = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => {
            return error(
                StatusCode::BAD_REQUEST,
                "请求格式错误，请检查字段类型和内容",
            )
        }
    };
    if input.countries.len() > 512 {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "一次最多保存 512 个地区");
    }
    let mut selected = BTreeSet::new();
    for raw in &input.countries {
        let value = raw.trim();
        if value == "__unknown__" {
            selected.insert(String::new());
            continue;
        }
        let country = country_code(value);
        if country.is_empty() {
            return error_fields(
                StatusCode::UNPROCESSABLE_ENTITY,
                "请检查地区配置",
                "countries",
                "地区代码无效",
            );
        }
        selected.insert(country);
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let exists: bool = match client
        .query_one(
            "SELECT EXISTS(SELECT 1 FROM asns WHERE id=$1::text::uuid)",
            &[&id],
        )
        .await
    {
        Ok(row) => row.get(0),
        Err(error) => return db_failure(error),
    };
    if !exists {
        return error(StatusCode::NOT_FOUND, "ASN 配置不存在或已删除");
    }
    let rows = match client
        .query(
            "SELECT DISTINCT country FROM asn_prefixes WHERE asn_id=$1::text::uuid",
            &[&id],
        )
        .await
    {
        Ok(value) => value,
        Err(error) => return db_failure(error),
    };
    let known: BTreeSet<String> = rows.into_iter().map(|row| row.get(0)).collect();
    if selected.iter().any(|country| !known.contains(country)) {
        return error(
            StatusCode::UNPROCESSABLE_ENTITY,
            "所选地区不在该 ASN 的当前地区数据中，请重新选择",
        );
    }
    let countries: Vec<String> = selected.into_iter().collect();
    match client
        .execute(
            "UPDATE asns SET region_countries=$2::text[],updated_at=now() \
             WHERE id=$1::text::uuid",
            &[&id, &countries],
        )
        .await
    {
        Ok(0) => error(StatusCode::NOT_FOUND, "ASN 配置不存在或已删除"),
        Ok(_) => Json(json!({"id": id, "countries": countries})).into_response(),
        Err(error) => db_failure(error),
    }
}

async fn update_asn(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !valid_uuid(&id) {
        return error(StatusCode::BAD_REQUEST, "ASN 配置 ID 无效");
    }
    let input: AsnEditInput = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => {
            return error(
                StatusCode::BAD_REQUEST,
                "请求格式错误，请检查字段类型和内容",
            )
        }
    };
    let name = input.name.trim();
    if name.chars().count() > 80 {
        return error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查表单中的内容",
            "name",
            "名称最多 80 个字符",
        );
    }
    let description = input.description.trim();
    if description.chars().count() > 500 {
        return error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查表单中的内容",
            "description",
            "备注最多 500 个字符",
        );
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    match client
        .execute(
            "UPDATE asns SET name=$2,description=$3,updated_at=now() \
             WHERE id=$1::text::uuid",
            &[&id, &name, &description],
        )
        .await
    {
        Ok(0) => error(StatusCode::NOT_FOUND, "ASN 配置不存在或已删除"),
        Ok(_) => Json(json!({"id": id})).into_response(),
        Err(error) => db_failure(error),
    }
}

async fn delete_asn(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !valid_uuid(&id) {
        return error(StatusCode::BAD_REQUEST, "ASN 配置 ID 无效");
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    match client
        .execute("DELETE FROM asns WHERE id=$1::text::uuid", &[&id])
        .await
    {
        Ok(0) => error(StatusCode::NOT_FOUND, "ASN 配置不存在或已删除"),
        Ok(_) => Json(json!({"ok": true})).into_response(),
        Err(error) => db_failure(error),
    }
}

async fn sync_asn(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !valid_uuid(&id) {
        return error(StatusCode::BAD_REQUEST, "ASN 配置 ID 无效");
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let number = match client
        .query_opt(
            "SELECT asn_number FROM asns WHERE id=$1::text::uuid",
            &[&id],
        )
        .await
    {
        Ok(Some(row)) => row.get::<_, i64>(0),
        Ok(None) => return error(StatusCode::NOT_FOUND, "ASN 配置不存在或已删除"),
        Err(error) => return db_failure(error),
    };
    if !begin_sync(&id) {
        return error(StatusCode::CONFLICT, "该 ASN 正在同步，请稍候");
    }
    let _guard = SyncGuard { id: id.clone() };
    let warning = match refresh_asn(&state, &client, &id, number).await {
        Ok(value) => value,
        Err(message) => Some(format!("同步失败：{message}")),
    };
    Json(json!({"id": id, "warning": warning.unwrap_or_default()})).into_response()
}

pub fn router() -> Router<AppState> {
    Router::new()
        .route("/asns", get(asn_list).post(create_asn))
        .route(
            "/asns/:id",
            get(asn_detail).put(update_asn).delete(delete_asn),
        )
        .route("/asns/:id/sync", post(sync_asn))
        .route("/asns/:id/config", axum::routing::put(update_asn_config))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn normalizes_asn_numbers() {
        assert_eq!(normalize_asn("AS906"), Some(906));
        assert_eq!(normalize_asn(" as0906 "), Some(906));
        assert_eq!(normalize_asn("32519"), Some(32519));
        assert_eq!(normalize_asn("0"), None);
        assert_eq!(normalize_asn("AS"), None);
        assert_eq!(normalize_asn("ASX1"), None);
        assert_eq!(normalize_asn("4294967296"), None);
    }

    #[test]
    fn canonicalizes_ipv4_prefixes() {
        let prefix = parse_v4_prefix("154.17.232.9/24").unwrap();
        assert_eq!(prefix.text, "154.17.232.0/24");
        assert_eq!(prefix.last, u32::from(Ipv4Addr::new(154, 17, 232, 255)));
        assert_eq!(
            normalize_v4_prefix(" 43.133.128.7/19 "),
            Some("43.133.128.0/19".to_string())
        );
        assert!(normalize_v4_prefix("2403:18c0::/32").is_none());
        assert!(normalize_v4_prefix("154.17.232.0/33").is_none());
        assert!(normalize_v4_prefix("not-a-cidr").is_none());
    }

    #[test]
    fn groups_prefixes_into_twelve_blocks() {
        let prefix = parse_v4_prefix("154.17.232.0/24").unwrap();
        assert_eq!(block_for(&prefix), "154.16.0.0/12");
        let narrow = parse_v4_prefix("154.0.0.0/8").unwrap();
        assert_eq!(block_for(&narrow), "154.0.0.0/8");
    }

    #[test]
    fn picks_most_specific_geo_range() {
        let prefix = parse_v4_prefix("154.17.232.0/24").unwrap();
        let locations = vec![
            GeoLocation {
                country: "US".into(),
                city: "Los Angeles".into(),
                resources: vec!["154.17.0.0/16".into()],
                covered_percentage: Some(100.0),
            },
            GeoLocation {
                country: "DE".into(),
                city: "Frankfurt".into(),
                resources: vec!["154.17.232.0/24".into()],
                covered_percentage: Some(100.0),
            },
        ];
        let ranges = geo_ranges(&locations);
        assert_eq!(
            locate(&prefix, &ranges),
            Some(("DE".to_string(), "Frankfurt".to_string()))
        );
    }

    #[test]
    fn counts_unique_addresses_for_overlapping_prefixes() {
        let prefixes: Vec<V4Prefix> = [
            "43.133.0.0/19",
            "43.133.32.0/19",
            "43.133.64.0/19",
            "43.133.96.0/19",
            "43.133.128.0/20",
            "43.133.128.0/19",
            "43.133.144.0/20",
            "43.133.160.0/19",
            "43.133.192.0/19",
            "43.133.224.0/19",
        ]
        .iter()
        .filter_map(|text| parse_v4_prefix(text))
        .collect();
        assert_eq!(prefixes.len(), 10);
        assert_eq!(unique_address_count(&prefixes), 65_536);
    }

    #[test]
    fn splits_43133_test_prefixes_by_region() {
        let locations = vec![
            GeoLocation {
                country: "JP".into(),
                city: String::new(),
                resources: vec![
                    "43.133.0.0/19".into(),
                    "43.133.160.0/19".into(),
                    "43.133.192.0/19".into(),
                ],
                covered_percentage: Some(3.91),
            },
            GeoLocation {
                country: "SG".into(),
                city: String::new(),
                resources: vec!["43.133.32.0/19".into()],
                covered_percentage: Some(16.99),
            },
            GeoLocation {
                country: "KR".into(),
                city: String::new(),
                resources: vec!["43.133.64.0/19".into(), "43.133.224.0/19".into()],
                covered_percentage: Some(3.12),
            },
            GeoLocation {
                country: "TH".into(),
                city: String::new(),
                resources: vec!["43.133.96.0/19".into()],
                covered_percentage: Some(1.56),
            },
            GeoLocation {
                country: "ID".into(),
                city: String::new(),
                resources: vec!["43.133.128.0/19".into()],
                covered_percentage: Some(1.56),
            },
        ];
        let ranges = geo_ranges(&locations);
        for (text, country) in [
            ("43.133.0.0/19", "JP"),
            ("43.133.32.0/19", "SG"),
            ("43.133.64.0/19", "KR"),
            ("43.133.96.0/19", "TH"),
            ("43.133.128.0/20", "ID"),
            ("43.133.128.0/19", "ID"),
            ("43.133.144.0/20", "ID"),
            ("43.133.160.0/19", "JP"),
            ("43.133.192.0/19", "JP"),
            ("43.133.224.0/19", "KR"),
        ] {
            let prefix = parse_v4_prefix(text).unwrap();
            assert_eq!(
                locate(&prefix, &ranges).map(|value| value.0),
                Some(country.to_string()),
                "{text}"
            );
        }
    }
}
