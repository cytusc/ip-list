//! Native Rust control-plane endpoints.
//!
//! The browser never reaches PostgreSQL directly. These handlers own the
//! configuration CRUD, list aggregation and probe reporting; the Go worker is
//! left with mihomo scans and external network execution.

use super::*;
use std::collections::{BTreeSet, HashMap};
use tokio_postgres::error::SqlState;
use tokio_postgres::types::ToSql;

const DEFAULT_PAGE_SIZE: i64 = 50;

pub(crate) fn query_value(uri: &str, name: &str) -> String {
    uri.split('&')
        .filter_map(|part| part.split_once('='))
        .find(|(key, _)| *key == name)
        .map(|(_, value)| url_decode(value))
        .unwrap_or_default()
}

pub(crate) fn page_number(uri: &str) -> Result<i64, Response> {
    let raw = query_value(uri, "page");
    if raw.is_empty() {
        return Ok(1);
    }
    match raw.parse::<i64>() {
        Ok(value) if value >= 1 => Ok(value),
        _ => Err(error(StatusCode::UNPROCESSABLE_ENTITY, "页码必须是正整数")),
    }
}

pub(crate) fn page_offset(page: i64, size: i64) -> i64 {
    (page - 1) * size
}

/// Lists keep a default page size, but the client may ask for any size inside
/// this range instead of being pinned to a single constant.
const MIN_PAGE_SIZE: i64 = 20;
const MAX_PAGE_SIZE: i64 = 200;

fn clamp_page_size(size: i64) -> i64 {
    size.clamp(MIN_PAGE_SIZE, MAX_PAGE_SIZE)
}

pub(crate) fn page_size(uri: &str, fallback: i64) -> Result<i64, Response> {
    let raw = query_value(uri, "size");
    if raw.is_empty() {
        return Ok(clamp_page_size(fallback));
    }
    match raw.parse::<i64>() {
        Ok(value) if value >= 1 => Ok(clamp_page_size(value)),
        _ => Err(error(StatusCode::UNPROCESSABLE_ENTITY, "每页条数必须是正整数")),
    }
}

pub(crate) async fn database(state: &AppState) -> Result<deadpool_postgres::Client, Response> {
    db_client(state).await
}

pub(crate) fn db_failure(err: tokio_postgres::Error) -> Response {
    let detail = match err.as_db_error() {
        Some(db) => format!(
            "{}: {}{}",
            db.code().code(),
            db.message(),
            db.detail().map(|value| format!(" ({value})")).unwrap_or_default()
        ),
        None => err.to_string(),
    };
    crate::log_repeated("database error", &detail);
    if err.code() == Some(&SqlState::UNIQUE_VIOLATION) {
        return error(
            StatusCode::CONFLICT,
            "配置已存在，请检查节点名称、地址端口或重复 CIDR 网段",
        );
    }
    if err.code() == Some(&SqlState::FOREIGN_KEY_VIOLATION) {
        return error(StatusCode::CONFLICT, "关联配置已变更，请刷新后重试");
    }
    error(StatusCode::SERVICE_UNAVAILABLE, "数据库暂时不可用，请稍后重试")
}

async fn count(client: &tokio_postgres::Client, sql: &str, params: &[&(dyn ToSql + Sync)]) -> Result<i64, Response> {
    client
        .query_one(sql, params)
        .await
        .map(|row| row.get::<_, i64>(0))
        .map_err(db_failure)
}

pub(crate) async fn json_rows(client: &tokio_postgres::Client, sql: &str, params: &[&(dyn ToSql + Sync)]) -> Result<Value, Response> {
    let text: String = client
        .query_one(sql, params)
        .await
        .map(|row| row.get(0))
        .map_err(db_failure)?;
    serde_json::from_str(&text)
        .map_err(|_| error(StatusCode::SERVICE_UNAVAILABLE, "数据库返回内容无法解析"))
}

pub(crate) fn page_headers<R: IntoResponse>(response: R, total: i64, page: i64, size: i64) -> Response {
    let mut response = response.into_response();
    let headers = response.headers_mut();
    headers.insert("x-total-count", HeaderValue::from_str(&total.to_string()).unwrap());
    headers.insert("x-page", HeaderValue::from_str(&page.to_string()).unwrap());
    headers.insert("x-page-size", HeaderValue::from_str(&size.to_string()).unwrap());
    headers.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    response
}

pub(crate) fn page_object(items: Value, total: i64, page: i64, size: i64) -> Value {
    json!({
        "items": items,
        "total": total,
        "page": page,
        "pageSize": size,
    })
}

pub(crate) fn normalized_page(page: i64, total: i64, size: i64) -> i64 {
    page.min(((total + size - 1) / size).max(1))
}

pub(crate) struct Page {
    pub(crate) page: i64,
    pub(crate) size: i64,
    pub(crate) offset: i64,
    pub(crate) total: i64,
}

pub(crate) async fn load_page(
    client: &tokio_postgres::Client,
    uri: &str,
    count_sql: &str,
    params: &[&(dyn ToSql + Sync)],
    size: i64,
) -> Result<Page, Response> {
    let requested = page_number(uri)?;
    let size = page_size(uri, size)?;
    let total = count(client, count_sql, params).await?;
    let page = normalized_page(requested, total, size);
    Ok(Page {
        page,
        size,
        offset: page_offset(page, size),
        total,
    })
}

fn ids_param(uri: &str) -> String {
    query_value(uri, "ids")
}

fn connectivity_filter(uri: &str) -> bool {
    query_value(uri, "connectivity") == "grpc"
}

// ---------------------------------------------------------------------------
// Nodes and networks
// ---------------------------------------------------------------------------

struct ConfigList {
    items: Value,
    total: i64,
    all_total: i64,
    enabled_count: i64,
    page: i64,
    size: i64,
}

async fn node_configs(client: &tokio_postgres::Client, uri: &str) -> Result<ConfigList, Response> {
    let search = query_value(uri, "search");
    let status = query_value(uri, "status");
    let ids = ids_param(uri);
    let grpc = connectivity_filter(uri);
    let mut where_sql = String::from(
        " FROM nodes n WHERE ($1='' OR position(lower($1) in lower(n.name||' '||n.address||' '||n.description))>0) \
         AND ($2='' OR $2='all' OR ($2='enabled' AND n.enabled) OR ($2='disabled' AND NOT n.enabled)) \
         AND ($3='' OR n.id::text=ANY(string_to_array($3,',')))",
    );
    if grpc {
        where_sql.push_str(
            " AND n.enabled AND n.share_uri ~ '^(vless|trojan)://[^?]+[?]([^#]*&)?type=grpc(&|#|$)'",
        );
    }
    let count_sql = format!("SELECT count(*){where_sql}");
    let p = load_page(
        client,
        uri,
        &count_sql,
        &[&search, &status, &ids],
        DEFAULT_PAGE_SIZE,
    )
    .await?;
    let data_sql = format!(
        "SELECT COALESCE(json_agg(t),'[]'::json)::text FROM (SELECT n.*{where_sql} \
         ORDER BY n.created_at DESC,n.id DESC LIMIT $4 OFFSET $5) t"
    );
    let items = json_rows(
        client,
        &data_sql,
        &[&search, &status, &ids, &p.size, &p.offset],
    )
    .await?;
    let totals: (i64, i64) = client
        .query_one(
            "SELECT count(*),count(*) FILTER(WHERE enabled) FROM nodes",
            &[],
        )
        .await
        .map(|row| (row.get(0), row.get(1)))
        .map_err(db_failure)?;
    Ok(ConfigList {
        items,
        total: p.total,
        all_total: totals.0,
        enabled_count: totals.1,
        page: p.page,
        size: p.size,
    })
}

async fn list_nodes_response(state: &AppState, uri: &str) -> Response {
    let client = match database(state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    match node_configs(&client, uri).await {
        Ok(list) => page_headers(Json(list.items), list.total, list.page, list.size),
        Err(response) => response,
    }
}

async fn node_list(
    State(state): State<AppState>,
    OriginalUri(uri): OriginalUri,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    list_nodes_response(&state, uri.query().unwrap_or("")).await
}

#[derive(Deserialize)]
struct ConfigInput {
    #[serde(default)]
    name: String,
    #[serde(default)]
    address: String,
    #[serde(default)]
    port: i64,
    #[serde(default)]
    enabled: bool,
    #[serde(default)]
    description: String,
    #[serde(default)]
    share_uri: String,
    #[serde(default)]
    cidr: String,
    #[serde(default)]
    asn: String,
    #[serde(default)]
    provider: String,
}

fn validate_node(input: &ConfigInput) -> Option<Response> {
    if input.name.trim().is_empty() || input.name.chars().count() > 80 {
        return Some(error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查表单中的内容",
            "name",
            "名称长度需为 1–80 个字符",
        ));
    }
    if input.address.trim().is_empty()
        || input.address.len() > 253
        || input.address.contains(' ')
        || input.address.contains(':')
    {
        return Some(error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查表单中的内容",
            "address",
            "地址格式无效",
        ));
    }
    if !(1..=65535).contains(&input.port) {
        return Some(error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查表单中的内容",
            "port",
            "端口需为 1–65535",
        ));
    }
    if input.description.chars().count() > 500 || input.share_uri.len() > 8192 {
        return Some(error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查表单中的内容",
            "description",
            "描述或分享链接过长",
        ));
    }
    None
}

fn validate_network(input: &ConfigInput) -> Option<Response> {
    if input.name.trim().is_empty() || input.name.chars().count() > 80 {
        return Some(error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查表单中的内容",
            "name",
            "名称长度需为 1–80 个字符",
        ));
    }
    if crate::asn::normalize_v4_prefix(input.cidr.trim()).is_none() {
        return Some(error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查表单中的内容",
            "cidr",
            "网段格式无效",
        ));
    }
    if input.description.chars().count() > 500
        || input.asn.chars().count() > 255
        || input.provider.chars().count() > 100
    {
        return Some(error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查表单中的内容",
            "description",
            "描述、ASN 或服务商过长",
        ));
    }
    None
}

async fn save_node(State(state): State<AppState>, headers: HeaderMap, body: Bytes) -> Response {
    save_config(state, headers, body, "nodes", None).await
}

async fn update_node(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    save_config(state, headers, body, "nodes", Some(id)).await
}

async fn save_config(
    state: AppState,
    headers: HeaderMap,
    body: Bytes,
    kind: &str,
    id: Option<String>,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if let Some(id) = &id {
        if !valid_uuid(id) {
            return error(StatusCode::BAD_REQUEST, "配置 ID 无效");
        }
    }
    let input: ConfigInput = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::BAD_REQUEST, "请求格式错误，请检查字段类型和内容"),
    };
    let validation = if kind == "nodes" {
        validate_node(&input)
    } else {
        validate_network(&input)
    };
    if let Some(response) = validation {
        return response;
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let saved: Result<String, Response> = if kind == "nodes" {
        if let Some(id) = &id {
            match client
                .query_opt(
                    "UPDATE nodes SET name=$1,address=$2,port=$3,enabled=$4,description=$5,share_uri=$6,updated_at=now() WHERE id=$7::text::uuid RETURNING id::text",
                    &[
                        &input.name.trim(),
                        &input.address.trim(),
                        &(input.port as i32),
                        &input.enabled,
                        &input.description,
                        &input.share_uri,
                        &id,
                    ],
                )
                .await
            {
                Ok(Some(row)) => Ok(row.get(0)),
                Ok(None) => Err(error(StatusCode::NOT_FOUND, "配置已被删除，请刷新列表")),
                Err(err) => Err(db_failure(err)),
            }
        } else {
            client
                .query_one(
                    "INSERT INTO nodes(name,address,port,enabled,description,share_uri) VALUES($1,$2,$3,$4,$5,$6) RETURNING id::text",
                    &[
                        &input.name.trim(),
                        &input.address.trim(),
                        &(input.port as i32),
                        &input.enabled,
                        &input.description,
                        &input.share_uri,
                    ],
                )
                .await
                .map(|row| row.get(0))
                .map_err(db_failure)
        }
    } else {
        if let Some(id) = &id {
            match client
                .query_opt(
                    "UPDATE networks SET name=$1,cidr=$2::text::cidr,enabled=$3,description=$4,asn=$5,provider=$6,updated_at=now() WHERE id=$7::text::uuid RETURNING id::text",
                    &[
                        &input.name.trim(),
                        &input.cidr.trim(),
                        &input.enabled,
                        &input.description,
                        &input.asn,
                        &input.provider,
                        &id,
                    ],
                )
                .await
            {
                Ok(Some(row)) => Ok(row.get(0)),
                Ok(None) => Err(error(StatusCode::NOT_FOUND, "配置已被删除，请刷新列表")),
                Err(err) => Err(db_failure(err)),
            }
        } else {
            client
                .query_one(
                    "INSERT INTO networks(name,cidr,enabled,description,asn,provider,registry_country,registry_holder) VALUES($1,$2::text::cidr,$3,$4,$5,$6,'','') RETURNING id::text",
                    &[
                        &input.name.trim(),
                        &input.cidr.trim(),
                        &input.enabled,
                        &input.description,
                        &input.asn,
                        &input.provider,
                    ],
                )
                .await
                .map(|row| row.get(0))
                .map_err(db_failure)
        }
    };
    match saved {
        Ok(saved_id) => {
            let status = if id.is_some() {
                StatusCode::OK
            } else {
                StatusCode::CREATED
            };
            (status, Json(json!({"id": saved_id, "warning": ""}))).into_response()
        }
        Err(response) => response,
    }
}

async fn delete_node(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
) -> Response {
    delete_config(state, headers, "nodes", id).await
}

async fn delete_config(state: AppState, headers: HeaderMap, kind: &str, id: String) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !valid_uuid(&id) {
        return error(StatusCode::BAD_REQUEST, "配置 ID 无效");
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let sql = format!("DELETE FROM {kind} WHERE id=$1::text::uuid");
    match client.execute(&sql, &[&id]).await {
        Ok(0) => error(StatusCode::NOT_FOUND, "配置已被删除，请刷新列表"),
        Ok(_) => Json(json!({"ok": true})).into_response(),
        Err(err) => db_failure(err),
    }
}

// ---------------------------------------------------------------------------
// Blacklist
// ---------------------------------------------------------------------------

async fn blacklist_list(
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
    blacklist_response(&client, uri.query().unwrap_or(""), false).await
}

async fn blacklist_response(client: &tokio_postgres::Client, uri: &str, paged: bool) -> Response {
    let search = query_value(uri, "search");
    let where_sql = " FROM ip_blacklist WHERE ($1='' OR position($1 in host(ip))>0)";
    let p = match load_page(
        client,
        uri,
        &format!("SELECT count(*){where_sql}"),
        &[&search],
        DEFAULT_PAGE_SIZE,
    )
    .await
    {
        Ok(value) => value,
        Err(response) => return response,
    };
    let data_sql = format!(
        "SELECT COALESCE(json_agg(t),'[]'::json)::text FROM (SELECT host(ip) AS ip,created_at{where_sql} ORDER BY ip LIMIT $2 OFFSET $3) t"
    );
    match json_rows(client, &data_sql, &[&search, &p.size, &p.offset]).await {
        Ok(items) => {
            let body = if paged {
                page_object(items, p.total, p.page, p.size)
            } else {
                items
            };
            page_headers(Json(body), p.total, p.page, p.size)
        }
        Err(response) => response,
    }
}

// ---------------------------------------------------------------------------
// CF targets and shared pool
// ---------------------------------------------------------------------------

const CF_STATS: &str = "(SELECT count(*) FROM cf_results r WHERE r.target_id=t.id AND r.available) AS available_count,\
 (SELECT count(*) FROM cf_ip_pool WHERE available) AS shared_count,\
 COALESCE((SELECT round(100.0*success/NULLIF(total,0),2) FROM cf_target_rounds k WHERE k.target_id=t.id ORDER BY finished_at DESC LIMIT 1),\
 (SELECT round(100.0*count(*) FILTER (WHERE r.available)/NULLIF(count(*),0),2) FROM cf_results r WHERE r.target_id=t.id)) AS availability,\
 COALESCE((SELECT round(100.0*sum(success)/NULLIF(sum(total),0),2) FROM cf_target_rounds k WHERE k.target_id=t.id),\
 (SELECT round(100.0*count(*) FILTER (WHERE r.available)/NULLIF(count(*),0),2) FROM cf_results r WHERE r.target_id=t.id)) AS overall,\
 (SELECT count(*) FROM cf_target_rounds k WHERE k.target_id=t.id) AS rounds,\
 COALESCE((SELECT sum(total) FROM cf_target_rounds k WHERE k.target_id=t.id),\
 (SELECT count(*) FROM cf_results r WHERE r.target_id=t.id)) AS checked_total,\
 COALESCE((SELECT sum(success) FROM cf_target_rounds k WHERE k.target_id=t.id),\
 (SELECT count(*) FROM cf_results r WHERE r.target_id=t.id AND r.available)) AS checked_success";

async fn cf_targets_response(client: &tokio_postgres::Client, uri: &str, paged: bool) -> Response {
    let search = query_value(uri, "search");
    let where_sql = " FROM cf_targets t WHERE ($1='' OR position(lower($1) in lower(t.name||' '||t.url))>0)";
    let p = match load_page(
        client,
        uri,
        &format!("SELECT count(*){where_sql}"),
        &[&search],
        DEFAULT_PAGE_SIZE,
    )
    .await
    {
        Ok(value) => value,
        Err(response) => return response,
    };
    let data_sql = format!(
        "WITH selected AS MATERIALIZED (SELECT t.*{where_sql} ORDER BY t.created_at DESC,t.id DESC LIMIT $2 OFFSET $3)\
         SELECT COALESCE(json_agg(t),'[]'::json)::text FROM (SELECT t.*,{CF_STATS} FROM selected t ORDER BY t.created_at DESC,t.id DESC) t"
    );
    match json_rows(client, &data_sql, &[&search, &p.size, &p.offset]).await {
        Ok(items) => {
            let body = if paged {
                page_object(items, p.total, p.page, p.size)
            } else {
                items
            };
            page_headers(Json(body), p.total, p.page, p.size)
        }
        Err(response) => response,
    }
}

