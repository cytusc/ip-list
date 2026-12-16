"use client";

import { useEffect, useState } from "react";
import Link from "next/link";
import { useSearchParams } from "next/navigation";
import { ArrowDown, ArrowUp, ArrowUpDown, RefreshCw } from "lucide-react";
import { api } from "@/lib/api";
import { countryName } from "@/components/ip-location";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { ListPagination } from "@/components/list-pagination";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";

const carriers = { telecom: "电信", unicom: "联通" };
type Carrier = keyof typeof carriers;
const lines = Object.keys(carriers) as Carrier[];
type Profile = {
  online: boolean;
  fresh: boolean;
  http_204_verified: boolean;
  recheck_requested: boolean;
  measured_at: string;
  paired: number;
  downloads: number;
  speed_mib_s: number | null;
  ping_p50_ms: number;
  ping_p95_ms: number;
  urltest_p50_ms: number;
  urltest_p95_ms: number;
  gap_p50_ms: number;
  gap_p95_ms: number;
};
type Result = {
  protocol: string;
  countries: Record<string, Record<Carrier, string[]>>;
  quality: Record<string, Partial<Record<Carrier, Profile>>>;
  ip_info?: Record<string, { provider: string; asn: string; country: string }>;
  published?: {
    verified_at: string;
    nodes: Record<string, Partial<Record<Carrier, string>>>;
    unconfirmed_regions?: Record<string, string>;
  } | null;
};
type SortKey = "ip" | "provider" | "asn" | "location" | "carrier" | "status" | "region" | "node" | "time" | Exclude<keyof Profile, "online" | "fresh" | "http_204_verified" | "recheck_requested" | "measured_at">;
const initialFilters = { carrier: "all", provider: "all", status: "all", download: "all", region: "all", node: "all" };
const collator = new Intl.Collator("zh-CN", { numeric: true });
export function PreferredRoutes({ profiles = false }: { profiles?: boolean }) {
  const params = useSearchParams();
  const protocol = params.get("protocol") === "vmess" ? "vmess" : "vless";
  const ip = params.get("ip") ?? "";
  const path = profiles ? "/quality" : "/preferred";
  return (
    <section className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h1 className="text-2xl font-semibold tracking-tight">{profiles ? "质量档案" : "运营商优选"}</h1>
        <Button asChild variant="outline">
          <Link href={`${profiles ? "/preferred" : "/quality"}?protocol=${protocol}`}>
            {profiles ? "查看运营商优选" : "查看质量档案"}
          </Link>
        </Button>
      </div>
      <div className="flex gap-1 rounded-lg bg-slate-100 p-1 w-fit">
        {["vless", "vmess"].map(value => (
          <Button asChild key={value} size="sm" variant={protocol === value ? "outline" : "ghost"}>
            <Link href={`${path}?protocol=${value}${ip ? `&ip=${encodeURIComponent(ip)}` : ""}`} aria-current={protocol === value ? "page" : undefined}>
              {value === "vless" ? "VLESS · gRPC" : "VMess · WebSocket"}
            </Link>
          </Button>
        ))}
      </div>
      <Routes key={protocol + ip} protocol={protocol} profiles={profiles} initialIP={ip} />
    </section>
  );
}