async fn cf_target_list(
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
    cf_targets_response(&client, uri.query().unwrap_or(""), false).await
}

async fn cf_pool_response(client: &tokio_postgres::Client, uri: &str, paged: bool) -> Response {
    let search = query_value(uri, "search");
    let where_sql = " FROM cf_ip_pool s WHERE family(s.ip)=4 AND s.available AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip) AND ($1='' OR position($1 in host(s.ip))>0)";
    let p = match load_page(
        client,
        uri,
        &format!("SELECT count(*){where_sql}"),
        &[&search],
        20,
    )
    .await
    {
        Ok(value) => value,
        Err(response) => return response,
    };
    let data_sql = format!(
        "WITH selected AS MATERIALIZED (SELECT s.ip,s.http_status,s.checked_at{where_sql} ORDER BY s.ip LIMIT $2 OFFSET $3)\
         SELECT COALESCE(json_agg(r),'[]'::json)::text FROM (SELECT host(s.ip) AS ip,s.http_status,s.checked_at,\
         COALESCE(info.asn,'') AS asn,COALESCE(info.provider,'') AS provider FROM selected s \
         LEFT JOIN LATERAL (SELECT w.asn,w.provider FROM networks w WHERE w.enabled AND s.ip <<= w.cidr AND (w.asn<>'' OR w.provider<>'') ORDER BY masklen(w.cidr) DESC,w.updated_at DESC,w.id LIMIT 1) info ON true ORDER BY s.ip) r"
    );
    match json_rows(client, &data_sql, &[&search, &p.size, &p.offset]).await {
        Ok(items) => {
            let body = if paged {
                page_object(items, p.total, p.page, p.size)
            } else {
                items
            };
            page_headers(Json(body), p.total, p.page, p.size)
        }
        Err(response) => response,
    }
}

async fn cf_pool_list(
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
    cf_pool_response(&client, uri.query().unwrap_or(""), false).await
}

async fn create_cf_target(
    State(state): State<AppState>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    let input: Value = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::BAD_REQUEST, "请求格式错误，请检查字段类型和内容"),
    };
    let name = input.get("name").and_then(Value::as_str).unwrap_or("").trim();
    let raw_url = input.get("url").and_then(Value::as_str).unwrap_or("").trim();
    if name.is_empty()
        || name.chars().count() > 100
        || raw_url.len() > 2048
        || !raw_url.starts_with("https://")
        || raw_url.contains('@')
        || raw_url.contains('#')
        || raw_url.split("://").nth(1).unwrap_or("").is_empty()
    {
        return error(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请输入名称及有效的 HTTPS 网址（不含账号或片段）",
        );
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    match client
        .query_opt(
            "INSERT INTO cf_targets(name,url) VALUES($1,$2) ON CONFLICT(url) DO NOTHING RETURNING id::text",
            &[&name, &raw_url],
        )
        .await
    {
        Ok(Some(row)) => {
            let id: String = row.get(0);
            (StatusCode::CREATED, Json(json!({"id": id}))).into_response()
        }
        Ok(None) => error(StatusCode::CONFLICT, "目标地址已存在，请返回列表查看"),
        Err(err) => db_failure(err),
    }
}

async fn delete_cf_target(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !valid_uuid(&id) {
        return error(StatusCode::NOT_FOUND, "目标地址不存在");
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    match client
        .execute("DELETE FROM cf_targets WHERE id=$1::text::uuid", &[&id])
        .await
    {
        Ok(0) => error(StatusCode::NOT_FOUND, "目标地址不存在"),
        Ok(_) => Json(json!({"ok": true})).into_response(),
        Err(err) => db_failure(err),
    }
}

async fn get_cf_target(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    OriginalUri(uri): OriginalUri,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !valid_uuid(&id) {
        return error(StatusCode::NOT_FOUND, "目标地址不存在");
    }
    let search = query_value(uri.query().unwrap_or(""), "search");
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let target_sql = format!(
        "SELECT COALESCE(row_to_json(t)::text,'null') FROM (SELECT t.*,{CF_STATS} FROM cf_targets t WHERE id=$1::text::uuid) t"
    );
    let target_text: String = match client.query_one(&target_sql, &[&id]).await {
        Ok(row) => row.get(0),
        Err(err) => return db_failure(err),
    };
    let target: Value = match serde_json::from_str(&target_text) {
        Ok(Value::Null) => return error(StatusCode::NOT_FOUND, "目标地址不存在"),
        Ok(value) => value,
        Err(_) => return error(StatusCode::SERVICE_UNAVAILABLE, "数据库暂时不可用，请稍后重试"),
    };
    let page = match page_number(uri.query().unwrap_or("")) {
        Ok(value) => value,
        Err(response) => return response,
    };
    let count_sql = "SELECT count(*) FROM cf_results WHERE target_id=$1::text::uuid AND available AND ($2='' OR position($2 in host(ip))>0)";
    let total = match count(&client, count_sql, &[&id, &search]).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let page = normalized_page(page, total, 20);
    let items_sql = "WITH selected AS MATERIALIZED (SELECT ip,http_status,checked_at FROM cf_results WHERE target_id=$1::text::uuid AND available AND ($2='' OR position($2 in host(ip))>0) ORDER BY ip LIMIT $3 OFFSET $4)\
         SELECT COALESCE(json_agg(r),'[]'::json)::text FROM (SELECT host(s.ip) AS ip,s.http_status,s.checked_at,COALESCE(info.asn,'') AS asn,COALESCE(info.provider,'') AS provider FROM selected s LEFT JOIN LATERAL (SELECT w.asn,w.provider FROM networks w WHERE w.enabled AND s.ip <<= w.cidr AND (w.asn<>'' OR w.provider<>'') ORDER BY masklen(w.cidr) DESC,w.updated_at DESC,w.id LIMIT 1) info ON true ORDER BY s.ip) r";
    let items = match json_rows(&client, items_sql, &[&id, &search, &20i64, &page_offset(page, 20)]).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let history_sql = "SELECT COALESCE(json_agg(k),'[]'::json)::text FROM (SELECT finished_at,total,success,status FROM cf_target_rounds WHERE target_id=$1::text::uuid ORDER BY finished_at DESC LIMIT 12) k";
    let history = match json_rows(&client, history_sql, &[&id]).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    page_headers(
        Json(json!({"target": target, "items": items, "history": history})),
        total,
        page,
        20,
    )
}

// ---------------------------------------------------------------------------
// Latency probes
// ---------------------------------------------------------------------------

const PROBE_ONLINE: &str = "COALESCE(enabled AND last_seen>now()-make_interval(secs=>CASE WHEN heartbeat_at IS NOT NULL THEN 90 ELSE GREATEST(90,interval_seconds*3) END),false)";
const PROBE_TARGET_POOL: &str = "SELECT ip FROM shared_node_ip_pool WHERE available AND family(ip)=4 UNION SELECT ip FROM available_node_ip_pool WHERE family(ip)=4 UNION SELECT ip FROM cf_ip_pool WHERE available AND family(ip)=4";
// 目标池大小取自 list_counters 的 probe_targets 计数（worker 每分钟刷新）。直接对
// available_node_ip_pool 求 count 要走 40 万行的 node_ip_pool 视图，实测 295ms/次，
// 而这个表达式在每次可用 IP 列表请求里都会求值。
const PROBE_TARGET_COUNT: &str = "(SELECT COALESCE((SELECT value FROM list_counters WHERE name='probe_targets'),0))";
const PROBE_WINDOW: &str = "(interval_seconds + CEIL(GREATEST((SELECT COALESCE((SELECT value FROM list_counters WHERE name='probe_targets'),0)),1)::numeric / concurrency)::integer * (CEIL(timeout_ms::numeric/1000)::integer+2) + 30)";

async fn latency_probes_response(client: &tokio_postgres::Client, uri: &str, paged: bool) -> Response {
    let id = query_value(uri, "id");
    let ids = query_value(uri, "ids");
    let search = query_value(uri, "search").trim().to_string();
    let filter = " WHERE ($1='' OR id::text=$1) AND ($2='' OR id::text=ANY(string_to_array($2,','))) AND ($3='' OR name ILIKE '%'||$3||'%')";
    let p = match load_page(
        client,
        uri,
        &format!("SELECT count(*) FROM latency_probes{filter}"),
        &[&id, &ids, &search],
        DEFAULT_PAGE_SIZE,
    )
    .await
    {
        Ok(value) => value,
        Err(response) => return response,
    };
    let sql = format!(
        "SELECT COALESCE(json_agg(t),'[]'::json)::text FROM (SELECT id::text,name,region,mode,tcp_port,interval_seconds,timeout_ms,concurrency,interface_name,enabled,last_seen,created_at,{PROBE_ONLINE} AS online,{PROBE_WINDOW} AS sample_window_seconds FROM latency_probes{filter} ORDER BY created_at DESC,id DESC LIMIT $4 OFFSET $5) t"
    );
    match json_rows(client, &sql, &[&id, &ids, &search, &p.size, &p.offset]).await {
        Ok(items) => {
            let body = if paged {
                page_object(items, p.total, p.page, p.size)
            } else {
                items
            };
            page_headers(Json(body), p.total, p.page, p.size)
        }
        Err(response) => response,
    }
}

async fn latency_probe_list(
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
    latency_probes_response(&client, uri.query().unwrap_or(""), false).await
}

// ---------------------------------------------------------------------------
// Shared list payload for the browser
// ---------------------------------------------------------------------------

async fn cf_detail_payload(state: &AppState, uri: &str) -> Response {
    let id = query_value(uri, "id");
    if !valid_uuid(&id) {
        return error(StatusCode::NOT_FOUND, "目标地址不存在");
    }
    let client = match database(state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let target_sql = format!(
        "SELECT COALESCE(row_to_json(t)::text,'null') FROM (SELECT t.*,{CF_STATS} FROM cf_targets t WHERE id=$1::text::uuid) t"
    );
    let target_text: String = match client.query_one(&target_sql, &[&id]).await {
        Ok(row) => row.get(0),
        Err(err) => return db_failure(err),
    };
    let target: Value = match serde_json::from_str(&target_text) {
        Ok(Value::Null) => return error(StatusCode::NOT_FOUND, "目标地址不存在"),
        Ok(value) => value,
        Err(_) => return error(StatusCode::SERVICE_UNAVAILABLE, "数据库暂时不可用，请稍后重试"),
    };
    let search = query_value(uri, "search");
    let requested = match page_number(uri) {
        Ok(value) => value,
        Err(response) => return response,
    };
    let count_sql = "SELECT count(*) FROM cf_results WHERE target_id=$1::text::uuid AND available AND ($2='' OR position($2 in host(ip))>0)";
    let total = match count(&client, count_sql, &[&id, &search]).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let page = normalized_page(requested, total, 20);
    let items_sql = "WITH selected AS MATERIALIZED (SELECT ip,http_status,checked_at FROM cf_results WHERE target_id=$1::text::uuid AND available AND ($2='' OR position($2 in host(ip))>0) ORDER BY ip LIMIT $3 OFFSET $4)\
         SELECT COALESCE(json_agg(r),'[]'::json)::text FROM (SELECT host(s.ip) AS ip,s.http_status,s.checked_at,COALESCE(info.asn,'') AS asn,COALESCE(info.provider,'') AS provider FROM selected s LEFT JOIN LATERAL (SELECT w.asn,w.provider FROM networks w WHERE w.enabled AND s.ip <<= w.cidr AND (w.asn<>'' OR w.provider<>'') ORDER BY masklen(w.cidr) DESC,w.updated_at DESC,w.id LIMIT 1) info ON true ORDER BY s.ip) r";
    let items = match json_rows(&client, items_sql, &[&id, &search, &20i64, &page_offset(page, 20)]).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let history_sql = "SELECT COALESCE(json_agg(k),'[]'::json)::text FROM (SELECT finished_at,total,success,status FROM cf_target_rounds WHERE target_id=$1::text::uuid ORDER BY finished_at DESC LIMIT 12) k";
    let history = match json_rows(&client, history_sql, &[&id]).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    page_headers(
        Json(json!({"target": target, "items": items, "history": history})),
        total,
        page,
        20,
    )
}

async fn scan_detail_payload(
    client: &tokio_postgres::Client,
    id: i64,
    uri: &str,
) -> Result<Response, Response> {
    let filter = query_value(uri, "filter");
    if !matches!(filter.as_str(), "" | "all" | "success" | "failed") {
        return Err(error(StatusCode::UNPROCESSABLE_ENTITY, "结果筛选无效"));
    }
    let sql = "SELECT COALESCE(row_to_json(t)::text,'null') FROM (SELECT id::text,job_id,round,protocol,node_name,scope,url,cidrs,input,started_at,finished_at,total,completed,success,status,error,updated_at,false AS live FROM node_scan_rounds WHERE id=$1) t";
    let record = json_rows(client, sql, &[&id]).await?;
    if record.is_null() {
        return Err(error(StatusCode::NOT_FOUND, "检测记录不存在或已被清理"));
    }
    let source = "FROM node_scan_rounds r CROSS JOIN LATERAL jsonb_array_elements(r.results) WITH ORDINALITY e(value,ord) WHERE r.id=$1 AND ($2='' OR $2='all' OR e.value->>'status'=$2)";
    let page = load_page(
        client, uri, &format!("SELECT count(*) {source}"), &[&id, &filter], DEFAULT_PAGE_SIZE,
    ).await?;
    let sql = format!("SELECT COALESCE(jsonb_agg(value),'[]'::jsonb)::text FROM (SELECT e.value {source} ORDER BY (value->>'status'='success') DESC,(value->>'delay_ms')::integer,value->>'ip',ord LIMIT $3 OFFSET $4) selected");
    let items = json_rows(client, &sql, &[&id, &filter, &page.size, &page.offset]).await?;
    let mut body = page_object(items, page.total, page.page, page.size);
    body["record"] = record;
    Ok(Json(body).into_response())
}

async fn asn_scan_ranges(client: &tokio_postgres::Client, uri: &str) -> Result<Response, Response> {
    let search = query_value(uri, "search");
    let ids = ids_param(uri);
    let ranges = "FROM asn_region_scan_chunks c JOIN asns a ON a.id=c.asn_id \
        WHERE c.country=ANY(a.region_countries) \
        AND EXISTS(SELECT 1 FROM asn_prefixes p WHERE p.asn_id=c.asn_id AND p.country=c.country AND p.prefix >>= c.cidr) \
        AND ($1='' OR position(lower($1) in lower(c.cidr::text||' AS'||a.asn_number||' '||c.country||' '||a.name||' '||a.holder))>0) \
        AND ($2='' OR c.cidr::text=ANY(string_to_array($2,',')))";
    let count_sql = format!("SELECT count(DISTINCT c.cidr) {ranges}");
    let page = load_page(client, uri, &count_sql, &[&search, &ids], DEFAULT_PAGE_SIZE).await?;
    let data_sql = format!("SELECT COALESCE(json_agg(t),'[]'::json)::text FROM (\
        SELECT DISTINCT ON(c.cidr) c.cidr::text AS id,c.cidr::text AS cidr,\
        c.country||' · AS'||a.asn_number AS name,'AS'||a.asn_number AS asn,a.holder AS provider,true AS enabled \
        {ranges} ORDER BY c.cidr,a.asn_number LIMIT $3 OFFSET $4) t");
    let items = json_rows(client, &data_sql, &[&search, &ids, &page.size, &page.offset]).await?;
    Ok(Json(page_object(items, page.total, page.page, page.size)).into_response())
}

pub async fn list_payload(state: &AppState, kind: &str, uri: &str) -> Option<Response> {
    let started = std::time::Instant::now();
    let response = list_payload_inner(state, kind, uri).await;
    // The Go worker logs slow SQL; the control plane had no equivalent, so a
    // slow list was invisible in the journal.
    if started.elapsed() > std::time::Duration::from_millis(500) {
        crate::log_repeated(
            "slow list query",
            &format!("kind={kind} elapsed={}ms query={uri}", started.elapsed().as_millis()),
        );
    }
    response
}

async fn list_payload_inner(state: &AppState, kind: &str, uri: &str) -> Option<Response> {
    let client = match database(state).await {
        Ok(value) => value,
        Err(response) => return Some(response),
    };
    match kind {
        "nodes" => match node_configs(&client, uri).await {
            Ok(list) => Some(page_headers(
                Json({
                    let mut object = page_object(list.items, list.total, list.page, list.size);
                    if let Value::Object(map) = &mut object {
                        map.insert("allTotal".into(), json!(list.all_total));
                        map.insert("enabledCount".into(), json!(list.enabled_count));
                    }
                    object
                }),
                list.total,
                list.page,
                list.size,
            )),
            Err(response) => Some(response),
        },
        "asn-scan-ranges" => Some(match asn_scan_ranges(&client, uri).await {
            Ok(response) | Err(response) => response,
        }),
        "blacklist" => Some(blacklist_response(&client, uri, true).await),
        "cf-targets" => Some(cf_targets_response(&client, uri, true).await),
        "cf-pool" => Some(cf_pool_response(&client, uri, true).await),
        "latency-probes" => Some(latency_probes_response(&client, uri, true).await),
        "certificate-issues" => match certificate_issues_data(&client, uri).await {
            Ok((items, total, page, size)) => Some(Json(page_object(items, total, page, size)).into_response()),
            Err(response) => Some(response),
        },
        "available-ips" => match available_ip_data(&client, uri).await {
            Ok((items, total, page, size, meta)) => {
                let mut object = page_object(items, total, page, size);
                if let (Value::Object(map), Value::Object(extra)) = (&mut object, meta) {
                    for (key, value) in extra {
                        map.insert(key, value);
                    }
                }
                Some(Json(object).into_response())
            }
            Err(response) => Some(response),
        },
        "dns-records" | "dns-candidates" | "dns-history" => {
            let kind = kind.trim_start_matches("dns-");
            Some(match dns_items_data(&client, kind, uri).await {
                Ok((items, total, page, size)) => Json(page_object(items, total, page, size)).into_response(),
                Err(response) => response,
            })
        }
        "cf-detail" => Some(cf_detail_payload(state, uri).await),
        "scan-detail" => Some(match query_value(uri, "id").parse::<i64>() {
            Ok(id) => match scan_detail_payload(&client, id, uri).await {
                Ok(response) | Err(response) => response,
            },
            Err(_) => error(StatusCode::NOT_FOUND, "检测记录不存在或已被清理"),
        }),
        "asns" => Some(crate::asn::asn_list_payload(&client, uri).await),
        "asn-prefixes" => Some(match crate::asn::asn_prefix_page(&client, uri).await {
            Ok(response) | Err(response) => response,
        }),
        _ => None,
    }
}

// ---------------------------------------------------------------------------
// Latency probe CRUD, deployment credentials and agent reporting
// ---------------------------------------------------------------------------

use aes_gcm::aead::{Aead, KeyInit};
use aes_gcm::{Aes256Gcm, Nonce};
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use sha2::{Digest, Sha256};

struct ProbeInput {
    region: String,
    name: String,
    mode: String,
    tcp_port: i64,
    interval_seconds: i64,
    timeout_ms: i64,
    concurrency: i64,
    interface_name: String,
    enabled: bool,
}

fn probe_input(value: &Value) -> ProbeInput {
    let mode = value
        .get("mode")
        .and_then(Value::as_str)
        .filter(|v| !v.is_empty())
        .unwrap_or("icmp")
        .to_string();
    let mut tcp_port = value.get("tcp_port").and_then(Value::as_i64).unwrap_or(0);
    if tcp_port == 0 {
        tcp_port = 443;
    }
    ProbeInput {
        region: value.get("region").and_then(Value::as_str).unwrap_or("").trim().to_lowercase(),
        name: value
            .get("name")
            .and_then(Value::as_str)
            .unwrap_or("")
            .trim()
            .to_string(),
        mode,
        tcp_port,
        interval_seconds: value.get("interval_seconds").and_then(Value::as_i64).unwrap_or(20),
        timeout_ms: value.get("timeout_ms").and_then(Value::as_i64).unwrap_or(1000),
        concurrency: value.get("concurrency").and_then(Value::as_i64).unwrap_or(64),
        interface_name: value
            .get("interface_name")
            .and_then(Value::as_str)
            .unwrap_or("")
            .trim()
            .to_string(),
        enabled: value.get("enabled").and_then(Value::as_bool).unwrap_or(true),
    }
}

fn validate_probe(input: &ProbeInput, create: bool) -> Option<Response> {
    if input.region.chars().count() > 80 {
        return Some(error_fields(StatusCode::UNPROCESSABLE_ENTITY, "请检查探针配置", "region", "地区长度不能超过 80 个字符"));
    }
    if input.name.is_empty() || input.name.chars().count() > 80 {
        return Some(error_fields(
            StatusCode::UNPROCESSABLE_ENTITY,
            "请检查探针配置",
            "name",
            "名称长度需为 1–80 个字符",
        ));
    }
    if input.mode != "icmp" && input.mode != "tcp" {
        return Some(error_fields(StatusCode::UNPROCESSABLE_ENTITY, "请检查探针配置", "mode", "检测模式需为 ICMP 或 TCP"));
    }
    if !(1..=65535).contains(&input.tcp_port) {
        return Some(error_fields(StatusCode::UNPROCESSABLE_ENTITY, "请检查探针配置", "tcp_port", "TCP 端口需为 1–65535"));
    }
    if !(15..=86400).contains(&input.interval_seconds) {
        return Some(error_fields(StatusCode::UNPROCESSABLE_ENTITY, "请检查探针配置", "interval_seconds", "检测间隔需为 15–86400 秒"));
    }
    if !(250..=10000).contains(&input.timeout_ms) {
        return Some(error_fields(StatusCode::UNPROCESSABLE_ENTITY, "请检查探针配置", "timeout_ms", "超时需为 250–10000 毫秒"));
    }
    if !(1..=512).contains(&input.concurrency) {
        return Some(error_fields(StatusCode::UNPROCESSABLE_ENTITY, "请检查探针配置", "concurrency", "并发数需为 1–512"));
    }
    if input.interface_name.chars().count() > 100 {
        return Some(error_fields(StatusCode::UNPROCESSABLE_ENTITY, "请检查探针配置", "interface_name", "网卡名称不能超过 100 个字符"));
    }
    if create && !input.enabled {
        // create forces enabled in the SQL below
    }
    None
}

fn probe_cipher() -> Result<Aes256Gcm, String> {
    let raw = std::env::var("PROBE_CREDENTIAL_KEY")
        .map_err(|_| "请配置固定的 PROBE_CREDENTIAL_KEY（32 字节 base64），用于加密保存探针密钥".to_string())?;
    let key = BASE64
        .decode(raw)
        .map_err(|_| "PROBE_CREDENTIAL_KEY 必须是 32 字节 base64".to_string())?;
    if key.len() != 32 {
        return Err("PROBE_CREDENTIAL_KEY 必须是 32 字节 base64".to_string());
    }
    Aes256Gcm::new_from_slice(&key).map_err(|_| "PROBE_CREDENTIAL_KEY 无效".to_string())
}

fn encrypt_probe_token(token: &str) -> Result<Vec<u8>, String> {
    let cipher = probe_cipher()?;
    let mut nonce = [0u8; 12];
    rand::thread_rng().fill_bytes(&mut nonce);
    let sealed = cipher
        .encrypt(Nonce::from_slice(&nonce), token.as_bytes())
        .map_err(|_| "探针密钥加密失败".to_string())?;
    let mut value = Vec::with_capacity(nonce.len() + sealed.len());
    value.extend_from_slice(&nonce);
    value.extend_from_slice(&sealed);
    Ok(value)
}

fn decrypt_probe_token(encrypted: &[u8]) -> Result<String, String> {
    if encrypted.is_empty() {
        return Ok(String::new());
    }
    let cipher = probe_cipher()?;
    if encrypted.len() < 12 {
        return Err("探针密钥密文无效".to_string());
    }
    let plain = cipher
        .decrypt(Nonce::from_slice(&encrypted[..12]), &encrypted[12..])
        .map_err(|_| "探针密钥解密失败，请检查服务器加密配置".to_string())?;
    String::from_utf8(plain).map_err(|_| "探针密钥解密失败".to_string())
}

fn new_probe_token() -> (String, Vec<u8>) {
    let mut secret = [0u8; 32];
    rand::thread_rng().fill_bytes(&mut secret);
    let token = URL_SAFE_NO_PAD.encode(secret);
    let digest = Sha256::digest(token.as_bytes()).to_vec();
    (token, digest)
}

fn probe_token_hash(token: &str) -> Vec<u8> {
    Sha256::digest(token.as_bytes()).to_vec()
}

async fn probe_json(client: &tokio_postgres::Client, id: &str) -> Result<Option<Value>, Response> {
    let sql = format!(
        "SELECT row_to_json(t)::text FROM (SELECT id::text,name,region,mode,tcp_port,interval_seconds,timeout_ms,concurrency,interface_name,enabled,last_seen,created_at,{PROBE_ONLINE} AS online FROM latency_probes WHERE id=$1::text::uuid) t"
    );
    let text: String = client
        .query_one(&sql, &[&id])
        .await
        .map(|row| row.get(0))
        .map_err(db_failure)?;
    match serde_json::from_str::<Value>(&text) {
        Ok(Value::Null) => Ok(None),
        Ok(value) => Ok(Some(value)),
        Err(_) => Err(error(StatusCode::SERVICE_UNAVAILABLE, "数据库暂时不可用，请稍后重试")),
    }
}

async fn create_probe(State(state): State<AppState>, headers: HeaderMap, body: Bytes) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    let value: Value = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::BAD_REQUEST, "请求格式错误，请检查字段类型和内容"),
    };
    let input = probe_input(&value);
    if let Some(response) = validate_probe(&input, true) {
        return response;
    }
    let (token, token_hash) = new_probe_token();
    let encrypted = match encrypt_probe_token(&token) {
        Ok(value) => value,
        Err(message) => return error(StatusCode::SERVICE_UNAVAILABLE, &message),
    };
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let row = client
        .query_one(
            "INSERT INTO latency_probes(name,token_hash,interval_seconds,timeout_ms,concurrency,interface_name,enabled,token_encrypted,mode,tcp_port,region) VALUES($1,$2,$3,$4,$5,$6,true,$7,$8,$9,$10) RETURNING id::text",
            &[
                &input.name,
                &token_hash.as_slice(),
                &(input.interval_seconds as i32),
                &(input.timeout_ms as i32),
                &(input.concurrency as i32),
                &input.interface_name,
                &encrypted,
                &input.mode,
                &(input.tcp_port as i32),
                &input.region,
            ],
        )
        .await;
    let id: String = match row {
        Ok(row) => row.get(0),
        Err(err) => return db_failure(err),
    };
    match probe_json(&client, &id).await {
        Ok(Some(probe)) => (StatusCode::CREATED, Json(json!({"probe": probe, "token": token}))).into_response(),
        Ok(None) => error(StatusCode::SERVICE_UNAVAILABLE, "数据库暂时不可用，请稍后重试"),
        Err(response) => response,
    }
}

async fn update_probe(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !valid_uuid(&id) {
        return error(StatusCode::BAD_REQUEST, "探针 ID 无效");
    }
    let value: Value = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::BAD_REQUEST, "请求格式错误，请检查字段类型和内容"),
    };
    let input = probe_input(&value);
    if let Some(response) = validate_probe(&input, false) {
        return response;
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let updated = client
        .query_opt(
            "UPDATE latency_probes SET name=$2,interval_seconds=$3,timeout_ms=$4,concurrency=$5,interface_name=$6,enabled=$7,mode=$8,tcp_port=$9,region=$10 WHERE id=$1::text::uuid RETURNING id::text",
            &[
                &id,
                &input.name,
                &(input.interval_seconds as i32),
                &(input.timeout_ms as i32),
                &(input.concurrency as i32),
                &input.interface_name,
                &input.enabled,
                &input.mode,
                &(input.tcp_port as i32),
                &input.region,
            ],
        )
        .await;
    match updated {
        Ok(Some(_)) => match probe_json(&client, &id).await {
            Ok(Some(probe)) => Json(probe).into_response(),
            Ok(None) => error(StatusCode::NOT_FOUND, "探针不存在"),
            Err(response) => response,
        },
        Ok(None) => error(StatusCode::NOT_FOUND, "探针不存在"),
        Err(err) => db_failure(err),
    }
}

async fn delete_probe(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !valid_uuid(&id) {
        return error(StatusCode::BAD_REQUEST, "探针 ID 无效");
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    match client.execute("DELETE FROM latency_probes WHERE id=$1::text::uuid", &[&id]).await {
        Ok(0) => error(StatusCode::NOT_FOUND, "探针不存在"),
        Ok(_) => Json(json!({"ok": true})).into_response(),
        Err(err) => db_failure(err),
    }
}

async fn rotate_probe_token(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !valid_uuid(&id) {
        return error(StatusCode::BAD_REQUEST, "探针 ID 无效");
    }
    let (token, token_hash) = new_probe_token();
    let encrypted = match encrypt_probe_token(&token) {
        Ok(value) => value,
        Err(message) => return error(StatusCode::SERVICE_UNAVAILABLE, &message),
    };
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    match client
        .execute(
            "UPDATE latency_probes SET token_hash=$2,token_encrypted=$3 WHERE id=$1::text::uuid",
            &[&id, &token_hash.as_slice(), &encrypted],
        )
        .await
    {
        Ok(0) => error(StatusCode::NOT_FOUND, "探针不存在"),
        Ok(_) => Json(json!({"token": token})).into_response(),
        Err(err) => db_failure(err),
    }
}

async fn probe_deployment(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    method: Method,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !valid_uuid(&id) {
        return error(StatusCode::BAD_REQUEST, "探针 ID 无效");
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    if method == Method::PUT {
        let value: Value = match serde_json::from_slice(&body) {
            Ok(value) => value,
            Err(_) => return error(StatusCode::BAD_REQUEST, "请求格式错误，请检查字段类型和内容"),
        };
        let token = value.get("token").and_then(Value::as_str).unwrap_or("");
        let platform = value.get("platform").and_then(Value::as_str).unwrap_or("");
        if !matches!(platform, "darwin" | "linux" | "windows") {
            return error(StatusCode::UNPROCESSABLE_ENTITY, "请选择有效系统");
        }
        let encrypted = if token.is_empty() {
            None
        } else {
            match encrypt_probe_token(token) {
                Ok(value) => Some(value),
                Err(message) => return error(StatusCode::SERVICE_UNAVAILABLE, &message),
            }
        };
        let result = if let Some(encrypted) = encrypted {
            client
                .execute(
                    "UPDATE latency_probes SET deployment_platform=$2,token_encrypted=$3 WHERE id=$1::text::uuid AND token_hash=$4",
                    &[&id, &platform, &encrypted, &probe_token_hash(token)],
                )
                .await
        } else {
            client
                .execute(
                    "UPDATE latency_probes SET deployment_platform=$2 WHERE id=$1::text::uuid",
                    &[&id, &platform],
                )
                .await
        };
        match result {
            Ok(0) => return error(StatusCode::UNPROCESSABLE_ENTITY, "探针不存在或填写的密钥与当前密钥不符；保存不会更换密钥"),
            Ok(_) => {}
            Err(err) => return db_failure(err),
        }
    }
    let row = client
        .query_one(
            "SELECT token_encrypted,deployment_platform FROM latency_probes WHERE id=$1::text::uuid",
            &[&id],
        )
        .await;
    let (encrypted, platform): (Option<Vec<u8>>, String) = match row {
        Ok(row) => (row.get(0), row.get(1)),
        Err(err) => return db_failure(err),
    };
    let token = match decrypt_probe_token(encrypted.as_deref().unwrap_or(&[])) {
        Ok(value) => value,
        Err(message) => return error(StatusCode::SERVICE_UNAVAILABLE, &message),
    };
    Json(json!({"token": token, "platform": platform})).into_response()
}

async fn probe_history(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    OriginalUri(uri): OriginalUri,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !valid_uuid(&id) {
        return error(StatusCode::BAD_REQUEST, "探针 ID 无效");
    }
    let raw_ip = query_value(uri.query().unwrap_or(""), "ip");
    let Ok(ip) = raw_ip.parse::<std::net::Ipv4Addr>() else {
        return error(StatusCode::BAD_REQUEST, "IP 地址无效");
    };
    let hours = query_value(uri.query().unwrap_or(""), "hours")
        .parse::<i32>()
        .ok()
        .filter(|h| (1..=24).contains(h))
        .unwrap_or(24);
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let exists = client
        .query_one("SELECT EXISTS(SELECT 1 FROM latency_probes WHERE id=$1::text::uuid)", &[&id])
        .await
        .map(|row| row.get::<_, bool>(0));
    match exists {
        Ok(false) => return error(StatusCode::NOT_FOUND, "探针不存在"),
        Err(err) => return db_failure(err),
        _ => {}
    }
    let sql = "SELECT COALESCE(json_agg(t),'[]'::json)::text FROM (SELECT r.id,host(r.ip) AS ip,r.delay_ms,r.success,r.checked_at FROM latency_probe_results r JOIN latency_probes p ON r.probe_id=p.id AND r.mode=p.mode AND r.tcp_port=CASE WHEN p.mode='tcp' THEN p.tcp_port ELSE 0 END WHERE r.probe_id=$1::text::uuid AND r.ip=$2::text::inet AND r.checked_at>=now()-make_interval(hours=>$3) ORDER BY r.checked_at,r.id LIMIT 1000) t";
    match json_rows(&client, sql, &[&id, &ip.to_string(), &hours]).await {
        Ok(items) => Json(items).into_response(),
        Err(response) => response,
    }
}

async fn authorize_probe(
    state: &AppState,
    headers: &HeaderMap,
) -> Result<(deadpool_postgres::Client, String), Response> {
    let value = headers
        .get(header::AUTHORIZATION)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .trim();
    if value.len() < 8 || !value[..7].eq_ignore_ascii_case("bearer ") {
        return Err(error(StatusCode::UNAUTHORIZED, "探针密钥无效或已停用"));
    }
    let token = value[7..].trim();
    if !(32..=128).contains(&token.len()) {
        return Err(error(StatusCode::UNAUTHORIZED, "探针密钥无效或已停用"));
    }
    let client = database(state).await?;
    let row = client
        .query_opt(
            "SELECT id::text FROM latency_probes WHERE token_hash=$1 AND enabled",
            &[&probe_token_hash(token).as_slice()],
        )
        .await
        .map_err(db_failure)?;
    match row {
        Some(row) => Ok((client, row.get(0))),
        None => Err(error(StatusCode::UNAUTHORIZED, "探针密钥无效或已停用")),
    }
}

async fn agent_targets(State(state): State<AppState>, headers: HeaderMap, request: axum::extract::Request) -> Response {
    if headers.get("x-probe-features").and_then(|value| value.to_str().ok()).is_some_and(|value| value.split(',').any(|feature| feature == "website-https-v1")) {
        return crate::proxy_simple(&state, axum::http::Method::GET, "/probe-agent/targets", "", request, None).await;
    }
    let (client, id) = match authorize_probe(&state, &headers).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let settings = client
        .query_one(
            "UPDATE latency_probes SET last_seen=now() WHERE id=$1::text::uuid RETURNING interval_seconds,timeout_ms,concurrency,interface_name,mode,tcp_port",
            &[&id],
        )
        .await;
    let (interval, timeout, concurrency, interface_name, mode, port): (i32, i32, i32, String, String, i32) =
        match settings {
            Ok(row) => (row.get(0), row.get(1), row.get(2), row.get(3), row.get(4), row.get(5)),
            Err(err) => return db_failure(err),
        };
    if mode == "tcp"
        && headers.get("x-probe-features").and_then(|v| v.to_str().ok()) != Some("tcp-ping-v1")
    {
        return error(StatusCode::CONFLICT, "当前配置为 TCP Ping，请重新执行一键部署命令升级探针");
    }
    let sql = format!(
        "SELECT COALESCE(json_agg(host(ip) ORDER BY ip),'[]'::json)::text FROM (SELECT DISTINCT ip FROM ({PROBE_TARGET_POOL}) p WHERE NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=p.ip)) t"
    );
    let text: String = match client.query_one(&sql, &[]).await {
        Ok(row) => row.get(0),
        Err(err) => return db_failure(err),
    };
    let ips: Value = match serde_json::from_str(&text) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::SERVICE_UNAVAILABLE, "数据库暂时不可用，请稍后重试"),
    };
    Json(json!({
        "probe_id": id,
        "ips": ips,
        "interval_seconds": interval,
        "timeout_ms": timeout,
        "concurrency": concurrency,
        "interface_name": interface_name,
        "mode": mode,
        "tcp_port": port,
        "retention_days": 1,
        "raw_retention_hours": 2,
        "history_bucket_seconds": 900,
    }))
    .into_response()
}