function Routes({ protocol, profiles, initialIP }: { protocol: string; profiles: boolean; initialIP: string }) {
  const [result, setResult] = useState<Result>();
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(true);
  const [version, setVersion] = useState(0);
  const [updated, setUpdated] = useState("");
  const [search, setSearch] = useState(initialIP);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);
  const [filters, setFilters] = useState(initialFilters);
  const [sort, setSort] = useState<{ key: SortKey; desc: boolean }>();

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    api<Result>(`/available-ips/preferred?protocol=${protocol}${profiles ? "&published=1" : ""}`, { signal })
      .then(({ data }) => {
        if (signal.aborted) return;
        if (data.protocol !== protocol || !data.countries || !data.quality)
          throw new Error("优选数据格式异常");
        setResult(data);
        setUpdated(new Date().toLocaleTimeString("zh-CN"));
        setError("");
      })
      .catch(e => { if (!signal.aborted) setError(e.message); })
      .finally(() => { if (!signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [protocol, profiles, version]);

  const regions = Object.entries(result?.countries ?? {}).sort(([a], [b]) => a.localeCompare(b));
  const selected = new Map<string, string[]>();
  for (const [code, group] of regions) {
    for (const line of lines) {
      const ip = group[line][0];
      if (ip) selected.set(ip + line, [...(selected.get(ip + line) ?? []), code]);
    }
  }
  const published = result?.published;
  const unconfirmed = Object.keys(published?.unconfirmed_regions ?? {});
  const info = result?.ip_info ?? {};
  const nodes = Object.entries(published?.nodes ?? {}).flatMap(([code, group]) =>
    lines.flatMap(line => {
      const ip = group[line];
      return ip ? [{ code, line, ip }] : [];
    })
  );
  const records = Object.entries(profiles ? result?.quality ?? {} : {}).flatMap(([ip, group]) => {
    const { provider, asn, country } = info[ip] ?? {};
    const location = country && /^[A-Z]{2}$/.test(country) ? `${countryName(country)} · ${country}` : "未知";
    return lines.flatMap(line => {
      const profile = group[line];
      if (!profile) return [];
      const codes = selected.get(ip + line) ?? [];
      const node = nodes.filter(n => n.ip === ip && n.line === line).map(n => countryName(n.code)).join("、");
      const status = !profile.http_204_verified ? "未验证 HTTP 204"
        : !profile.fresh ? "档案过期" : profile.online ? "在线" : "未确认在线";
      return [{ ...profile, ip, codes, provider: provider || "未知", asn: asn || "—", location, carrier: carriers[line], region: codes.join("、"),
        node, status, time: Date.parse(profile.measured_at) }];
    });
  });
  const providers = [...new Set(records.map(row => row.provider))].sort(collator.compare);
  const query = search.trim().toLowerCase();
  const filtered = records.filter(row =>
    (filters.carrier === "all" || filters.carrier === row.carrier) &&
    (filters.provider === "all" || filters.provider === row.provider) &&
    (filters.node === "all" || !published || (filters.node === "已使用" ? Boolean(row.node) : !unconfirmed.length && !row.node)) &&
    (filters.status === "all" || (filters.status === "待复测" ? row.recheck_requested : filters.status === row.status)) &&
    (filters.download === "all" || (filters.download === "有下载样本") === (row.downloads > 0)) &&
    (filters.region === "all" || (filters.region === "未入选" ? !row.codes.length : row.codes.includes(filters.region))) &&
    (!query || row.ip.includes(query) || row.provider.toLowerCase().includes(query) || row.asn.toLowerCase().includes(query) ||
      row.location.toLowerCase().includes(query) || row.carrier.includes(query) || row.node.includes(query) || row.region.toLowerCase().includes(query) ||
      row.codes.some(code => countryName(code).includes(query)))
  );
  if (sort) filtered.sort((a, b) => {
    const x = a[sort.key], y = b[sort.key];
    if (x == null || y == null) return Number(x == null) - Number(y == null);
    const diff = typeof x === "number" && typeof y === "number" ? x - y : collator.compare(String(x), String(y));
    return sort.desc ? -diff : diff;
  });
  const currentPage = Math.min(page, Math.max(1, Math.ceil(filtered.length / pageSize)));
  const start = (currentPage - 1) * pageSize;

  function filterSelect(key: keyof typeof filters, label: string, options: string[]) {
    return (
      <Select value={filters[key]} onValueChange={value => { setFilters({ ...filters, [key]: value }); setPage(1); }}>
        <SelectTrigger aria-label={label + "筛选"} className="w-auto max-w-full sm:max-w-60"><SelectValue /></SelectTrigger>
        <SelectContent>
          <SelectItem value="all">全部{label}</SelectItem>
          {options.map(value => <SelectItem key={value} value={value}>
            {key === "region" && value !== "未入选" ? `${countryName(value)} · ${value}` : value}
          </SelectItem>)}
        </SelectContent>
      </Select>
    );
  }

  function heading(label: string, key: SortKey, p95?: SortKey, className = "text-right") {
    const active = sort && (sort.key === key || sort.key === p95);
    function toggle(column: SortKey, text: string) {
      const Icon = sort?.key !== column ? ArrowUpDown : sort.desc ? ArrowDown : ArrowUp;
      return (
        <Button variant="ghost" size="sm" className="h-7 gap-1 px-1 text-inherit" aria-label={`按${p95 ? label + " " : ""}${text}排序`}
          onClick={() => {
            setSort({ key: column, desc: sort?.key === column ? !sort.desc : ["time", "speed_mib_s", "downloads", "paired"].includes(column) });
            setPage(1);
          }}>
          {text}<Icon className="size-3" />
        </Button>
      );
    }
    return (
      <TableHead className={className} aria-sort={active ? (sort.desc ? "descending" : "ascending") : "none"}>
        {p95 ? <>{label} (ms)<div className="text-xs text-muted-foreground">{toggle(key, "P50")}{toggle(p95, "P95")}</div></> : toggle(key, label)}
      </TableHead>
    );
  }

  function address(ip: string) {
    return (
      <Link prefetch={false} href={`/available-ips?ip=${encodeURIComponent(ip)}`} aria-label={`在可用池搜索 ${ip}`}
        className="cursor-pointer font-mono text-sm font-semibold text-primary hover:underline">
        {ip}
      </Link>
    );
  }

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 className="font-semibold">{profiles ? "五轮配对质量档案" : "各地区优选入口"}</h2>
        <div className="flex items-center gap-3">
          {updated && <span className="text-xs text-muted-foreground">上次读取 {updated}</span>}
          <Button variant="outline" size="sm" disabled={loading}
            onClick={() => { setLoading(true); setVersion(v => v + 1); }}>
            <RefreshCw className={loading ? "animate-spin" : ""} />{loading ? "读取中" : "刷新结果"}
          </Button>
        </div>
      </div>
      {error && <p role="alert" className="text-sm text-destructive">{error}{result && "，仍显示上次结果"}</p>}
      {result && (profiles ? (
        <>
          <div className="flex flex-wrap items-center justify-between gap-3 text-sm">
            <p>{Object.keys(result.quality).length} 个 IP · {records.length} 条线路 · 当前在线 {records.filter(r => r.online).length} · 有下载样本 {records.filter(r => r.downloads > 0).length}</p>
            {filtered.length !== records.length && <span role="status">匹配 {filtered.length} 条线路</span>}
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <Input type="search" className="sm:max-w-xs" value={search} onChange={e => { setSearch(e.target.value); setPage(1); }}
              aria-label="搜索档案 IP、服务商、ASN、运营商或地区" placeholder="搜索 IP、服务商、ASN、运营商或地区" />
            {filterSelect("provider", "服务商", providers)}
            {filterSelect("carrier", "运营商", Object.values(carriers))}
            {published && filterSelect("node", "代理节点", ["已使用", "未使用"])}
            {filterSelect("status", "状态", ["在线", "未确认在线", "未验证 HTTP 204", "档案过期", "待复测"])}
            {filterSelect("download", "测速情况", ["有下载样本", "无下载样本"])}
            {filterSelect("region", "入选地区", ["未入选", ...regions.map(([code]) => code)])}
            <Button variant="outline" onClick={() => { setSearch(""); setFilters(initialFilters); setSort(undefined); setPage(1); }}>重置</Button>
          </div>
          {published ? (
            <details className="rounded-lg border bg-white px-4 py-2 text-sm">
              <summary className="cursor-pointer">
                优选订阅 · {new Set(nodes.map(n => n.ip)).size} 个 IP 用于 {nodes.length} 个代理节点 · 最近核验 {new Date(published.verified_at).toLocaleString("zh-CN")}
              </summary>
              {unconfirmed.length > 0 && <p className="mt-2 text-amber-800">
                未完成核验：{unconfirmed.map(countryName).join("、")}。这些地区的原订阅不一定已撤下。
              </p>}
              <ul className="mt-2 grid gap-2 sm:grid-cols-2">
                {nodes.map(({ code, line, ip }) => (
                  <li key={code + line}>
                    {countryName(code)} · {carriers[line]} {address(ip)}
                    <span className="ml-2 break-words text-muted-foreground">{info[ip]?.provider || "服务商未知"}</span>
                    {!result.quality[ip]?.[line] && <span className="ml-2 text-muted-foreground">暂无档案</span>}
                  </li>
                ))}
              </ul>
            </details>
          ) : <p className="text-sm text-muted-foreground">暂无优选订阅核验记录，代理节点使用情况未知。</p>}
          <p className="text-sm text-muted-foreground">按入口 IP 和运营商分别建档。五轮中至少三轮配对成功即建档，下载测速随后独立进行。在线状态取自近期 Ping。点击 IP 可在可用池搜索。</p>
          <div className="overflow-hidden rounded-xl border bg-white">
            <Table aria-label="质量档案" className="tabular-nums">
              <TableHeader className="bg-slate-50">
                <TableRow>
                  {heading("入口 IP", "ip", undefined, "sticky left-0 z-10 bg-slate-50 pl-3")}
                  {heading("运营商", "carrier", undefined, "text-left")}
                  {heading("代理节点", "node", undefined, "text-left")}
                  {heading("服务商", "provider", undefined, "text-left")}
                  {heading("ASN", "asn", undefined, "text-left")}
                  {heading("IP 所属地区", "location", undefined, "text-left")}
                  {heading("状态", "status", undefined, "text-left")}
                  {heading("入选地区", "region", undefined, "text-left")}
                  {heading("Ping", "ping_p50_ms", "ping_p95_ms")}
                  {heading("URLTest", "urltest_p50_ms", "urltest_p95_ms")}
                  {heading("绝对差值", "gap_p50_ms", "gap_p95_ms")}
                  {heading("配对", "paired")}
                  {heading("下载", "downloads")}
                  {heading("网速中位数 (MiB/s)", "speed_mib_s")}
                  {heading("测量时间", "time")}
                </TableRow>
              </TableHeader>
              <TableBody>
                {filtered.slice(start, start + pageSize).map(q => (
                  <TableRow key={q.ip + q.carrier} className="group">
                    <TableCell className="sticky left-0 bg-white pl-4 group-hover:bg-slate-50">{address(q.ip)}</TableCell>
                    <TableCell>{q.carrier}</TableCell>
                    <TableCell>
                      {q.node ? <span className="rounded bg-blue-50 px-2 py-1 text-blue-800">{q.node}</span>
                        : <span className="text-muted-foreground">{published && !unconfirmed.length ? "未使用" : "未知"}</span>}
                    </TableCell>
                    <TableCell className="max-w-56 whitespace-normal break-words">{q.provider}</TableCell>
                    <TableCell>{q.asn}</TableCell>
                    <TableCell>{q.location}</TableCell>
                    <TableCell>
                      <span className={q.status === "在线" ? "text-emerald-700" : "text-amber-800"}>{q.status}</span>
                      {q.recheck_requested && <span className="ml-2 text-xs">待复测</span>}
                    </TableCell>
                    <TableCell>{q.region || "—"}</TableCell>
                    {[[q.ping_p50_ms, q.ping_p95_ms], [q.urltest_p50_ms, q.urltest_p95_ms], [q.gap_p50_ms, q.gap_p95_ms]].map(([median, high], index) => (
                      <TableCell key={index} className="text-right">
                        <span className="text-muted-foreground">{median.toFixed(2)} / </span>{high.toFixed(2)}
                      </TableCell>
                    ))}
                    <TableCell className="text-right">{q.paired}/5</TableCell>
                    <TableCell className="text-right">{q.downloads}/3</TableCell>
                    <TableCell className="text-right">{q.speed_mib_s?.toFixed(2) ?? "—"}</TableCell>
                    <TableCell className="pr-4 text-right text-xs text-muted-foreground">{new Date(q.measured_at).toLocaleString("zh-CN")}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
            {!filtered.length && (
              <p className="p-5 text-center text-sm text-muted-foreground">
                {records.length ? "没有匹配的档案" : "当前协议暂无质量档案，普通配对不参与优选。"}
              </p>
            )}
            <ListPagination data={{ total: filtered.length, page: currentPage, pageSize }} onPage={setPage}
              onSize={size => { setPageSize(size); setPage(1); }} loading={loading} />
          </div>
        </>
      ) : (
        <>
          <p className="text-sm leading-6 text-muted-foreground">
            每地区按运营商各选一条。只使用 24 小时内验证过 HTTP 204 的在线档案，兼顾 URLTest、Ping、两者差值和五轮成功率。点击 IP 可在可用池搜索。
          </p>
          <div className="overflow-hidden rounded-xl border bg-white text-sm">
            <div className="hidden grid-cols-[1fr_2fr_2fr] gap-4 bg-slate-50 px-5 py-3 font-medium md:grid">
              <span>地区 · {regions.length}</span>
              {lines.map(line => <span key={line}>{carriers[line]} · {regions.filter(([, group]) => group[line].length).length} 个地区入选</span>)}
            </div>
            {!regions.length && <p className="p-5">当前协议暂无地区配置</p>}
            {regions.map(([code, group]) => (
              <div key={code} className="grid gap-3 border-t p-4 first:border-0 md:grid-cols-[1fr_2fr_2fr] md:items-center md:gap-4 md:px-5">
                <h3 className="font-medium">{countryName(code)} <span className="text-xs text-muted-foreground">{code}</span></h3>
                {lines.map(line => {
                  const ip = group[line][0];
                  const q = result.quality[ip]?.[line];
                  return (
                    <div key={line} className="flex flex-wrap items-center gap-2">
                      <span className="md:hidden">{carriers[line]}</span>
                      {ip ? <>
                        {address(ip)}
                        <span className="rounded bg-slate-100 px-2 py-1 text-xs">{q ? <Link prefetch={false} className="text-primary hover:underline" href={`/quality?protocol=${protocol}&ip=${encodeURIComponent(ip)}`}>五轮档案</Link> : "普通配对"}</span>
                      </> : <span className="text-muted-foreground">暂无有效候选</span>}
                    </div>
                  );
                })}
              </div>
            ))}
          </div>
        </>
      ))}
    </div>
  );
}