#[derive(serde::Deserialize)]
struct AgentResultInput {
    ip: Option<String>,
    delay_ms: Option<f64>,
    success: Option<bool>,
    checked_at: Option<String>,
}

#[derive(serde::Deserialize)]
struct AgentResultsBatch {
    #[serde(default)]
    batch_id: String,
    #[serde(default)]
    results: Vec<AgentResultInput>,
    #[serde(default)]
    mode: Option<String>,
    #[serde(default)]
    tcp_port: Option<i64>,
}

#[derive(serde::Serialize)]
struct AgentResultRow<'a> {
    ip: &'a str,
    delay_ms: f64,
    success: bool,
    checked_at: String,
}

async fn agent_results(State(state): State<AppState>, headers: HeaderMap, body: Bytes) -> Response {
    if serde_json::from_slice::<Value>(&body).ok().is_some_and(|value| value.get("website_results").is_some()) {
        let mut request = axum::extract::Request::new(axum::body::Body::from(body));
        *request.headers_mut() = headers;
        return crate::proxy_simple(&state, axum::http::Method::POST, "/probe-agent/results", "", request, None).await;
    }
    let received_at = Instant::now();
    let (mut client, id) = match authorize_probe(&state, &headers).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let input: AgentResultsBatch = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::BAD_REQUEST, "上报数据格式错误"),
    };
    if input.results.is_empty() || input.results.len() > 10000 {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "每批需包含 1–10000 条检测结果");
    }
    if !input.batch_id.is_empty() && (!(26..=32).contains(&input.batch_id.len()) || !input.batch_id.bytes().all(|value| value.is_ascii_uppercase() || value.is_ascii_digit())) {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "批次 ID 无效");
    }
    let mode = input.mode.as_deref().unwrap_or("icmp");
    let port = input.tcp_port.unwrap_or(0);
    if (mode != "icmp" && mode != "tcp") || (mode == "icmp" && port != 0) || (mode == "tcp" && !(1..=65535).contains(&port)) {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "检测模式或端口无效");
    }
    // Parse into a typed shape once. Keep the submitted IP text when it
    // validates, so a large batch avoids one extra canonical-string allocation
    // and JSON object per row. Delay normalization stays in the set-based SQL.
    let mut clean = Vec::with_capacity(input.results.len());
    for item in &input.results {
        let Some(ip) = item.ip.as_deref() else {
            return error(StatusCode::UNPROCESSABLE_ENTITY, "检测结果包含无效 IP 或延迟");
        };
        if ip.parse::<std::net::Ipv4Addr>().is_err() {
            return error(StatusCode::UNPROCESSABLE_ENTITY, "检测结果包含无效 IP 或延迟");
        }
        let Some(delay_ms) = item.delay_ms else {
            return error(StatusCode::UNPROCESSABLE_ENTITY, "检测结果包含无效 IP 或延迟");
        };
        let Some(success) = item.success else {
            return error(StatusCode::UNPROCESSABLE_ENTITY, "检测结果包含无效 IP 或延迟");
        };
        let checked_at = item
            .checked_at
            .as_deref()
            .filter(|value| !value.is_empty())
            .map(str::to_owned)
            .unwrap_or_else(|| chrono::Utc::now().to_rfc3339());
        if !input.batch_id.is_empty() && !item.checked_at.as_deref().and_then(|value| chrono::DateTime::parse_from_rfc3339(value).ok()).is_some_and(|value| value <= chrono::Utc::now() + chrono::Duration::minutes(2)) {
            return error(StatusCode::UNPROCESSABLE_ENTITY, "批量上报时间无效");
        }
        clean.push(AgentResultRow {
            ip,
            delay_ms,
            success,
            checked_at,
        });
    }
    let body_text = match serde_json::to_string(&clean) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::BAD_REQUEST, "上报数据格式错误"),
    };
    let sql = format!(
        "WITH target_ips AS MATERIALIZED (SELECT ip FROM ({PROBE_TARGET_POOL}) pool),
         received AS (SELECT r.ip::inet AS ip,CASE WHEN r.success AND r.delay_ms=0 THEN 0.01 ELSE r.delay_ms END AS delay_ms,r.success,r.checked_at::timestamptz AS checked_at FROM jsonb_to_recordset($2::text::jsonb) AS r(ip text,delay_ms double precision,success boolean,checked_at text)),
         claimed AS (INSERT INTO latency_probe_batches(probe_id,batch_id) SELECT $1::text::uuid,$5::text WHERE $5<>'' ON CONFLICT DO NOTHING RETURNING 1),
         inserted AS (INSERT INTO latency_probe_results(probe_id,ip,delay_ms,success,checked_at,mode,tcp_port) SELECT $1::text::uuid,received.ip,received.delay_ms,received.success,received.checked_at,$3,$4 FROM received JOIN target_ips pool ON pool.ip=received.ip AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=received.ip)
         WHERE $5='' OR (received.checked_at>=now()-interval '24 hours' AND EXISTS(SELECT 1 FROM claimed)) RETURNING 1),
         seen AS (UPDATE latency_probes SET last_seen=now() WHERE id=$1::text::uuid RETURNING id) SELECT count(*) FROM inserted"
    );
    let write_started = Instant::now();
    let tx = match client.transaction().await {
        Ok(tx) => tx,
        Err(err) => return db_failure(err),
    };
    let settings = tx.query_opt(
        "SELECT mode,CASE WHEN mode='tcp' THEN tcp_port ELSE 0 END FROM latency_probes WHERE id=$1::text::uuid AND enabled FOR NO KEY UPDATE",
        &[&id],
    ).await;
    match settings {
        Ok(Some(row)) if row.get::<_, &str>(0) == mode && i64::from(row.get::<_, i32>(1)) == port => (),
        Ok(Some(_)) => return error(StatusCode::CONFLICT, "检测配置已变更，请读取最新任务后重新检测"),
        Ok(None) => return error(StatusCode::UNAUTHORIZED, "探针已停用或不存在"),
        Err(err) => return db_failure(err),
    }
    let stored = tx.query_one(&sql, &[&id, &body_text, &mode, &(port as i32), &input.batch_id]).await;
    let result = match stored {
        Ok(row) => tx.commit().await.map(|()| row.get::<_, i64>(0)),
        Err(err) => Err(err),
    };
    let saved = result.as_ref().copied().unwrap_or(0);
    eprintln!(
        "probe_ingest received={} saved={} write_ok={} write_us={} total_us={}",
        clean.len(), saved, result.is_ok(), write_started.elapsed().as_micros(), received_at.elapsed().as_micros()
    );
    match result {
        Ok(_) => Json(json!({"saved": saved})).into_response(),
        Err(err) => db_failure(err),
    }
}

async fn agent_heartbeat(State(state): State<AppState>, headers: HeaderMap) -> Response {
    let (client, id) = match authorize_probe(&state, &headers).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    match client
        .execute(
            "UPDATE latency_probes SET last_seen=now(),heartbeat_at=now() WHERE id=$1::text::uuid",
            &[&id],
        )
        .await
    {
        Ok(_) => Json(json!({"ok": true})).into_response(),
        Err(err) => db_failure(err),
    }
}


// ---------------------------------------------------------------------------
// Certificate issues and available-IP aggregation
// ---------------------------------------------------------------------------

// The invalid-certificate count is a full index walk over every stored failure
// (tens of thousands of rows, ~1.9 s once the visibility map is cold). The list
// asks for it on every page change, so the value is cached and refreshed by a
// single request at a time: concurrent misses wait for one query instead of
// queueing one full walk each.
const CERTIFICATE_ISSUE_TOTAL_TTL: std::time::Duration = std::time::Duration::from_secs(60);
static CERTIFICATE_ISSUE_TOTAL: std::sync::Mutex<(Option<i64>, Option<std::time::Instant>)> =
    std::sync::Mutex::new((None, None));
static CERTIFICATE_ISSUE_TOTAL_REFRESH: tokio::sync::Mutex<()> = tokio::sync::Mutex::const_new(());

fn fresh_certificate_total() -> Option<i64> {
    let guard = CERTIFICATE_ISSUE_TOTAL.lock().ok()?;
    match *guard {
        (Some(total), Some(at)) if at.elapsed() < CERTIFICATE_ISSUE_TOTAL_TTL => Some(total),
        _ => None,
    }
}

fn store_certificate_total(total: i64) {
    if let Ok(mut guard) = CERTIFICATE_ISSUE_TOTAL.lock() {
        *guard = (Some(total), Some(std::time::Instant::now()));
    }
}

async fn certificate_total(client: &tokio_postgres::Client) -> Result<i64, Response> {
    // The worker recomputes this total on its refresh cadence, so a single-row
    // read replaces the index walk that the certificate pass keeps re-dirtying.
    if let Ok(Some(row)) = client
        .query_opt(
            "SELECT value FROM list_counters WHERE name='certificate_issues' AND updated_at > now()-interval '5 minutes'",
            &[],
        )
        .await
    {
        return Ok(row.get::<_, i64>(0));
    }
    if let Some(total) = fresh_certificate_total() {
        return Ok(total);
    }
    let _single = CERTIFICATE_ISSUE_TOTAL_REFRESH.lock().await;
    // Another request may have refreshed it while this one waited for the lock.
    if let Some(total) = fresh_certificate_total() {
        return Ok(total);
    }
    let total = count(
        client,
        "WITH active AS MATERIALIZED (SELECT DISTINCT md5(share_uri) AS config_hash FROM nodes WHERE enabled AND share_uri<>'') \
         SELECT count(*) FROM node_ip_pool p JOIN active n ON n.config_hash=p.config_hash WHERE p.certificate->>'status'='invalid'",
        &[],
    )
    .await?;
    store_certificate_total(total);
    Ok(total)
}

async fn certificate_issues_data(
    client: &tokio_postgres::Client,
    uri: &str,
) -> Result<(Value, i64, i64, i64), Response> {
    let size = page_size(uri, 50)?;
    let requested = page_number(uri)?;
    let total = certificate_total(client).await?;
    let page = normalized_page(requested, total, size);
    let sql = "WITH active AS MATERIALIZED (SELECT DISTINCT ON (md5(share_uri)) md5(share_uri) AS config_hash,id,name FROM nodes WHERE enabled AND share_uri<>'' ORDER BY md5(share_uri),id), \
         selected AS MATERIALIZED (SELECT p.checked_at,p.ip,p.protocol,p.config_hash FROM node_ip_pool p WHERE p.certificate->>'status'='invalid' AND p.config_hash=ANY(ARRAY(SELECT config_hash FROM active)) ORDER BY p.checked_at DESC,p.ip,p.protocol LIMIT $1 OFFSET $2) \
         SELECT COALESCE(json_agg(t),'[]'::json)::text FROM (SELECT host(p.ip) AS ip,p.protocol,n.id::text AS node_id,n.name AS node_name,p.certificate,p.checked_at FROM selected s JOIN node_ip_pool p ON p.protocol=s.protocol AND p.ip=s.ip JOIN active n ON n.config_hash=s.config_hash ORDER BY s.checked_at DESC,s.ip,s.protocol) t";
    let items = json_rows(client, sql, &[&size, &page_offset(page, size)]).await?;
    Ok((items, total, page, size))
}

async fn certificate_issues(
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
    match certificate_issues_data(&client, uri.query().unwrap_or("")).await {
        Ok((items, total, page, size)) => page_headers(Json(items), total, page, size),
        Err(response) => response,
    }
}

async fn available_ip_data(
    client: &tokio_postgres::Client,
    uri: &str,
) -> Result<(Value, i64, i64, i64, Value), Response> {
    let primary = std::env::var("PING_TIER_PRIMARY_PROBE_ID").unwrap_or_default();
    let secondary = std::env::var("PING_TIER_SECONDARY_PROBE_ID").unwrap_or_default();
    available_ip_data_for_pair(client, uri, &primary, &secondary).await
}

async fn available_ip_data_for_pair(
    client: &tokio_postgres::Client,
    uri: &str,
    primary: &str,
    secondary: &str,
) -> Result<(Value, i64, i64, i64, Value), Response> {
    let search = query_value(uri, "search");
    let protocol = query_value(uri, "protocol");
    let region = query_value(uri, "region");
    let provider = query_value(uri, "provider");
    let node_dns_status = query_value(uri, "node_dns_status");
    let url_dns_status = query_value(uri, "url_dns_status");
    for (name, value) in [
        ("node_dns_status", node_dns_status.as_str()),
        ("url_dns_status", url_dns_status.as_str()),
    ] {
        if !matches!(value, "" | "all" | "synced" | "not_synced" | "disabled" | "unknown") {
            return Err(error(
                StatusCode::UNPROCESSABLE_ENTITY,
                &format!("无效的 DNS 筛选状态: {name}"),
            ));
        }
    }
    let size = page_size(uri, 20)?;
    let requested = page_number(uri)?;
    // The worker keeps available_ip_snapshot current (schema.sql builds it from
    // available_node_ip_pool plus network/DNS metadata). Reading it here keeps
    // the list independent of the multi-million-row connectivity table.
    let base = r#"WITH filtered AS (
         SELECT s.ip,s.asn,s.provider,s.country,s.protocols,s.checks,s.last_checked_at
         FROM available_ip_snapshot s WHERE
         ($1='' OR position(lower($1) in lower(host(s.ip)||' '||s.asn||' '||s.provider||' 协议共用 IP 池'))>0)
         AND ($2='' OR $2='all' OR s.protocols @> ARRAY[$2::text])
         AND ($3='' OR $3='all' OR ($3='unknown' AND s.country='') OR s.country=$3)
         AND ($4='' OR $4='all' OR ($4='missing' AND s.provider='') OR s.provider=substring($4 from 10))
       )"#;
    let direction = if query_value(uri, "direction") == "desc" {
        "DESC"
    } else {
        "ASC"
    };
    let sort = query_value(uri, "sort");
    let (ranking, order) = match sort.as_str() {
        "speed_test" => (
            " LEFT JOIN available_ip_speed_tests rank ON rank.ip=info.ip AND rank.success".to_string(),
            format!("rank.speed_mib_s {direction} NULLS LAST, info.ip"),
        ),
        "checked_at" => (
            String::new(),
            format!("info.last_checked_at {direction} NULLS LAST, info.ip"),
        ),
        "probe_delay" => (
            r#" LEFT JOIN LATERAL (
                 SELECT avg(latest.delay_ms) AS value FROM latency_probes p
                 CROSS JOIN LATERAL (
                   SELECT delay_ms,success,checked_at FROM latency_probe_results
                   WHERE probe_id=p.id AND ip=info.ip AND mode=p.mode
                     AND tcp_port=CASE WHEN p.mode='tcp' THEN p.tcp_port ELSE 0 END
                     AND checked_at>now()-interval '30 days'
                   ORDER BY checked_at DESC,id DESC LIMIT 1
                 ) latest
                 WHERE "#.to_string()
                + PROBE_ONLINE
                + r#" AND latest.success
                   AND latest.checked_at>now()-make_interval(secs=>(p.interval_seconds + CEIL(GREATEST("# + PROBE_TARGET_COUNT + r#",1)::numeric / p.concurrency)::integer * (CEIL(p.timeout_ms::numeric/1000)::integer+2) + 30)*2)
               ) rank ON true"#,
            format!("rank.value {direction} NULLS LAST, info.ip"),
        ),
        _ => (String::new(), "info.ip".to_string()),
    };
    let dns_filter_active = (!node_dns_status.is_empty() && node_dns_status != "all")
        || (!url_dns_status.is_empty() && url_dns_status != "all");
    let mut dns_statuses: HashMap<String, (String, String)> = HashMap::new();
    let dns_csv = if dns_filter_active {
        let rows = client
            .query(
                &format!("{base} SELECT host(ip) FROM filtered"),
                &[&search, &protocol, &region, &provider],
            )
            .await
            .map_err(db_failure)?;
        let candidates: Vec<String> = rows.iter().map(|row| row.get(0)).collect();
        let statuses = available_ip_dns_map(client, &candidates).await?;
        let filtered: Vec<String> = candidates
            .iter()
            .filter(|ip| {
                let (node, url) = statuses
                    .get(*ip)
                    .map(|(node, url)| (node.as_str(), url.as_str()))
                    .unwrap_or(("unknown", "unknown"));
                (node_dns_status.is_empty() || node_dns_status == "all" || node == node_dns_status)
                    && (url_dns_status.is_empty()
                        || url_dns_status == "all"
                        || url == url_dns_status)
            })
            .cloned()
            .collect();
        dns_statuses = statuses;
        if filtered.is_empty() {
            "__none__".to_string()
        } else {
            filtered.join(",")
        }
    } else {
        String::new()
    };
    let filtered_sql = format!(
        r#"{base}, dns_filtered AS (
         SELECT c.* FROM filtered c
         WHERE ($5='' OR position(','||host(c.ip)||',' in ','||$5||',')>0)
       )"#
    );
    let summary_sql = format!(
        "{filtered_sql} SELECT (SELECT count(*) FROM dns_filtered), json_build_object(\
         'allTotal',(SELECT count(*) FROM available_ip_snapshot),\
         'countries',(SELECT COALESCE(json_agg(country ORDER BY country),'[]') FROM (SELECT DISTINCT country FROM available_ip_snapshot WHERE country<>'') c),\
         'providers',(SELECT COALESCE(json_agg(provider ORDER BY provider),'[]') FROM (SELECT DISTINCT provider FROM available_ip_snapshot WHERE provider<>'') c))::text"
    );
    let summary = client
        .query_one(&summary_sql, &[&search, &protocol, &region, &provider, &dns_csv])
        .await
        .map_err(db_failure)?;
    let total: i64 = summary.get(0);
    let meta_text: String = summary.get(1);
    let page = normalized_page(requested, total, size);
    let data_sql = format!(
        r#"{filtered_sql}, selected AS MATERIALIZED (
         SELECT info.*,row_number() OVER (ORDER BY {order}) AS position
         FROM dns_filtered info {ranking} ORDER BY {order} LIMIT $6 OFFSET $7)
       SELECT COALESCE(json_agg(t),'[]'::json)::text FROM (
         SELECT host(c.ip) AS ip,c.asn,c.provider,c.country,c.checks,
           '[]'::json AS probe_delays,
           CASE WHEN st.ip IS NULL THEN NULL ELSE json_build_object(
             'duration_ms',st.duration_ms,'speed_mib_s',st.speed_mib_s,'checked_at',st.checked_at,
             'success',st.success,'last_success_at',st.last_success_at) END AS speed_test,
           CASE upper(c.country)
             WHEN 'HK' THEN COALESCE(st.success AND st.speed_mib_s > 10,false)
             WHEN 'SG' THEN COALESCE(st.success AND st.speed_mib_s >= 3,false)
             ELSE COALESCE(st.success AND st.speed_mib_s >= 9,false)
           END AS speed_passed,
           'unknown'::text AS node_dns_status,'unknown'::text AS url_dns_status
         FROM selected c LEFT JOIN available_ip_speed_tests st ON st.ip=c.ip
         ORDER BY c.position) t"#
    );
    let mut items = json_rows(
        client,
        &data_sql,
        &[
            &search,
            &protocol,
            &region,
            &provider,
            &dns_csv,
            &size,
            &page_offset(page, size),
        ],
    )
    .await?;
    let page_ips: Vec<String> = items
        .as_array()
        .map(|rows| {
            rows.iter()
                .filter_map(|row| row.get("ip").and_then(Value::as_str).map(str::to_string))
                .collect()
        })
        .unwrap_or_default();
    if !page_ips.is_empty() {
        let probe_sql = format!(
            r#"WITH targets AS (
                 SELECT ip::inet FROM unnest(string_to_array($1, ',')) AS selected(ip)
               ),
               probes AS MATERIALIZED (
                 SELECT p.*, {PROBE_WINDOW} AS sample_window
                 FROM latency_probes p WHERE p.enabled
               )
               SELECT COALESCE(json_object_agg(ip, probe_list), '{{}}'::json)::text
               FROM (
                 SELECT host(x.ip) AS ip, json_agg(x.probe ORDER BY x.probe_id) AS probe_list
                 FROM (
                   SELECT t.ip, p.id::text AS probe_id,
                     json_build_object(
                       'probe_id', p.id::text, 'name', p.name, 'mode', p.mode, 'tcp_port', p.tcp_port,
                       'delay_ms', l.delay_ms, 'success', l.success, 'checked_at', l.checked_at,
                       'online', {PROBE_ONLINE},
                       'fresh', COALESCE(l.checked_at > now() - make_interval(secs => p.sample_window * 2), false),
                       'samples', COALESCE(recent.samples, '[]'::jsonb),
                       'sample_window_seconds', p.sample_window, 'window_end', now()
                     ) AS probe
                   FROM probes p CROSS JOIN targets t
                   LEFT JOIN LATERAL (
                     SELECT delay_ms, success, checked_at
                     FROM latency_probe_results
                     WHERE probe_id=p.id AND ip=t.ip AND mode=p.mode
                       AND tcp_port=CASE WHEN p.mode='tcp' THEN p.tcp_port ELSE 0 END
                       AND checked_at > now() - interval '30 days'
                     ORDER BY checked_at DESC, id DESC LIMIT 1
                   ) l ON true
                   LEFT JOIN LATERAL (
                     SELECT jsonb_agg(sample ORDER BY sample.checked_at, sample.id) AS samples
                     FROM (
                       SELECT id, host(ip) AS ip, delay_ms, success, checked_at
                       FROM latency_probe_results
                       WHERE probe_id=p.id AND ip=t.ip AND mode=p.mode
                         AND tcp_port=CASE WHEN p.mode='tcp' THEN p.tcp_port ELSE 0 END
                         AND checked_at >= date_trunc('minute', now()) - make_interval(secs => p.sample_window * 3)
                       ORDER BY checked_at DESC, id DESC LIMIT 128
                     ) sample
                   ) recent ON true
                 ) x GROUP BY host(x.ip)
               ) grouped"#
        );
        let ips_csv = page_ips.join(",");
        let probe_text: String = client
            .query_one(&probe_sql, &[&ips_csv])
            .await
            .map(|row| row.get(0))
            .map_err(db_failure)?;
        let probe_map: Value = serde_json::from_str(&probe_text)
            .map_err(|_| error(StatusCode::SERVICE_UNAVAILABLE, "数据库返回内容无法解析"))?;
        if let Value::Array(rows) = &mut items {
            for row in rows {
                if let Value::Object(map) = row {
                    let ip = map.get("ip").and_then(Value::as_str).unwrap_or("").to_string();
                    let delays = probe_map.get(ip.as_str()).cloned().unwrap_or_else(|| json!([]));
                    map.insert("probe_delays".into(), delays);
                }
            }
        }
    }
    if !dns_filter_active && !page_ips.is_empty() {
        dns_statuses = available_ip_dns_map(client, &page_ips).await?;
    }
    if let Value::Array(rows) = &mut items {
        for row in rows {
            if let Value::Object(map) = row {
                if let Some(ip) = map.get("ip").and_then(Value::as_str) {
                    if let Some((node, url)) = dns_statuses.get(ip) {
                        map.insert("node_dns_status".into(), json!(node));
                        map.insert("url_dns_status".into(), json!(url));
                    }
                }
            }
        }
    }
    let mut meta: Value = serde_json::from_str(&meta_text)
        .map_err(|_| error(StatusCode::SERVICE_UNAVAILABLE, "数据库暂时不可用，请稍后重试"))?;
    let primary = primary.trim().to_ascii_lowercase();
    let secondary = secondary.trim().to_ascii_lowercase();
    let role_sql = format!(r#"SELECT json_agg(t ORDER BY position)::text FROM (
        SELECT r.position,r.role,p.name,CASE
          WHEN r.id='' THEN 'unconfigured' WHEN $1=$2 THEN 'duplicate'
          WHEN p.id IS NULL THEN 'missing' WHEN NOT p.enabled THEN 'disabled'
          WHEN p.mode<>'icmp' THEN 'not_icmp' WHEN NOT ({PROBE_ONLINE}) THEN 'offline'
          ELSE 'online' END AS status
        FROM (VALUES (1,'primary',$1::text),(2,'secondary',$2::text)) r(position,role,id)
        LEFT JOIN latency_probes p ON p.id::text=r.id
    ) t"#);
    let roles = json_rows(client, &role_sql, &[&primary,&secondary]).await?;
    let ready = roles.as_array().is_some_and(|roles| roles.iter().all(|role| role["status"] == "online"));
    let mut counts = json!({"t1": 0, "t2": 0, "unreachable": 0, "slow": 0, "unknown": total});
    if ready && total > 0 {
        let tiers = paired_ip_tiers(client, &filtered_sql, &[&search, &protocol, &region, &provider, &dns_csv], &primary, &secondary).await?;
        for &tier in tiers.values() {
            if tier != "unknown" {
                counts[tier] = json!(counts[tier].as_i64().unwrap_or(0) + 1);
                counts["unknown"] = json!(counts["unknown"].as_i64().unwrap_or(0) - 1);
            }
        }
        if let Value::Array(rows) = &mut items {
            for row in rows {
                if let Some(ip) = row.get("ip").and_then(Value::as_str) {
                    let tier = tiers.get(ip).copied().unwrap_or("unknown");
                    row["probe_tier"] = json!(tier);
                }
            }
        }
    }
    meta["tierProbes"] = roles;
    meta["tierCounts"] = counts;
    Ok((items, total, page, size, meta))
}

async fn paired_ip_tiers(
    client: &tokio_postgres::Client,
    targets_sql: &str,
    params: &[&(dyn ToSql + Sync)],
    primary: &str,
    secondary: &str,
) -> Result<HashMap<String, &'static str>, Response> {
    Ok(paired_ip_routes(client, targets_sql, params, primary, secondary).await?
        .into_iter().map(|(ip, (tier, _))| (ip, tier)).collect())
}

async fn paired_ip_routes(
    client: &tokio_postgres::Client,
    targets_sql: &str,
    params: &[&(dyn ToSql + Sync)],
    primary: &str,
    secondary: &str,
) -> Result<HashMap<String, (&'static str, &'static str)>, Response> {
    if primary.is_empty() || secondary.is_empty() || primary == secondary {
        return Ok(HashMap::new());
    }
    let primary_param = params.len() + 1;
    let secondary_param = primary_param + 1;
    let tier_sql = format!(r#"{targets_sql}, probes AS MATERIALIZED (
            SELECT r.position,p.id,{PROBE_ONLINE} AS online,{PROBE_WINDOW} AS sample_window
            FROM (VALUES (1,${primary_param}::text),(2,${secondary_param}::text)) r(position,id)
            LEFT JOIN latency_probes p ON p.id::text=r.id AND p.mode='icmp'
          ) SELECT host(c.ip),COALESCE(o.country,NULLIF(g.country,''),c.country),
            COALESCE(o.region,g.location->>'region',''),COALESCE(o.city,g.location->>'city',''),p.online,
            COALESCE(l.checked_at > now()-make_interval(secs=>p.sample_window*2),false),l.success,l.delay_ms
          FROM dns_filtered c LEFT JOIN ip_location_overrides o ON o.ip=c.ip
          LEFT JOIN dns_ip_locations g ON g.ip=c.ip CROSS JOIN probes p LEFT JOIN LATERAL (
            SELECT success,delay_ms,checked_at FROM latency_probe_results
            WHERE probe_id=p.id AND ip=c.ip AND mode='icmp' AND tcp_port=0
              AND checked_at > now()-interval '30 days'
            ORDER BY checked_at DESC,id DESC LIMIT 1
          ) l ON true ORDER BY c.ip,p.position"#);
    let mut args = params.to_vec();
    args.extend([&primary as &(dyn ToSql + Sync), &secondary]);
    let rows = client.query(&tier_sql, &args).await.map_err(db_failure)?;
    let mut tiers = HashMap::new();
    for pair in rows.as_chunks::<2>().0 {
        let ip: String = pair[0].get(0);
        let threshold = ping_green_threshold(pair[0].get(1), pair[0].get(2), pair[0].get(3));
        let observations = pair.each_ref().map(|row| (row.get(4), row.get(5), row.get(6), row.get(7)));
        tiers.insert(ip, ping_dns_route(&observations, threshold));
    }
    Ok(tiers)
}

async fn dns_t1_ips(client: &tokio_postgres::Client, ips: &[String], primary: &str, secondary: &str) -> Result<Vec<String>, Response> {
    let targets = "WITH dns_filtered AS (SELECT t.ip,COALESCE(s.country,'') AS country FROM unnest($1::text[]::inet[]) t(ip) LEFT JOIN available_ip_snapshot s ON s.ip=t.ip)";
    let tiers = paired_ip_tiers(client, targets, &[&ips], primary, secondary).await?;
    Ok(tiers.into_iter().filter(|(_, tier)| *tier == "t1").map(|(ip, _)| ip).collect())
}

pub(crate) async fn dns_t1(State(state): State<AppState>, headers: HeaderMap, Json(ips): Json<Vec<std::net::Ipv4Addr>>) -> Response {
    if state.internal.is_empty() || headers.get("X-Internal-Auth").and_then(|value| value.to_str().ok()) != Some(state.internal.as_str()) {
        return StatusCode::UNAUTHORIZED.into_response();
    }
    let primary = std::env::var("PING_TIER_PRIMARY_PROBE_ID").unwrap_or_default();
    let secondary = std::env::var("PING_TIER_SECONDARY_PROBE_ID").unwrap_or_default();
    let client = match database(&state).await {
        Ok(client) => client,
        Err(response) => return response,
    };
    let ips = ips.iter().map(ToString::to_string).collect::<Vec<_>>();
    match dns_t1_ips(&client, &ips, &primary.trim().to_ascii_lowercase(), &secondary.trim().to_ascii_lowercase()).await {
        Ok(ips) => Json(ips).into_response(),
        Err(response) => response,
    }
}

pub(crate) async fn dns_routes(State(state): State<AppState>, headers: HeaderMap, Json(ips): Json<Vec<std::net::Ipv4Addr>>) -> Response {
    if state.internal.is_empty() || headers.get("X-Internal-Auth").and_then(|value| value.to_str().ok()) != Some(state.internal.as_str()) {
        return StatusCode::UNAUTHORIZED.into_response();
    }
    let primary = std::env::var("PING_TIER_PRIMARY_PROBE_ID").unwrap_or_default();
    let secondary = std::env::var("PING_TIER_SECONDARY_PROBE_ID").unwrap_or_default();
    let client = match database(&state).await {
        Ok(client) => client,
        Err(response) => return response,
    };
    let ips = ips.iter().map(ToString::to_string).collect::<Vec<_>>();
    let targets = "WITH dns_filtered AS (SELECT t.ip,COALESCE(s.country,'') AS country FROM unnest($1::text[]::inet[]) t(ip) LEFT JOIN available_ip_snapshot s ON s.ip=t.ip)";
    match paired_ip_routes(&client, targets, &[&ips], &primary.trim().to_ascii_lowercase(), &secondary.trim().to_ascii_lowercase()).await {
        Ok(routes) => Json(routes.into_iter().map(|(ip, (tier, line))| (ip, json!({"tier":tier,"line":line}))).collect::<HashMap<_, _>>()).into_response(),
        Err(response) => response,
    }
}

async fn dns_url_delays(client: &tokio_postgres::Client, ips: &[String], primary: &str, secondary: &str) -> Result<Value, Response> {
    let sql = format!(r#"WITH probes AS MATERIALIZED (
        SELECT r.role,p.id,{PROBE_ONLINE} AS online,{PROBE_WINDOW} AS sample_window
        FROM (VALUES ('unicom_ms',$2::text),('telecom_ms',$3::text)) r(role,id)
        JOIN latency_probes p ON p.id::text=r.id AND p.mode='icmp'
    ) SELECT host(t.ip),p.role,l.delay_ms FROM unnest($1::text[]::inet[]) t(ip)
      CROSS JOIN probes p JOIN LATERAL (
        SELECT success,delay_ms,checked_at FROM latency_probe_results
        WHERE probe_id=p.id AND ip=t.ip AND mode='icmp' AND tcp_port=0
          AND checked_at > now()-interval '30 days'
        ORDER BY checked_at DESC,id DESC LIMIT 1
      ) l ON true WHERE p.online AND l.success
        AND l.checked_at > now()-make_interval(secs=>p.sample_window*2)
        AND l.checked_at <= now() AND l.delay_ms>=0 AND l.delay_ms<'Infinity'::float8"#);
    let rows = client.query(&sql, &[&ips, &primary, &secondary]).await.map_err(db_failure)?;
    let mut result = json!({});
    for row in rows {
        let ip: String = row.get(0);
        let role: String = row.get(1);
        let delay: f64 = row.get(2);
        result[&ip][&role] = json!(delay);
    }
    Ok(result)
}

pub(crate) async fn dns_url_latency(State(state): State<AppState>, headers: HeaderMap, Json(ips): Json<Vec<std::net::Ipv4Addr>>) -> Response {
    if state.internal.is_empty() || headers.get("X-Internal-Auth").and_then(|value| value.to_str().ok()) != Some(state.internal.as_str()) {
        return StatusCode::UNAUTHORIZED.into_response();
    }
    let primary = std::env::var("PING_TIER_PRIMARY_PROBE_ID").unwrap_or_default();
    let secondary = std::env::var("PING_TIER_SECONDARY_PROBE_ID").unwrap_or_default();
    let client = match database(&state).await {
        Ok(client) => client,
        Err(response) => return response,
    };
    let ips = ips.iter().map(ToString::to_string).collect::<Vec<_>>();
    match dns_url_delays(&client, &ips, &primary.trim().to_ascii_lowercase(), &secondary.trim().to_ascii_lowercase()).await {
        Ok(delays) => Json(delays).into_response(),
        Err(response) => response,
    }
}

fn ping_green_threshold(country: &str, region: &str, city: &str) -> f64 {
    match country.trim().to_ascii_uppercase().as_str() {
        "HK" | "MO" => 50.0, "TW" => 60.0, "JP" | "KR" => 70.0, "SG" => 80.0,
        "MY" | "TH" | "VN" | "PH" | "ID" | "KH" | "LA" | "MM" | "BN" | "TL" => 100.0,
        "US" => {
            #[derive(serde::Deserialize)]
            struct RegionRule { place: String, region: String, green: f64 }
            static RULES: std::sync::LazyLock<Vec<(regex::Regex, regex::Regex, f64)>> = std::sync::LazyLock::new(|| {
                serde_json::from_str::<Vec<RegionRule>>(include_str!("../../../../src/lib/latency-us-regions.json"))
                    .expect("US latency rules").into_iter().map(|rule| {
                        (regex::RegexBuilder::new(&rule.place).unicode(false).build().expect("US place rule"),
                         regex::Regex::new(&rule.region).expect("US region rule"), rule.green)
                    }).collect()
            });
            let place = format!("{region} {city}").to_lowercase();
            let code = region.trim().to_lowercase();
            RULES.iter().find(|(pattern, region, _)| pattern.is_match(&place) || region.is_match(&code)).map_or(160.0, |rule| rule.2)
        }
        _ => 200.0,
    }
}

fn ping_tier(probes: &[(bool, bool, Option<bool>, Option<f64>)], threshold: f64) -> &'static str {
    if probes.len() != 2 || probes.iter().any(|(online, fresh, success, delay)| !online || !fresh || success.is_none() || (*success == Some(true) && !delay.is_some_and(|value| value.is_finite() && value >= 0.0))) {
        return "unknown";
    }
    let passed = probes.iter().filter(|(_, _, success, delay)| *success == Some(true) && delay.is_some_and(|value| value <= threshold)).count();
    match passed {
        2 => "t1", 1 => "t2", _ if probes.iter().all(|(_, _, success, _)| *success == Some(false)) => "unreachable", _ => "slow",
    }
}

fn ping_dns_route(probes: &[(bool, bool, Option<bool>, Option<f64>)], threshold: f64) -> (&'static str, &'static str) {
    let tier = ping_tier(probes, threshold);
    let line = match tier {
        "t1" => "default_view",
        "t2" if probes[0].2 == Some(true) && probes[0].3.is_some_and(|delay| delay <= threshold) => "Liantong",
        "t2" => "Dianxin",
        _ => "",
    };
    (tier, line)
}

#[cfg(test)]
mod ping_tier_tests {
    use super::{available_ip_data_for_pair, dns_t1_ips, dns_url_delays, ping_green_threshold, ping_tier, ping_dns_route, paired_ip_routes};
    use serde_json::json;

    #[test]
    fn grades_fresh_icmp_results() {
        let fast = (true, true, Some(true), Some(50.0));
        let slow = (true, true, Some(true), Some(51.0));
        let failed = (true, true, Some(false), Some(0.0));
        assert_eq!(ping_tier(&[fast, fast], 50.0), "t1");
        assert_eq!(ping_tier(&[slow, fast], 50.0), "t2");
        assert_eq!(ping_tier(&[fast, failed], 50.0), "t2");
        assert_eq!(ping_tier(&[slow, failed], 50.0), "slow");
        assert_eq!(ping_tier(&[failed, failed], 50.0), "unreachable");
        assert_eq!(ping_tier(&[fast, (false, true, Some(false), None)], 50.0), "unknown");
        assert_eq!(ping_tier(&[fast, (true, false, Some(false), None)], 50.0), "unknown");
        assert_eq!(ping_tier(&[slow, fast], 80.0), "t1");
        assert_eq!(ping_dns_route(&[fast, fast], 50.0), ("t1", "default_view"));
        assert_eq!(ping_dns_route(&[fast, slow], 50.0), ("t2", "Liantong"));
        assert_eq!(ping_dns_route(&[slow, fast], 50.0), ("t2", "Dianxin"));
        assert_eq!(ping_dns_route(&[failed, failed], 50.0), ("unreachable", ""));
        assert_eq!(ping_dns_route(&[fast, (false, true, Some(true), Some(1.0))], 50.0), ("unknown", ""));
        assert_eq!(ping_green_threshold("US", "WA", ""), 160.0);
        assert_eq!(ping_green_threshold("US", "", "芝加哥"), 180.0);
        assert_eq!(ping_green_threshold("US", "", "Newark"), 200.0);
    }

    #[tokio::test]
    async fn counts_all_filtered_ips_with_fixed_roles_across_pages() {
        let Ok(dsn) = std::env::var("TEST_DATABASE_URL") else { return; };
        let config: tokio_postgres::Config = dsn.parse().unwrap();
        assert!(config.get_dbname().is_some_and(|name| name.ends_with("_test")));
        let (client, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
        tokio::spawn(connection);
        client.batch_execute(r#"
            CREATE TEMP TABLE available_ip_snapshot (LIKE public.available_ip_snapshot INCLUDING DEFAULTS);
            CREATE TEMP TABLE latency_probes (LIKE public.latency_probes INCLUDING DEFAULTS);
            CREATE TEMP TABLE latency_probe_results (LIKE public.latency_probe_results INCLUDING DEFAULTS INCLUDING IDENTITY);
            INSERT INTO latency_probes(id,name,token_hash,last_seen,heartbeat_at) VALUES
                ('00000000-0000-4000-8000-000000000001','Home',decode('01','hex'),now(),now()),
                ('00000000-0000-4000-8000-000000000002','PC',decode('02','hex'),now(),now());
            INSERT INTO available_ip_snapshot(ip,country)
            SELECT ('198.19.70.'||n)::inet,CASE WHEN n=24 THEN 'JP' ELSE 'HK' END FROM generate_series(1,24) n;
            INSERT INTO latency_probe_results(probe_id,ip,delay_ms,success,checked_at)
            SELECT p.id,s.ip,CASE WHEN host(s.ip)='198.19.70.21' AND p.name='PC' THEN 51 ELSE 50 END,
                host(s.ip)<>'198.19.70.22',
                CASE WHEN host(s.ip)='198.19.70.23' AND p.name='PC' THEN now()-interval '1 day' ELSE now() END
            FROM available_ip_snapshot s CROSS JOIN latency_probes p;
        "#).await.unwrap();
        let primary = "00000000-0000-4000-8000-000000000001";
        let secondary = "00000000-0000-4000-8000-000000000002";
        let (items, total, page, _, meta) = available_ip_data_for_pair(&client, "region=HK&page=2", primary, secondary).await.unwrap();
        assert_eq!((total, page), (23, 2));
        assert_eq!(meta["tierCounts"], json!({"t1":20,"t2":1,"unreachable":1,"slow":0,"unknown":1}));
        assert_eq!(items[0]["probe_tier"], "t2");
        assert_eq!(items[1]["probe_tier"], "unreachable");
        assert_eq!(items[2]["probe_tier"], "unknown");
        let targets = ["198.19.70.20", "198.19.70.21", "198.19.70.22", "198.19.70.23"].map(str::to_string);
        assert_eq!(dns_t1_ips(&client, &targets, primary, secondary).await.unwrap(), ["198.19.70.20"]);
        assert!(dns_t1_ips(&client, &targets, primary, primary).await.unwrap().is_empty());
        let target_sql = "WITH dns_filtered AS (SELECT ip,country FROM available_ip_snapshot WHERE ip=ANY($1::text[]::inet[]))";
        let routes = paired_ip_routes(&client, target_sql, &[&targets.as_slice()], primary, secondary).await.unwrap();
        assert_eq!(routes["198.19.70.20"], ("t1", "default_view"));
        assert_eq!(routes["198.19.70.21"], ("t2", "Liantong"));
        assert_eq!(routes["198.19.70.23"], ("unknown", ""));
        let delays = dns_url_delays(&client, &targets, primary, secondary).await.unwrap();
        assert_eq!(delays["198.19.70.21"], json!({"telecom_ms":51.0,"unicom_ms":50.0}));
        assert!(delays.get("198.19.70.22").is_none());
        assert_eq!(delays["198.19.70.23"], json!({"unicom_ms":50.0}));
        client.execute("DELETE FROM available_ip_snapshot WHERE ip='198.19.70.20'", &[]).await.unwrap();
        assert_eq!(dns_t1_ips(&client, &targets, primary, secondary).await.unwrap(), ["198.19.70.20"]);
        client.execute("INSERT INTO available_ip_snapshot(ip,country) VALUES('198.19.70.20','HK')", &[]).await.unwrap();
        client.execute("UPDATE latency_probes SET enabled=false WHERE name='PC'", &[]).await.unwrap();
        assert!(dns_t1_ips(&client, &targets, primary, secondary).await.unwrap().is_empty());
        let delays = dns_url_delays(&client, &targets, primary, secondary).await.unwrap();
        assert_eq!(delays["198.19.70.20"], json!({"unicom_ms":50.0}));
        client.execute("UPDATE latency_probes SET enabled=true,last_seen=now()-interval '1 day' WHERE name='PC'", &[]).await.unwrap();
        assert_eq!(dns_url_delays(&client, &targets, primary, secondary).await.unwrap(), delays);
        client.execute("UPDATE latency_probes SET enabled=false WHERE name='PC'", &[]).await.unwrap();
        let (_, _, _, _, meta) = available_ip_data_for_pair(&client, "region=HK", primary, secondary).await.unwrap();
        assert_eq!(meta["tierProbes"][1]["status"], "disabled");
        assert_eq!(meta["tierCounts"]["unknown"], 23);
        client.batch_execute("CREATE TEMP TABLE dns_settings(id boolean,config jsonb,requested text,next_run_at timestamptz); INSERT INTO dns_settings VALUES(true,'{}','sync',now())").await.unwrap();
        let raw = json!({"provider":"huawei","domain":"cdn.951106.xyz"}).to_string();
        client.execute(super::SAVE_DNS_CONFIG_SQL, &[&raw, &300_i64]).await.unwrap();
        let row = client.query_one("SELECT config->>'provider',requested,extract(epoch FROM next_run_at-now())::bigint FROM dns_settings WHERE id", &[]).await.unwrap();
        assert_eq!(row.get::<_, String>(0), "huawei");
        assert_eq!(row.get::<_, String>(1), "");
        assert!((299..=300).contains(&row.get::<_, i64>(2)));
    }
}

async fn available_ip_dns_map(
    client: &tokio_postgres::Client,
    ips: &[String],
) -> Result<HashMap<String, (String, String)>, Response> {
    let mut statuses = HashMap::new();
    for ip in ips {
        statuses.insert(ip.clone(), ("unknown".to_string(), "unknown".to_string()));
    }
    let row = client
        .query_opt(
            "SELECT config::text,COALESCE((SELECT report::text FROM dns_sync_runs WHERE report->>'mode'='sync' ORDER BY id DESC LIMIT 1),'{}') FROM dns_settings WHERE id",
            &[],
        )
        .await
        .map_err(db_failure)?;
    let Some(row) = row else {
        return Ok(statuses);
    };
    let config_text: String = row.get(0);
    let report_text: String = row.get(1);
    let config: Value = serde_json::from_str(&config_text).unwrap_or_else(|_| json!({}));
    let enabled = config
        .get("enabled")
        .and_then(Value::as_bool)
        .unwrap_or(false);
    let website_enabled = config
        .get("website_enabled")
        .and_then(Value::as_bool)
        .unwrap_or(false);
    let domain = config
        .get("domain")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let node_default = if enabled { "unknown" } else { "disabled" }.to_string();
    let url_default = if website_enabled { "unknown" } else { "disabled" }.to_string();
    for status in statuses.values_mut() {
        status.0 = node_default.clone();
        status.1 = url_default.clone();
    }
    let report: Value = serde_json::from_str(&report_text).unwrap_or_else(|_| json!({}));
    let report_domain = report
        .get("domain")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    if report.get("mode").and_then(Value::as_str) != Some("sync")
        || domain.is_empty()
        || report_domain != domain
    {
        return Ok(statuses);
    }
    let report_error = report.get("error").and_then(Value::as_str).unwrap_or("");
    for status in statuses.values_mut() {
        status.0 = if report_error.is_empty() {
            "not_synced"
        } else {
            "unknown"
        }
        .to_string();
        status.1 = if report_error.is_empty() {
            "not_synced"
        } else {
            "unknown"
        }
        .to_string();
    }
    let url_name = format!("url.{domain}");
    if let Some(records) = report.get("records").and_then(Value::as_array) {
        for record in records {
            if record.get("type").and_then(Value::as_str) != Some("A") {
                continue;
            }
            let name = record.get("name").and_then(Value::as_str).unwrap_or("");
            let url_record = name.eq_ignore_ascii_case(&url_name);
            let applied = record
                .get("applied")
                .and_then(Value::as_bool)
                .unwrap_or(false);
            let values = record
                .get(if applied { "desired" } else { "current" })
                .and_then(Value::as_array);
            if let Some(values) = values {
                for value in values {
                    if let Some(ip) = value.as_str() {
                        if let Some((node, url)) = statuses.get_mut(ip) {
                            if url_record {
                                url.clear();
                                url.push_str("synced");
                            } else {
                                node.clear();
                                node.push_str("synced");
                            }
                        }
                    }
                }
            }
        }
    }
    Ok(statuses)
}

async fn available_ips(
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
    match available_ip_data(&client, uri.query().unwrap_or("")).await {
        Ok((items, total, page, size, meta)) => {
            let mut response = page_headers(Json(items), total, page, size);
            if let Ok(value) = HeaderValue::from_str(&BASE64.encode(meta.to_string())) {
                response.headers_mut().insert("x-list-meta", value);
            }
            response
        }
        Err(response) => response,
    }
}

async fn ip_location(
    State(state): State<AppState>,
    OriginalUri(uri): OriginalUri,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    let raw = query_value(uri.query().unwrap_or(""), "ip");
    let Ok(ip) = raw.parse::<std::net::Ipv4Addr>() else {
        return error(StatusCode::BAD_REQUEST, "请输入公网 IP 地址");
    };
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let row = client
        .query_opt(
            "SELECT COALESCE(o.country,l.country,''),COALESCE(o.region,''),COALESCE(o.city,''),COALESCE(l.location,'{}'::jsonb)::text FROM (SELECT $1::text::inet AS ip) q LEFT JOIN ip_location_overrides o ON o.ip=q.ip LEFT JOIN dns_ip_locations l ON l.ip=q.ip",
            &[&ip.to_string()],
        )
        .await;
    match row {
        Ok(Some(row)) => {
            let (country, region, city, location): (String, String, String, String) =
                (row.get(0), row.get(1), row.get(2), row.get(3));
            if !country.is_empty() {
                if let Ok(value) = serde_json::from_str::<Value>(&location) {
                    if value.get("status").is_some() {
                        return Json(value).into_response();
                    }
                }
                return Json(json!({"status": "consensus", "country": country, "region": region, "city": city}))
                    .into_response();
            }
            Json(json!({"status": "unavailable", "country": "", "region": "", "city": ""})).into_response()
        }
        Ok(None) => Json(json!({"status": "unavailable", "country": "", "region": "", "city": ""})).into_response(),
        Err(err) => db_failure(err),
    }
}

async fn save_ip_location(
    State(state): State<AppState>,
    OriginalUri(uri): OriginalUri,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    let raw = query_value(uri.query().unwrap_or(""), "ip");
    let Ok(ip) = raw.parse::<std::net::Ipv4Addr>() else {
        return error(StatusCode::BAD_REQUEST, "请输入公网 IP 地址");
    };
    let input: Value = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::BAD_REQUEST, "请求格式错误，请检查字段类型和内容"),
    };
    let country = input.get("country").and_then(Value::as_str).unwrap_or("").trim().to_uppercase();
    let region = input.get("region").and_then(Value::as_str).unwrap_or("").trim();
    let city = input.get("city").and_then(Value::as_str).unwrap_or("").trim();
    if country.len() != 2 || region.chars().count() > 200 || city.chars().count() > 200 {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "请选择有效的国家或地区，省市信息最多 200 字节");
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    match client
        .execute(
            "INSERT INTO ip_location_overrides(ip,country,region,city) VALUES($1::text::inet,$2,$3,$4) ON CONFLICT(ip) DO UPDATE SET country=excluded.country,region=excluded.region,city=excluded.city,updated_at=now()",
            &[&ip.to_string(), &country, &region, &city],
        )
        .await
    {
        Ok(_) => Json(json!({"status":"manual","source":"人工纠正","country":country,"region":region,"city":city})).into_response(),
        Err(err) => db_failure(err),
    }
}

async fn delete_ip_location(
    State(state): State<AppState>,
    OriginalUri(uri): OriginalUri,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    let raw = query_value(uri.query().unwrap_or(""), "ip");
    let Ok(ip) = raw.parse::<std::net::Ipv4Addr>() else {
        return error(StatusCode::BAD_REQUEST, "请输入公网 IP 地址");
    };
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    match client.execute("DELETE FROM ip_location_overrides WHERE ip=$1::text::inet", &[&ip.to_string()]).await {
        Ok(_) => Json(json!({"status": "unavailable", "country": "", "region": "", "city": ""})).into_response(),
        Err(err) => db_failure(err),
    }
}

async fn ip_locations(
    State(state): State<AppState>,
    OriginalUri(uri): OriginalUri,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    let ips: Vec<String> = uri
        .query()
        .unwrap_or("")
        .split('&')
        .filter_map(|part| part.split_once('='))
        .filter(|(key, _)| *key == "ip")
        .filter_map(|(_, value)| url_decode(value).parse::<std::net::Ipv4Addr>().ok().map(|ip| ip.to_string()))
        .collect();
    if ips.is_empty() {
        return Json(json!([])).into_response();
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let sql = "SELECT COALESCE(json_agg(t),'[]'::json)::text FROM (SELECT host(q.ip::inet) AS ip,CASE WHEN o.ip IS NULL AND COALESCE(l.country,'')='' THEN NULL ELSE json_build_object('status',CASE WHEN o.ip IS NOT NULL THEN 'manual' ELSE COALESCE(l.location->>'status','consensus') END,'country',COALESCE(o.country,l.country,''),'region',COALESCE(o.region,l.location->>'region',''),'city',COALESCE(o.city,l.location->>'city','')) END AS location FROM unnest($1::text[]) AS q(ip) LEFT JOIN ip_location_overrides o ON o.ip=q.ip::inet LEFT JOIN dns_ip_locations l ON l.ip=q.ip::inet ORDER BY host(q.ip::inet)) t";
    match json_rows(&client, sql, &[&ips]).await {
        Ok(items) => Json(items).into_response(),
        Err(response) => response,
    }
}

// ---------------------------------------------------------------------------
// DNS policy API and plan-queue
// ---------------------------------------------------------------------------

fn env_nonempty(key: &str) -> bool {
    std::env::var(key).map(|v| !v.is_empty()).unwrap_or(false)
}

fn dns_provider_name(config: &Value) -> &str {
    match config.get("provider").and_then(Value::as_str).unwrap_or("") {
        "cloudflare" => "cloudflare",
        _ => "huawei",
    }
}

fn dns_credentials_ready(provider: &str) -> bool {
    match provider {
        "cloudflare" => {
            env_nonempty("CLOUDFLARE_API_TOKEN")
                || (env_nonempty("CLOUDFLARE_EMAIL") && env_nonempty("CLOUDFLARE_API_KEY"))
        }
        _ => env_nonempty("HUAWEICLOUD_SDK_AK") && env_nonempty("HUAWEICLOUD_SDK_SK"),
    }
}

async fn get_dns(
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
    let row = client
        .query_one(
            "SELECT config::text,running,requested,next_run_at::text,report::text FROM dns_settings WHERE id",
            &[],
        )
        .await;
    let (config, running, requested, next_run, report): (String, bool, String, String, String) =
        match row {
            Ok(row) => (row.get(0), row.get(1), row.get(2), row.get(3), row.get(4)),
            Err(err) => return db_failure(err),
        };
    let config: Value = serde_json::from_str(&config).unwrap_or_else(|_| json!({}));
    let mut report: Value = serde_json::from_str(&report).unwrap_or_else(|_| json!({}));
    if query_value(uri.query().unwrap_or(""), "summary") == "1" {
        if let Value::Object(map) = &mut report {
            let count = map
                .get("candidates")
                .and_then(Value::as_array)
                .map(|items| items.len())
                .unwrap_or(0);
            map.remove("records");
            map.remove("candidates");
            map.insert("candidate_count".into(), json!(count));
        }
    }
    let history = if query_value(uri.query().unwrap_or(""), "summary") == "1" {
        json!([])
    } else {
        let sql = "SELECT COALESCE(json_agg(h),'[]'::json)::text FROM (SELECT id,started_at,report FROM dns_sync_runs ORDER BY id DESC LIMIT 10) h";
        match json_rows(&client, sql, &[]).await {
            Ok(value) => value,
            Err(response) => return response,
        }
    };
    let credentials_ready = dns_credentials_ready(dns_provider_name(&config));
    Json(json!({
        "config": config,
        "credentials_ready": credentials_ready,
        "running": running,
        "requested": requested,
        "next_run_at": next_run,
        "report": report,
        "history": history,
    }))
    .into_response()
}

const SAVE_DNS_CONFIG_SQL: &str = "UPDATE dns_settings SET config=$1::text::jsonb,requested='',next_run_at=now()+make_interval(secs=>$2::bigint::double precision) WHERE id";

async fn save_dns(State(state): State<AppState>, headers: HeaderMap, body: Bytes) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    let config: Value = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::BAD_REQUEST, "请求格式错误，请检查字段类型和内容"),
    };
    if !matches!(
        config.get("provider").and_then(Value::as_str).unwrap_or("huawei"),
        "huawei" | "cloudflare"
    ) {
        return error(
            StatusCode::UNPROCESSABLE_ENTITY,
            "DNS 服务商只能是 huawei 或 cloudflare",
        );
    }
    let interval = config
        .get("interval_seconds")
        .and_then(Value::as_i64)
        .filter(|value| (60..=86400).contains(value))
        .unwrap_or(300);
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let raw = match serde_json::to_string(&config) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::BAD_REQUEST, "请求格式错误，请检查字段类型和内容"),
    };
    match client
        .execute(
            SAVE_DNS_CONFIG_SQL,
            &[&raw, &interval],
        )
        .await
    {
        Ok(_) => Json(json!({"ok": true})).into_response(),
        Err(err) => db_failure(err),
    }
}

async fn request_dns(
    State(state): State<AppState>,
    axum::extract::Path(mode): axum::extract::Path<String>,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if mode != "preview" && mode != "sync" {
        return error(StatusCode::NOT_FOUND, "未知 DNS 操作");
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let provider: String = match client
        .query_one(
            "SELECT COALESCE(config->>'provider','huawei') FROM dns_settings WHERE id",
            &[],
        )
        .await
    {
        Ok(row) => row.get(0),
        Err(err) => return db_failure(err),
    };
    if !dns_credentials_ready(&provider) {
        let message = if provider == "cloudflare" {
            "请先在服务器配置 CLOUDFLARE_API_TOKEN（或 CLOUDFLARE_EMAIL + CLOUDFLARE_API_KEY）并重启服务"
        } else {
            "请先在服务器配置华为云 AK/SK 并重启服务"
        };
        return error(StatusCode::UNPROCESSABLE_ENTITY, message);
    }
    match client
        .execute(
            "UPDATE dns_settings SET requested=$1 WHERE id AND requested=''",
            &[&mode],
        )
        .await
    {
        Ok(0) => error(StatusCode::CONFLICT, "DNS 任务已排队，请等待完成"),
        Ok(_) => (StatusCode::ACCEPTED, Json(json!({"ok": true}))).into_response(),
        Err(err) => db_failure(err),
    }
}

async fn dns_items(
    State(state): State<AppState>,
    axum::extract::Path(kind): axum::extract::Path<String>,
    OriginalUri(uri): OriginalUri,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if !matches!(kind.as_str(), "records" | "candidates" | "history") {
        return error(StatusCode::NOT_FOUND, "列表不存在");
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    dns_items_response(&client, &kind, uri.query().unwrap_or("")).await
}

async fn dns_items_data(
    client: &tokio_postgres::Client,
    kind: &str,
    uri: &str,
) -> Result<(Value, i64, i64, i64), Response> {
    let page = page_number(uri)?;
    let (count_sql, data_sql): (String, String) = if kind == "history" {
        (
            "SELECT count(*) FROM dns_sync_runs".into(),
            "SELECT COALESCE(json_agg(h),'[]'::json)::text FROM (SELECT id,started_at,report-'records'-'candidates' AS report FROM dns_sync_runs ORDER BY id DESC LIMIT $1 OFFSET $2) h".into(),
        )
    } else {
        let source = format!(
            " FROM dns_settings CROSS JOIN LATERAL jsonb_array_elements(COALESCE(report->'{kind}','[]'::jsonb)) WITH ORDINALITY AS e(value,ord) WHERE id"
        );
        (
            format!("SELECT count(*){source}"),
            format!("SELECT COALESCE(jsonb_agg(value ORDER BY ord),'[]'::jsonb)::text FROM (SELECT value,ord{source} ORDER BY ord LIMIT $1 OFFSET $2) selected"),
        )
    };
    let total = count(client, &count_sql, &[]).await?;
    let page = normalized_page(page, total, 50);
    let items = json_rows(client, &data_sql, &[&50i64, &page_offset(page, 50)]).await?;
    Ok((items, total, page, 50))
}

async fn dns_items_response(client: &tokio_postgres::Client, kind: &str, uri: &str) -> Response {
    match dns_items_data(client, kind, uri).await {
        Ok((items, total, page, size)) => page_headers(Json(items), total, page, size),
        Err(response) => response,
    }
}

// ---------------------------------------------------------------------------
// Scan queue and durable round history
// ---------------------------------------------------------------------------

use redis::AsyncCommands;

const SCAN_TTL_SECONDS: u64 = 24 * 60 * 60;

async fn redis_connection(state: &AppState) -> Result<redis::aio::MultiplexedConnection, Response> {
    let Some(redis) = state.redis.clone() else {
        return Err(error(StatusCode::SERVICE_UNAVAILABLE, "任务服务暂时不可用"));
    };
    redis
        .get_multiplexed_async_connection()
        .await
        .map_err(|_| error(StatusCode::SERVICE_UNAVAILABLE, "任务服务暂时不可用"))
}

fn share_is_grpc(raw: &str) -> bool {
    let query = raw.split_once('?').map(|(_, query)| query).unwrap_or("");
    query
        .split('&')
        .any(|pair| pair == "type=grpc" || pair == "type%3Dgrpc")
}

fn parse_asn_scan_cidrs(input: &Value, limit: usize) -> Result<Vec<String>, Response> {
    if input.get("network_ids").is_some() {
        return Err(error(StatusCode::GONE, "旧网段管理已下线，请从 ASN 已勾选地区选择网段"));
    }
    let Some(items) = input.get("cidrs").and_then(Value::as_array).filter(|items| !items.is_empty() && items.len() <= limit) else {
        return Err(error(StatusCode::UNPROCESSABLE_ENTITY, &format!("请选择 1–{limit} 个 ASN 地区网段")));
    };
    let mut cidrs = BTreeSet::new();
    for item in items {
        let Some(cidr) = item.as_str().and_then(crate::asn::normalize_v4_prefix) else {
            return Err(error(StatusCode::UNPROCESSABLE_ENTITY, "地区网段格式无效，仅支持 IPv4 CIDR"));
        };
        cidrs.insert(cidr);
    }
    Ok(cidrs.into_iter().collect())
}

async fn selected_asn_scan_cidrs(client: &tokio_postgres::Client, input: &Value, limit: usize) -> Result<Vec<String>, Response> {
    let cidrs = parse_asn_scan_cidrs(input, limit)?;
    let valid: bool = client.query_one(
        "SELECT NOT EXISTS(SELECT 1 FROM unnest($1::text[]) AS r(cidr) WHERE NOT EXISTS(\
         SELECT 1 FROM asn_prefixes p JOIN asns a ON a.id=p.asn_id \
         WHERE p.prefix >>= r.cidr::cidr AND p.country=ANY(a.region_countries)))",
        &[&cidrs],
    ).await.map_err(db_failure)?.get(0);
    if !valid {
        return Err(error(StatusCode::UNPROCESSABLE_ENTITY, "所选网段不完全属于 ASN 当前勾选的地区，请刷新后重选"));
    }
    Ok(cidrs)
}

async fn start_scan(State(state): State<AppState>, headers: HeaderMap, body: Bytes) -> Response {
    let user = match authenticate(&state, &headers).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let input: Value = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::BAD_REQUEST, "请求格式错误，请检查字段类型和内容"),
    };
    let node_id = input.get("node_id").and_then(Value::as_str).unwrap_or("");
    if !valid_uuid(node_id) {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "请选择检测节点");
    }
    let incremental = input.get("incremental").and_then(Value::as_bool).unwrap_or(false);
    let interval = input.get("interval_minutes").and_then(Value::as_i64).unwrap_or(0);
    if interval != 0 {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "ASN 地区测试仅支持单次检测");
    }
    let timeout = input.get("timeout_ms").and_then(Value::as_i64).unwrap_or(5000);
    if !(1000..=15000).contains(&timeout) {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "超时范围 1000–15000 毫秒");
    }
    let url = input.get("url").and_then(Value::as_str).unwrap_or("").trim();
    let Ok(parsed) = url::Url::parse(url) else {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "检测网址需为有效的 HTTP/HTTPS 地址，不含账号和片段");
    };
    if (parsed.scheme() != "http" && parsed.scheme() != "https")
        || parsed.host_str().is_none()
        || parsed.username() != ""
        || parsed.password().is_some()
        || parsed.fragment().is_some()
        || url.len() > 2048
    {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "检测网址需为有效的 HTTP/HTTPS 地址，不含账号和片段");
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let cidrs = match selected_asn_scan_cidrs(&client, &input, 1024).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let node = client
        .query_opt(
            "SELECT share_uri,name FROM nodes WHERE id=$1::text::uuid AND enabled AND share_uri<>''",
            &[&node_id],
        )
        .await;
    let (share, node_name): (String, String) = match node {
        Ok(Some(row)) => (row.get(0), row.get(1)),
        Ok(None) => return error(StatusCode::UNPROCESSABLE_ENTITY, "节点不存在或已停用"),
        Err(err) => return db_failure(err),
    };
    let (scheme, _) = share.split_once("://").unwrap_or(("", ""));
    let protocol = if scheme == "vless" && share_is_grpc(&share) {
        "vless/grpc".to_string()
    } else if scheme == "trojan" && share_is_grpc(&share) {
        "trojan/grpc".to_string()
    } else {
        String::new()
    };
    if protocol.is_empty() {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "连通性检测仅使用 gRPC 节点，结果供所有协议共用");
    }
    let mut connection = match redis_connection(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let mut id_bytes = [0u8; 16];
    rand::thread_rng().fill_bytes(&mut id_bytes);
    let id = id_bytes.iter().map(|byte| format!("{byte:02x}")).collect::<String>();
    let started_at = chrono::Utc::now();
    let scan_input = json!({
        "incremental": incremental,
        "node_id": node_id,
        "cidrs": &cidrs,
        "url": url,
        "timeout_ms": timeout,
        "concurrency": 300,
    });
    let job = json!({
        "id": id,
        "input": scan_input,
        "protocol": protocol,
        "round": 1,
        "scope": if incremental { "incremental" } else { "full" },
        "started_at": started_at,
        "user_id": user.id,
        "node_name": node_name,
        "url": url,
        "cidrs": cidrs,
        "queued": true,
        "status": "queued",
        "total": 0,
        "completed": 0,
        "success": 0,
        "results": [],
        "updated_at": started_at,
    });
    let data = serde_json::to_string(&job).unwrap_or_default();
    let job_key = format!("ipfilter:scan:job:{id}");
    let stored: Result<(), redis::RedisError> = connection.set_ex(&job_key, &data, SCAN_TTL_SECONDS).await;
    if stored.is_err() {
        return error(StatusCode::SERVICE_UNAVAILABLE, "任务保存失败，请重试");
    }
    let queued = client
        .execute("INSERT INTO engine_jobs(job_id,kind) VALUES($1,'node_scan')", &[&id])
        .await;
    if let Err(err) = queued {
        let _: Result<(), _> = redis::cmd("DEL").arg(&job_key).query_async(&mut connection).await;
        return db_failure(err);
    }
    (StatusCode::ACCEPTED, Json(job)).into_response()
}

async fn scan_snapshot(state: &AppState, id: &str) -> Result<Option<Value>, Response> {
    let mut connection = redis_connection(state).await?;
    let data: Option<String> = connection
        .get(format!("ipfilter:scan:job:{id}"))
        .await
        .map_err(|_| error(StatusCode::SERVICE_UNAVAILABLE, "任务服务暂时不可用"))?;
    match data {
        Some(value) => serde_json::from_str(&value)
            .map(Some)
            .map_err(|_| error(StatusCode::SERVICE_UNAVAILABLE, "任务快照无法解析")),
        None => Ok(None),
    }
}

async fn latest_scan(
    State(state): State<AppState>,
    headers: HeaderMap,
) -> Response {
    let user = match authenticate(&state, &headers).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let mut connection = match redis_connection(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let id: Option<String> = connection
        .get(format!("ipfilter:scan:latest:{}", user.id))
        .await
        .ok()
        .flatten();
    let Some(id) = id else {
        return Json(Value::Null).into_response();
    };
    match scan_snapshot(&state, &id).await {
        Ok(Some(job)) if matches!(job.get("status").and_then(Value::as_str), Some("running") | Some("waiting")) => {
            Json(job).into_response()
        }
        Ok(_) => Json(Value::Null).into_response(),
        Err(response) => response,
    }
}

async fn get_scan(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if id.len() != 32 || !id.chars().all(|c| c.is_ascii_hexdigit()) {
        return error(StatusCode::NOT_FOUND, "任务不存在或已过期");
    }
    match scan_snapshot(&state, &id).await {
        Ok(Some(job)) => Json(job).into_response(),
        Ok(None) => error(StatusCode::NOT_FOUND, "任务不存在或已过期"),
        Err(response) => response,
    }
}

async fn cancel_scan(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    if id.len() != 32 || !id.chars().all(|c| c.is_ascii_hexdigit()) {
        return error(StatusCode::NOT_FOUND, "任务不存在或已过期");
    }
    let mut connection = match redis_connection(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let cancel_key = format!("ipfilter:scan:job:{id}:cancel");
    if connection.set_ex::<_, _, ()>(&cancel_key, "1", SCAN_TTL_SECONDS).await.is_err() {
        return error(StatusCode::SERVICE_UNAVAILABLE, "任务服务暂时不可用");
    }
    (StatusCode::ACCEPTED, Json(json!({"ok": true}))).into_response()
}

pub async fn scan_records_list(state: &AppState, headers: &HeaderMap, uri: &str) -> Response {
    let user = match authenticate(state, headers).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let client = match database(state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let search = query_value(uri, "search");
    let protocol = query_value(uri, "protocol");
    let page = match page_number(uri) {
        Ok(value) => value,
        Err(response) => return response,
    };
    let count_sql = "SELECT count(*) FROM node_scan_rounds WHERE ($1='' OR position(lower($1) in lower(node_name||' '||url||' '||protocol))>0) AND ($2='' OR protocol=$2)";
    let total = match count(&client, count_sql, &[&search, &protocol]).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let page = normalized_page(page, total, 20);
    let sql = "SELECT COALESCE(json_agg(t),'[]'::json)::text FROM (SELECT id::text,job_id,round,protocol,node_name,scope,url,cidrs,input,started_at,finished_at,total,completed,success,CASE WHEN status='running' AND updated_at < now()-interval '60 seconds' THEN 'interrupted' ELSE status END AS status,error,NULL::jsonb AS results,updated_at,false AS live FROM node_scan_rounds WHERE ($1='' OR position(lower($1) in lower(node_name||' '||url||' '||protocol))>0) AND ($2='' OR protocol=$2) ORDER BY started_at DESC,id DESC LIMIT $3 OFFSET $4) t";
    let items = match json_rows(&client, sql, &[&search, &protocol, &20i64, &page_offset(page, 20)]).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let active = {
        let mut connection = redis_connection(state).await.ok();
        if let Some(connection) = connection.as_mut() {
            let id: Option<String> = connection
                .get(format!("ipfilter:scan:latest:{}", user.id))
                .await
                .ok()
                .flatten();
            if let Some(id) = id {
                match scan_snapshot(state, &id).await {
                    Ok(Some(job)) if matches!(job.get("status").and_then(Value::as_str), Some("running") | Some("waiting")) => Some(json!({
                        "job_id": job.get("id").cloned().unwrap_or(Value::Null),
                        "protocol": job.get("protocol").cloned().unwrap_or(Value::Null),
                        "node_name": job.get("node_name").cloned().unwrap_or(Value::Null),
                        "round": job.get("round").cloned().unwrap_or(Value::Null),
                        "status": job.get("status").cloned().unwrap_or(Value::Null),
                        "total": job.get("total").cloned().unwrap_or(Value::Null),
                        "completed": job.get("completed").cloned().unwrap_or(Value::Null),
                        "success": job.get("success").cloned().unwrap_or(Value::Null),
                        "interval_minutes": job.get("input").and_then(|v| v.get("interval_minutes")).cloned().unwrap_or(Value::Null),
                        "next_run_at": job.get("next_run_at").cloned().unwrap_or(Value::Null),
                        "cidrs": job.get("cidrs").cloned().unwrap_or(Value::Null),
                    })),
                    _ => None,
                }
            } else {
                None
            }
        } else {
            None
        }
    };
    let cidrs: Vec<&str> = items.as_array().into_iter().flatten()
        .chain(active.iter())
        .filter_map(|record| record.get("cidrs").and_then(Value::as_array))
        .flatten()
        .filter_map(Value::as_str)
        .collect();
    let networks_sql = "SELECT COALESCE(json_agg(t),'[]'::json)::text FROM (\
        SELECT DISTINCT ON(c.cidr) c.cidr::text,c.country AS name,a.holder AS provider,'AS'||a.asn_number AS asn \
        FROM asn_region_scan_chunks c JOIN asns a ON a.id=c.asn_id \
        WHERE c.cidr::text=ANY($1) AND c.country=ANY(a.region_countries) \
        AND EXISTS(SELECT 1 FROM asn_prefixes p WHERE p.asn_id=c.asn_id AND p.country=c.country AND p.prefix >>= c.cidr) \
        ORDER BY c.cidr,a.asn_number) t";
    let networks = match json_rows(&client, networks_sql, &[&cidrs]).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let network_progress = match scan_network_progress(state, &client).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    Json(json!({
        "items": items,
        "total": total,
        "page": page,
        "pageSize": 20,
        "active": active,
        "networks": networks,
        "network_progress": network_progress,
    }))
    .into_response()
}

async fn scan_network_progress(
    state: &AppState,
    client: &tokio_postgres::Client,
) -> Result<Value, Response> {
    {
        let cache = state.network_progress.lock().await;
        if let Some((at, value)) = cache.as_ref() {
            // Progress changes only after a scan worker completes a range. A
            // 30-second snapshot is enough for the 2-second list poll and cuts
            // the 189-network count query from six to two executions/minute.
            if at.elapsed() < Duration::from_secs(30) {
                return Ok(value.clone());
            }
        }
    }
    let row = client
        .query_one(
            "SELECT count(DISTINCT c.cidr),count(DISTINCT c.cidr) FILTER (WHERE c.last_scan_at IS NOT NULL) \
             FROM asn_region_scan_chunks c JOIN asns a ON a.id=c.asn_id \
             WHERE c.country=ANY(a.region_countries) \
             AND EXISTS(SELECT 1 FROM asn_prefixes p WHERE p.asn_id=c.asn_id AND p.country=c.country AND p.prefix >>= c.cidr)",
            &[],
        )
        .await
        .map_err(db_failure)?;
    let total: i64 = row.get(0);
    let completed: i64 = row.get(1);
    let value = json!({
        "total": total,
        "completed": completed,
        "pending": total - completed,
    });
    *state.network_progress.lock().await = Some((Instant::now(), value.clone()));
    Ok(value)
}

async fn scan_record_detail(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<i64>,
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
    match scan_detail_payload(&client, id, uri.query().unwrap_or("")).await {
        Ok(response) | Err(response) => response,
    }
}

// ---------------------------------------------------------------------------
// Cloudflare target scan queue
// ---------------------------------------------------------------------------

const CF_LOCK: &str = "ipfilter:cf:active";
const CF_LATEST: &str = "ipfilter:cf:latest";

async fn start_cf_target_scan(
    State(state): State<AppState>,
    axum::extract::Path(id): axum::extract::Path<String>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let mut value: Value = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::BAD_REQUEST, "请求格式错误，请检查字段类型和内容"),
    };
    if let Value::Object(map) = &mut value {
        map.insert("target_id".into(), json!(id));
    }
    let body = Bytes::from(serde_json::to_vec(&value).unwrap_or_default());
    start_cf_scan(State(state), headers, body).await
}

async fn start_cf_scan(State(state): State<AppState>, headers: HeaderMap, body: Bytes) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    let input: Value = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::BAD_REQUEST, "请求格式错误，请检查字段类型和内容"),
    };
    let target_id = input.get("target_id").and_then(Value::as_str).unwrap_or("");
    if !valid_uuid(target_id) {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "请选择 CF 检测目标");
    }
    let incremental = input.get("incremental").and_then(Value::as_bool).unwrap_or(false);
    let timeout = input.get("timeout_ms").and_then(Value::as_i64).unwrap_or(5000);
    let concurrency = input.get("concurrency").and_then(Value::as_i64).unwrap_or(16);
    if !(1000..=15000).contains(&timeout) || !(1..=64).contains(&concurrency) {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "超时范围 1000–15000 毫秒，并发范围 1–64");
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let target = client
        .query_opt("SELECT url,name FROM cf_targets WHERE id=$1::text::uuid", &[&target_id])
        .await;
    let (url, name): (String, String) = match target {
        Ok(Some(row)) => (row.get(0), row.get(1)),
        Ok(None) => return error(StatusCode::NOT_FOUND, "目标地址不存在"),
        Err(err) => return db_failure(err),
    };
    let cidrs = match selected_asn_scan_cidrs(&client, &input, 64).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let mut connection = match redis_connection(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let mut id_bytes = [0u8; 16];
    rand::thread_rng().fill_bytes(&mut id_bytes);
    let id = id_bytes.iter().map(|byte| format!("{byte:02x}")).collect::<String>();
    let locked: Option<String> = match redis::cmd("SET")
        .arg(CF_LOCK)
        .arg(&id)
        .arg("NX")
        .arg("EX")
        .arg(45)
        .query_async(&mut connection)
        .await
    {
        Ok(value) => value,
        Err(_) => return error(StatusCode::SERVICE_UNAVAILABLE, "任务服务暂时不可用"),
    };
    if locked.is_none() {
        return error(StatusCode::CONFLICT, "已有 CF 检测正在运行，请等待完成或停止当前任务");
    }
    let started_at = chrono::Utc::now();
    let job = json!({
        "id": id,
        "target_id": target_id,
        "input": {
            "cidrs": &cidrs,
            "url": url,
            "timeout_ms": timeout,
            "concurrency": concurrency,
            "incremental": incremental,
            "interval_minutes": 0,
            "full_every": 0,
        },
        "round": 1,
        "scope": if incremental { "incremental" } else { "full" },
        "started_at": started_at,
        "node_name": name,
        "url": url,
        "cidrs": cidrs,
        "status": "running",
        "total": 0,
        "completed": 0,
        "success": 0,
        "results": [],
        "updated_at": started_at,
    });
    let data = serde_json::to_string(&job).unwrap_or_default();
    let job_key = format!("ipfilter:scan:job:{id}");
    let stored: Result<(), redis::RedisError> = async {
        let _: () = connection.set_ex(&job_key, &data, SCAN_TTL_SECONDS).await?;
        let _: () = connection.set_ex(CF_LATEST, &id, SCAN_TTL_SECONDS).await?;
        Ok(())
    }
    .await;
    if stored.is_err() {
        let _: Result<(), _> = redis::cmd("DEL").arg(CF_LOCK).query_async(&mut connection).await;
        return error(StatusCode::SERVICE_UNAVAILABLE, "任务保存失败，请重试");
    }
    if let Err(err) = client
        .execute("INSERT INTO engine_jobs(job_id,kind) VALUES($1,'cf_scan')", &[&id])
        .await
    {
        let _: Result<(), _> = redis::cmd("DEL").arg(&job_key).arg(CF_LOCK).query_async(&mut connection).await;
        return db_failure(err);
    }
    (StatusCode::ACCEPTED, Json(job)).into_response()
}

async fn cf_scan_summary(
    State(state): State<AppState>,
    OriginalUri(uri): OriginalUri,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    let mut connection = match redis_connection(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let id: Option<String> = connection.get(CF_LATEST).await.ok().flatten();
    let Some(id) = id else {
        return Json(Value::Null).into_response();
    };
    match scan_snapshot(&state, &id).await {
        Ok(Some(mut job)) => {
            if query_value(uri.query().unwrap_or(""), "summary") == "1" {
                if let Value::Object(map) = &mut job {
                    map.remove("results");
                }
            }
            Json(job).into_response()
        }
        Ok(None) => Json(Value::Null).into_response(),
        Err(response) => response,
    }
}

async fn available_ip_links(
    State(state): State<AppState>,
    OriginalUri(uri): OriginalUri,
    headers: HeaderMap,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    let raw = query_value(uri.query().unwrap_or(""), "ip");
    let Ok(ip) = raw.parse::<std::net::Ipv4Addr>() else {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "请输入有效的 IP 地址");
    };
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let available: bool = match client
        .query_one(
            "SELECT EXISTS(SELECT 1 FROM available_node_ip_pool WHERE ip=$1::text::inet) OR EXISTS(SELECT 1 FROM cf_ip_pool WHERE available AND ip=$1::text::inet)",
            &[&ip.to_string()],
        )
        .await
    {
        Ok(row) => row.get(0),
        Err(err) => return db_failure(err),
    };
    if !available {
        return error(StatusCode::CONFLICT, "该 IP 已无可用节点，请刷新列表或重新检测");
    }
    let nodes = client
        .query(
            "SELECT id::text,name,share_uri FROM nodes WHERE enabled AND share_uri<>'' ORDER BY name,id",
            &[],
        )
        .await;
    let rows = match nodes {
        Ok(rows) => rows,
        Err(err) => return db_failure(err),
    };
    let mut links = Vec::new();
    for row in rows {
        let node_id: String = row.get(0);
        let name: String = row.get(1);
        let share: String = row.get(2);
        let Ok(mut parsed) = url::Url::parse(&share) else {
            continue;
        };
        let protocol = {
            let transport = parsed
                .query_pairs()
                .find(|(key, _)| key == "type")
                .map(|(_, value)| value.to_string())
                .unwrap_or_else(|| "tcp".into());
            format!("{}/{}", parsed.scheme(), transport)
        };
        if parsed.set_host(Some(&ip.to_string())).is_err() {
            continue;
        }
        let port = parsed.port().unwrap_or(match parsed.scheme() {
            "https" => 443,
            _ => 80,
        });
        if parsed.set_port(Some(port)).is_err() {
            continue;
        }
        parsed.set_fragment(Some(&format!("{name} · {ip}")));
        links.push(json!({"node_id": node_id, "node_name": name, "protocol": protocol, "uri": parsed.to_string()}));
    }
    if links.is_empty() {
        return error(StatusCode::CONFLICT, "该 IP 已无可用节点，请刷新列表或重新检测");
    }
    Json(links).into_response()
}

async fn scan_records(
    State(state): State<AppState>,
    OriginalUri(uri): OriginalUri,
    headers: HeaderMap,
) -> Response {
    scan_records_list(&state, &headers, uri.query().unwrap_or("")).await
}

async fn legacy_networks_gone() -> Response {
    error(StatusCode::GONE, "旧网段管理已下线，请使用 ASN 管理")
}

pub fn router() -> Router<AppState> {
    Router::new()
        .route("/nodes", get(node_list).post(save_node))
        .route("/nodes/import", post(import_nodes))
        .route("/nodes/:id", axum::routing::put(update_node).delete(delete_node))
        .route("/networks", axum::routing::any(legacy_networks_gone))
        .route("/networks/*path", axum::routing::any(legacy_networks_gone))
        .route("/protocol-networks/:id", axum::routing::any(legacy_networks_gone))
        .route("/blacklist", get(blacklist_list))
        .route("/cf-targets", get(cf_target_list).post(create_cf_target))
        .route("/cf-targets/:id", get(get_cf_target).delete(delete_cf_target))
        .route("/cf-targets/:id/scans", post(start_cf_target_scan))
        .route("/cf-pool", get(cf_pool_list))
        .route("/cf/scan", get(cf_scan_summary).post(start_cf_scan))
        .route("/cf/pool", get(cf_pool_list))
        .route("/cf-scan", get(cf_scan_summary).post(start_cf_scan))
        .route("/certificate-issues", get(certificate_issues))
        .route("/available-ips", get(available_ips))
        .route("/available-ips/links", get(available_ip_links))
        .route(
            "/available-ips/location",
            get(ip_location).put(save_ip_location).delete(delete_ip_location),
        )
        .route("/available-ips/locations", get(ip_locations))
        .route("/dns", get(get_dns).put(save_dns))
        .route("/dns/:kind", get(dns_items).post(request_dns))
        .route("/scans", post(start_scan))
        .route("/scans/latest", get(latest_scan))
        .route("/scans/:id", get(get_scan))
        .route("/scans/:id/cancel", post(cancel_scan))
        .route("/scan-records", get(scan_records))
        .route("/scan-records/:id", get(scan_record_detail))
        .route("/latency-probes", get(latency_probe_list).post(create_probe))
        .route(
            "/latency-probes/:id",
            axum::routing::put(update_probe).delete(delete_probe),
        )
        .route("/latency-probes/:id/token", post(rotate_probe_token))
        .route(
            "/latency-probes/:id/deployment",
            get(probe_deployment).put(probe_deployment),
        )
        .route("/latency-probes/:id/history", get(probe_history))
        .route("/probe-agent/targets", get(agent_targets))
        .route("/probe-agent/results", post(agent_results))
        .route("/probe-agent/heartbeat", post(agent_heartbeat))
}

async fn import_nodes(
    State(state): State<AppState>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    if let Err(response) = authenticate(&state, &headers).await {
        return response;
    }
    let input: Value = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => return error(StatusCode::BAD_REQUEST, "请求格式错误，请检查字段类型和内容"),
    };
    let links = input.get("links").and_then(Value::as_str).unwrap_or("").trim();
    if links.is_empty() {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "每次请输入 1–20 条链接，每行一条");
    }
    let lines: Vec<&str> = links.lines().map(str::trim).filter(|line| !line.is_empty()).collect();
    if lines.len() > 20 {
        return error(StatusCode::UNPROCESSABLE_ENTITY, "每次请输入 1–20 条链接，每行一条");
    }
    let client = match database(&state).await {
        Ok(value) => value,
        Err(response) => return response,
    };
    let mut count = 0i64;
    for (index, line) in lines.iter().enumerate() {
        let parsed = match parse_share(line) {
            Ok(value) => value,
            Err(message) => {
                return error(StatusCode::UNPROCESSABLE_ENTITY, &format!("第 {} 行：{message}", index + 1));
            }
        };
        match client
            .execute(
                "INSERT INTO nodes(name,address,port,enabled,share_uri) VALUES($1,$2,$3,true,$4)",
                &[&parsed.name, &parsed.host, &(parsed.port as i32), &line.to_string()],
            )
            .await
        {
            Ok(_) => count += 1,
            Err(err) => return db_failure(err),
        }
    }
    (StatusCode::CREATED, Json(json!({"count": count}))).into_response()
}

struct ParsedShare {
    name: String,
    host: String,
    port: u16,
}

fn parse_share(raw: &str) -> Result<ParsedShare, String> {
    if raw.len() > 8192 || raw.chars().any(char::is_whitespace) {
        return Err("请输入一条有效的 VLESS 或 Trojan 链接".into());
    }
    let (scheme, rest) = raw.split_once("://").ok_or("请输入一条有效的 VLESS 或 Trojan 链接")?;
    if scheme != "vless" && scheme != "trojan" {
        return Err("请输入一条有效的 VLESS 或 Trojan 链接".into());
    }
    let rest = rest.split('#').next().unwrap_or(rest);
    let rest = rest.split('?').next().unwrap_or(rest);
    let (credential, hostport) = rest.split_once('@').ok_or("链接需包含有效的凭据、服务器地址和端口")?;
    if credential.is_empty() {
        return Err("链接需包含有效的凭据、服务器地址和端口".into());
    }
    let hostport = hostport.trim_end_matches('/');
    let (host, port) = if hostport.starts_with('[') {
        let end = hostport.find(']').ok_or("链接需包含有效的服务器地址和端口")?;
        let host = &hostport[1..end];
        let port = hostport[end + 1..].strip_prefix(':').ok_or("链接需包含有效的服务器地址和端口")?;
        (host.to_string(), port.parse::<u16>().map_err(|_| "链接端口无效".to_string())?)
    } else {
        let (host, port) = hostport.rsplit_once(':').ok_or("链接需包含有效的服务器地址和端口")?;
        (host.to_string(), port.parse::<u16>().map_err(|_| "链接端口无效".to_string())?)
    };
    if host.is_empty() || host.contains(':') || port == 0 {
        return Err("链接需包含有效的服务器地址和端口".into());
    }
    let fragment = raw.split('#').nth(1).unwrap_or("");
    let name = url_decode(fragment);
    let name = if name.is_empty() {
        format!("{host}-{}", "tcp")
    } else {
        name
    };
    Ok(ParsedShare { name, host, port })
}

#[cfg(test)]
mod scan_scope_tests {
    use super::*;

    #[test]
    fn rejects_ipv6_node_addresses_and_links() {
        for address in ["::1", "2001:db8::1", "::ffff:192.0.2.1"] {
            let input: ConfigInput = serde_json::from_value(json!({
                "name": "test", "address": address, "port": 443
            })).unwrap();
            assert!(validate_node(&input).is_some());
            assert!(parse_share(&format!("trojan://secret@[{address}]:443")).is_err());
        }
        assert!(parse_share("trojan://secret@192.0.2.1:443").is_ok());
        assert!(parse_share("trojan://secret@node.example:443").is_ok());
    }

    #[test]
    fn registers_routes_and_rejects_legacy_network_ids() {
        let _ = router();
        let response = parse_asn_scan_cidrs(&json!({"network_ids": ["old"]}), 64).unwrap_err();
        assert_eq!(response.status(), StatusCode::GONE);
        let response = parse_asn_scan_cidrs(&json!({"cidrs": ["2001:db8::/32"]}), 64).unwrap_err();
        assert_eq!(response.status(), StatusCode::UNPROCESSABLE_ENTITY);
        let ranges = parse_asn_scan_cidrs(
            &json!({"cidrs": ["192.0.2.0/24", "192.0.2.0/24"]}),
            64,
        )
        .unwrap();
        assert_eq!(ranges, ["192.0.2.0/24"]);
    }
}
