"use client";

import Link from "next/link";

import { NodeLinksDialog } from "@/components/node-links-dialog";
import { countryName, IPLocationCell } from "@/components/ip-location";
import { useEffect, useRef, useState } from "react";
import { ArrowDown, ArrowUp, ArrowUpDown, Ban, Check, Copy, Download, LoaderCircle, RefreshCw, Search } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import type { AvailableIP, IPLocation } from "@/lib/types";
import { toast } from "sonner";
import { addBlacklist } from "@/app/actions";

import { p95TrimmedProbeAverage } from "@/lib/probe-history";
import { ProbeLatencyStrip } from "@/components/probe-latency-strip";
import type { PageResult } from "@/lib/pagination";
import { usePagedList } from "@/components/use-paged-list";
import { ListPagination } from "@/components/list-pagination";
const formatTime = (value: string) =>
  new Date(value).toLocaleString("zh-CN", { hour12: false });
function StatusLight({ status, label }: { status: string; label: string }) {
  const color = status === "synced" || status === "passed"
    ? "bg-emerald-500"
    : status === "not_synced" || status === "failed"
      ? "bg-rose-500"
      : "bg-slate-300";
  return <span className="inline-flex items-center gap-1.5 whitespace-nowrap"><i className={`size-2 rounded-full ${color}`} aria-hidden="true" />{label}</span>;
}

const dnsStatusLabel = (status: string) => ({
  synced: "已同步",
  not_synced: "未同步",
  disabled: "未启用",
  unknown: "未知",
}[status] || "未知");

export function AvailableIPList({
  initialItems,
  initialSearch,
}: {
  initialItems: PageResult<AvailableIP>;
  initialSearch: string;
}) {
  const [linkIP, setLinkIP] = useState<string | null>(null);
  const [search, setSearch] = useState(initialSearch);
  const [nodeDNS, setNodeDNS] = useState("all");
  const [urlDNS, setURLDNS] = useState("all");
  const [region, setRegion] = useState("all");
  const [provider, setProvider] = useState("all");
  const [sort, setSort] = useState("");
  const [direction, setDirection] = useState("asc");
  function toggleSort(column: string) {
    setDirection(sort === column ? (direction === "asc" ? "desc" : "asc") : column === "speed_test" ? "desc" : "asc");
    setSort(column);
    setPage(1);
  }
  const SortIcon = direction === "asc" ? ArrowUp : ArrowDown;
  const { setSize,data,setData,setPage,refresh:reload,loading:refreshing,error}=usePagedList("available-ips",initialItems,{search:search.trim(),node_dns_status:nodeDNS,url_dns_status:urlDNS,region,provider,sort,direction},10000);
  const items=data.items;
  const [locationVersion, setLocationVersion] = useState(0);
  const [copied, setCopied] = useState(false);
  const [locations, setLocations] = useState<Record<string, IPLocation | null>>({});
  const [speedTests, setSpeedTests] = useState<Record<string, { error?: string; loading?: boolean }>>({});
  const [blacklisting, setBlacklisting] = useState<Record<string, boolean>>({});
  const locationCache = useRef<Record<string, IPLocation | null>>({});
  const locationIPs = items.map(item => item.ip).join(",");

  // Resolve every page with bounded concurrency; telemetry refreshes do not
  // restart lookups for addresses whose location has already been resolved.
  useEffect(() => {
    const controller = new AbortController();
    const pending = locationIPs.split(",").filter(ip => ip && locationCache.current[ip] === undefined);
    if (pending.length === 0) return () => controller.abort();

    async function loadLocations() {
      try {
        const params = new URLSearchParams();
        pending.forEach(ip => params.append("ip", ip));
        const response = await fetch(`/api/available-ips/locations?${params}`, { signal: controller.signal });
        if (!response.ok) throw new Error("查询失败");
        const results: { ip: string; location: IPLocation | null }[] = await response.json();
        if (controller.signal.aborted) return;
        const resolved: Record<string, IPLocation | null> = {};
        for (const { ip, location } of results) {
          const validLocation = location || null;
          locationCache.current[ip] = validLocation;
          resolved[ip] = validLocation;
        }
        setLocations(current => ({ ...current, ...resolved }));
      } catch {
        // Failed lookups remain available under unknown region.
      }
    }

    void loadLocations();
    return () => controller.abort();
  }, [locationIPs, locationVersion]);

  // Retry temporary lookup failures even while telemetry keeps the same page.
  // Successful results and deliberate conflict/insufficient states stay cached.
  useEffect(() => {
    const timer = setInterval(() => {
      let retry = false;
      for (const ip of locationIPs.split(",").filter(Boolean)) {
        const location = locationCache.current[ip];
        if (!location || location.status === "unknown" || location.status === "unavailable") {
          delete locationCache.current[ip];
          retry = true;
        }
      }
      if (retry) setLocationVersion(version => version + 1);
    }, 60000);
    return () => clearInterval(timer);
  }, [locationIPs]);

  const countries = [...new Set([
    ...(data.countries || []),
    ...items.flatMap(item => locations[item.ip]?.country ? [locations[item.ip]!.country] : []),
    ...(region !== "all" && region !== "unknown" ? [region] : []),
  ])].sort((a, b) => countryName(a).localeCompare(countryName(b), "zh-CN"));
  const providers = [...new Set([
    ...(data.providers || []),
    ...(provider.startsWith("provider:") ? [provider.slice(9)] : []),
  ])].sort((a, b) => a.localeCompare(b, "zh-CN"));
  const locationsResolved = items.filter(item => locations[item.ip] !== undefined).length;
  const filtersActive = search !== "" || nodeDNS !== "all" || urlDNS !== "all" || region !== "all" || provider !== "all";
  function clearFilters() {
    setSearch(""); setNodeDNS("all"); setURLDNS("all"); setRegion("all"); setProvider("all"); setPage(1);
  }
  const visible=items;
  function refresh() {
      reload();
      locationCache.current = {};
      setLocations({});
      setLocationVersion((version) => version + 1);
  }

  async function copy() {
    try {
      await navigator.clipboard.writeText(
        items.map((item) => item.ip).join("\n"),
      );
      setCopied(true);
      toast.success(`已复制当前页 ${items.length} 个 IP`);
      setTimeout(() => setCopied(false), 2000);
    } catch {
      toast.error("复制失败，请手动选择 IP 复制");
    }
  }

  async function copyIP(ip: string) {
    try {
      await navigator.clipboard.writeText(ip);
      toast.success(`已复制 ${ip}`);
    } catch {
      toast.error("复制失败，请手动选择 IP 复制");
    }
  }

  async function speedTest(ip: string) {
    setSpeedTests(current => ({ ...current, [ip]: { loading: true } }));
    try {
      const response = await fetch("/api/available-ips/speed-test", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ ip }),
      });
      const data = await response.json();
      if (!response.ok) throw new Error(data.error || "测速失败");
      setSpeedTests(current => ({ ...current, [ip]: {} }));
      reload();
    } catch (error) {
      setSpeedTests(current => ({ ...current, [ip]: { error: error instanceof Error ? error.message : "测速失败" } }));
      reload();
    }
  }

  async function blacklist(ip: string) {
    setBlacklisting(prev => ({ ...prev, [ip]: true }));
    try {
      const result = await addBlacklist([ip]);
      if (!result.ok) {
        toast.error(result.error);
        return;
      }
      toast.success(`${ip} 已加入黑名单`);
      setData(prev => ({
        ...prev,
        items: prev.items.filter(item => item.ip !== ip),
        total: Math.max(0, prev.total - 1),
      }));
      reload();
    } catch {
      toast.error("加入黑名单失败，请重试");
    } finally {
      setBlacklisting(prev => {
        const next = { ...prev };
        delete next[ip];
        return next;
      });
    }
  }

  return (
    <div className="space-y-6">
      {linkIP && (
        <NodeLinksDialog
          key={linkIP}
          ip={linkIP}
          onClose={() => setLinkIP(null)}
        />
      )}
      {error && (
        <div
          role="alert"
          className="rounded-lg border border-destructive/30 bg-destructive/5 p-4 text-sm text-destructive"
        >
          {error}
        </div>
      )}
      <div className="space-y-3 rounded-xl border bg-white p-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h2 className="font-semibold">双探针 Ping 分级</h2>
          <span className="text-xs text-muted-foreground">当前筛选 · 每 10 秒刷新</span>
        </div>
        <div className="flex flex-wrap gap-3">
          {(data.tierProbes || []).map(probe => (
            <span key={probe.role} className="text-sm">
              {probe.role === "primary" ? "主探针：家里云（联通）" : "备用探针：当前电脑（电信）"}
              {probe.name ? ` · ${probe.name}` : ""}
              {` · ${({ online: "在线", offline: "离线", unconfigured: "未配置", missing: "探针不存在", disabled: "已停用", duplicate: "探针重复", not_icmp: "非 ICMP" } as const)[probe.status]}`}
            </span>
          ))}
        </div>
        {data.tierCounts ? (
          <dl className="grid grid-cols-2 gap-2 sm:grid-cols-5">
            {([["t1", "T1"], ["t2", "T2"], ["unreachable", "双端无响应"], ["slow", "超标"], ["unknown", "未知"]] as const).map(([key, label]) => (
              <div key={key} className="rounded-lg bg-slate-50 px-3 py-2">
                <dt className="text-xs text-muted-foreground">{label}</dt>
                <dd className="mt-1 text-xl font-semibold tabular-nums">{data.tierCounts?.[key]}</dd>
              </div>
            ))}
          </dl>
        ) : <p className="text-sm text-muted-foreground">暂未获取双探针分级。</p>}
        <p className="text-sm">可用池包含未同步 DNS 的入口。T1 / T2 用于 DNS 分级，运营商优选按协议单独计算。</p>
        <p className="text-xs text-muted-foreground">联通和电信的近期延迟均达标时进入 T1。入选后即使探针离线或缺测也保留 T1，直到两条线路都明确失败。其余 IP 仅在延迟达标的运营商线路进入 T2。</p>
      </div>
      <div className="overflow-hidden rounded-xl border bg-white">
        <div className="flex flex-wrap items-center justify-between gap-3 border-b p-4 sm:p-5">
          <div>
            <h2 className="font-semibold">
              可用地址{" "}
              <span className="ml-2 text-sm font-normal text-muted-foreground">
                {data.allTotal ?? data.total} 个 IP
              </span>
            </h2>
            <details className="mt-1 max-w-2xl text-xs leading-5 text-muted-foreground">
              <summary className="cursor-pointer">色条显示最近 16 分钟的成功采样均值，灰格不等于失败。查看隐藏规则</summary>
              只有启用至少 4 个探针，且全部在线、每个探针的最新采样均未过期、末尾均连续失败至少 4 次并跨满 60 秒，列表才隐藏该 IP。各探针无需在同一分钟上报；任一探针最新成功、离线、缺测或过期时保留显示。
            </details>
          </div>
          <div className="flex gap-2">
            <Button
              variant="outline"
              size="sm"
              disabled={refreshing}
              onClick={refresh}
            >
              <RefreshCw className={refreshing ? "animate-spin" : ""} />
              {refreshing ? "刷新中" : "刷新"}
            </Button>
            <Button
              size="sm"
              variant="outline"
              disabled={!items.length}
              onClick={copy}
            >
              {copied ? <Check /> : <Copy />}复制当前页 IP
            </Button>
          </div>
        </div>
        <div className="flex flex-col flex-wrap gap-3 p-4 sm:flex-row sm:p-5">
          <div className="relative min-w-48 flex-1 sm:max-w-sm">
            <Search className="pointer-events-none absolute top-3 left-3 size-4 text-muted-foreground" />
            <Input
              aria-label="搜索 IP、节点、ASN 或服务商"
              placeholder="搜索 IP、节点、ASN 或服务商"
              className="pl-9"
              value={search}
              onChange={(e) => {
                setSearch(e.target.value);
                setPage(1);
              }}
            />
          </div>
          {[
            { label: "节点 DNS", value: nodeDNS, setValue: setNodeDNS },
            { label: "URL DNS", value: urlDNS, setValue: setURLDNS },
          ].map(({ label, value, setValue }) => (
            <Select key={label} value={value} onValueChange={value => { setValue(value); setPage(1); }}>
              <SelectTrigger aria-label={`${label}筛选`} className="w-full sm:w-44"><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value="all">全部{label}</SelectItem>
                {["synced", "not_synced", "disabled", "unknown"].map(status => (
                  <SelectItem key={status} value={status}>{label}：{dnsStatusLabel(status)}</SelectItem>
                ))}
              </SelectContent>
            </Select>
          ))}
          <Select value={region} onValueChange={value => { setRegion(value); setPage(1); }}>
            <SelectTrigger aria-label="地区筛选" className="w-full sm:w-44"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem value="all">全部地区</SelectItem>
              {countries.map(code => <SelectItem key={code} value={code}>{countryName(code)}</SelectItem>)}
              <SelectItem value="unknown">未知地区</SelectItem>
            </SelectContent>
          </Select>
          <Select value={provider} onValueChange={value => { setProvider(value); setPage(1); }}>
            <SelectTrigger aria-label="服务商筛选" className="w-full sm:w-56"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem value="all">全部服务商</SelectItem>
              {providers.map(value => <SelectItem key={value} value={`provider:${value}`}>{value}</SelectItem>)}
              <SelectItem value="missing">未填写服务商</SelectItem>
            </SelectContent>
          </Select>
          {filtersActive && <Button variant="ghost" onClick={clearFilters}>清除筛选</Button>}
        </div>
        <p className="px-5 pb-3 text-xs text-muted-foreground" role="status">
          匹配 {data.total} / {data.allTotal ?? data.total} 个 IP
          {locationsResolved < items.length ? ` · 地区查询中 ${locationsResolved}/${items.length}，筛选结果会随查询更新` : " · 地区信息已加载"}
        </p>
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1 px-5 pb-4 text-xs text-muted-foreground" aria-label="探针色条图例">
          <span className="inline-flex items-center gap-1.5"><i className="size-2.5 rounded-sm bg-emerald-500" />低延迟</span>
          <span className="inline-flex items-center gap-1.5"><i className="size-2.5 rounded-sm bg-amber-400" />中等延迟</span>
          <span className="inline-flex items-center gap-1.5"><i className="size-2.5 rounded-sm bg-rose-500" />高延迟 / 持续不可用</span>
          <span className="inline-flex items-center gap-1.5"><i className="size-2.5 rounded-sm bg-slate-200" />待确认 / 缺失 / 过期</span>
          <span>按 IP 地区分级 · 悬停查看阈值</span>
        </div>
        <Table className="min-w-[1232px] table-fixed">
          <TableHeader className="border-t bg-slate-50 text-xs [&_button]:px-0 [&_button]:text-xs">
            <TableRow>
              <TableHead className="sticky left-0 z-10 w-36 bg-slate-50 pl-4">IP 地址</TableHead>
              <TableHead className="w-[8.5%]">归属地</TableHead>
              <TableHead>ASN / 服务商</TableHead>
              <TableHead className="w-22">Ping 分级</TableHead>
              <TableHead className="w-[19%]" aria-sort={sort === "probe_delay" ? (direction === "asc" ? "ascending" : "descending") : "none"}>
                <Button variant="ghost" size="sm" onClick={() => toggleSort("probe_delay")} title="按在线探针最新有效延迟的平均值排序，无有效数据置后">
                  探针延迟{sort === "probe_delay" ? <SortIcon /> : <ArrowUpDown />}
                </Button>
              </TableHead>
              <TableHead className="w-28 text-right" title="最近 16 分钟所有探针的成功采样，按延迟升序保留前 95%（向上取整）后计算平均值">前 95% 样本均值</TableHead>
              <TableHead className="w-24 pl-3" aria-sort={sort === "checked_at" ? (direction === "asc" ? "ascending" : "descending") : "none"}>
                <Button variant="ghost" size="sm" onClick={() => toggleSort("checked_at")}>
                  最近测通{sort === "checked_at" ? <SortIcon /> : <ArrowUpDown />}
                </Button>
              </TableHead>
              <TableHead className="w-40" aria-sort={sort === "speed_test" ? (direction === "asc" ? "ascending" : "descending") : "none"} title="通过 HK2-gRPC 下载 100 MB；成功后每 4 小时复测，每 5 分钟检查缺失或失败的测速并重试">
                <Button variant="ghost" size="sm" onClick={() => toggleSort("speed_test")} title="按最新成功测速速度排序；无结果或失败的 IP 排在最后">
                  下载速度{sort === "speed_test" ? <SortIcon /> : <ArrowUpDown />}
                </Button>
              </TableHead>
              <TableHead className="w-25" title="最近一次节点和 URL DNS 同步结果">DNS 同步</TableHead>
              <TableHead className="w-26">操作</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {visible.map((item) => {
              const average = p95TrimmedProbeAverage(item.probe_delays || []);
              const latest = item.checks.reduce((a, b) =>
                a.checked_at > b.checked_at ? a : b,
              );
              const speedTestState = speedTests[item.ip];
              return (
                <TableRow key={item.ip} className="bg-white hover:bg-slate-50 [&>td]:py-3">
                  <TableCell className="sticky left-0 z-10 bg-inherit pl-4 align-top">
                    <button
                      type="button"
                      className="cursor-pointer rounded-sm text-left font-mono text-[13px] whitespace-normal wrap-anywhere hover:text-primary focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                      onClick={() => copyIP(item.ip)}
                      aria-label={`复制 ${item.ip}`}
                      title="点击复制 IP"
                    >
                      {item.ip}
                    </button>
                    <Link prefetch={false} className="mt-1 block w-fit text-xs text-primary hover:underline"
                      href={`/quality?ip=${encodeURIComponent(item.ip)}`}>查询质量档案</Link>
                  </TableCell>
                  <TableCell className="whitespace-normal wrap-anywhere align-top text-xs">
                    <IPLocationCell ip={item.ip} location={locations[item.ip]} onChange={location => {
                      locationCache.current[item.ip] = location;
                      setLocations(current => ({ ...current, [item.ip]: location }));
                      reload();
                    }} />
                  </TableCell>
                  <TableCell className="whitespace-normal wrap-anywhere align-top text-xs">
                    <p className="font-mono">{item.asn || "—"}</p>
                    <p className="mt-1 break-words text-muted-foreground">
                      {item.provider || "未填写"}
                    </p>
                  </TableCell>
                  <TableCell className="align-top text-sm">{({ t1: "T1", t2: "T2", unreachable: "双端无响应", slow: "超标", unknown: "未知" } as const)[item.probe_tier || "unknown"]}</TableCell>
                  <TableCell className="align-top">
                    {item.probe_delays?.length ? (
                      <div className="grid gap-0.5">
                        {item.probe_delays.map((probe) => (
                          <ProbeLatencyStrip key={probe.probe_id} probe={probe} ip={item.ip} location={locations[item.ip] ?? { country: item.country ?? "", region: "", city: "" }} />
                        ))}
                      </div>
                    ) : (
                      <span className="text-xs text-muted-foreground">尚未配置</span>
                    )}
                  </TableCell>
                  <TableCell className="text-right align-top text-sm tabular-nums">
                    {average == null ? "—" : `${average.toFixed(2)} ms`}
                  </TableCell>
                  <TableCell className="pl-3 align-top text-xs leading-5 whitespace-normal tabular-nums text-muted-foreground">
                    {formatTime(latest.checked_at)}
                  </TableCell>
                  <TableCell className="align-top">
                    <div className="flex flex-col items-start gap-1 whitespace-normal">
                      <Button variant="outline" size="sm" disabled={speedTestState?.loading} onClick={() => speedTest(item.ip)} aria-label={`测速 ${item.ip}`}>
                        {speedTestState?.loading ? <LoaderCircle className="animate-spin" /> : <Download />}
                        {speedTestState?.loading ? "测速中" : "测速"}
                      </Button>
                      {item.speed_test && <>
                        <p className={`inline-flex items-center gap-1.5 text-xs tabular-nums ${item.speed_passed ? "text-emerald-700" : "text-rose-700"}`}>
                          <i className={`size-2 rounded-full ${item.speed_passed ? "bg-emerald-500" : "bg-rose-500"}`} aria-hidden="true" />
                          {item.speed_test.success ? `${item.speed_test.speed_mib_s.toFixed(2)} MiB/s · ${(item.speed_test.duration_ms / 1000).toFixed(2)}s` : item.speed_test.failure_kind === "grpc_transport_forbidden" ? "gRPC 返回 403，IP 可用性未确认" : "最近测速失败 / 未达标"}
                        </p>
                        {(item.speed_test.first_http_ms ?? item.speed_test.reused_http_ms) != null && <p className="text-xs text-muted-foreground">
                          {item.speed_test.measurement_engine} · 首次 {item.speed_test.first_http_ms ?? "—"} ms · 复用 {item.speed_test.reused_http_ms ?? "—"} ms
                        </p>}
                        <p className="text-xs text-muted-foreground">{formatTime(item.speed_test.checked_at)}</p>
                        {!item.speed_test.success && item.speed_test.last_success_at && <p className="text-xs text-muted-foreground">
                          上次成功：{item.speed_test.speed_mib_s.toFixed(2)} MiB/s<br />{formatTime(item.speed_test.last_success_at)}
                        </p>}
                      </>}
                      {!item.speed_test && <p className="inline-flex items-center gap-1.5 text-xs text-rose-700"><i className="size-2 rounded-full bg-rose-500" aria-hidden="true" />尚无测速结果</p>}
                      {speedTestState?.error && <p className="max-w-36 text-xs text-destructive" title={speedTestState.error}>失败</p>}
                    </div>
                  </TableCell>
                  <TableCell className="align-top text-xs">
                    <div className="grid grid-cols-[auto_1fr] gap-2 leading-5">
                      <span className="text-muted-foreground">节点</span><StatusLight status={item.node_dns_status} label={dnsStatusLabel(item.node_dns_status)} />
                      <span className="text-muted-foreground">URL</span><StatusLight status={item.url_dns_status} label={dnsStatusLabel(item.url_dns_status)} />
                    </div>
                  </TableCell>
                  <TableCell className="align-top">
                    <div className="flex flex-col items-start gap-1">
                    <Button
                      variant="outline"
                      size="sm"
                      onClick={() => setLinkIP(item.ip)}
                      aria-label={`生成 ${item.ip} 节点`}
                    >
                      生成节点
                    </Button>
                    <Button
                      variant="ghost"
                      size="sm"
                      disabled={blacklisting[item.ip]}
                      onClick={() => blacklist(item.ip)}
                      aria-label={`屏蔽 ${item.ip}`}
                    >
                      {blacklisting[item.ip] ? (
                        <LoaderCircle className="animate-spin" />
                      ) : (
                        <Ban />
                      )}
                      {blacklisting[item.ip] ? "屏蔽中" : "屏蔽"}
                    </Button>
                    </div>
                  </TableCell>
                </TableRow>
              );
            })}
            {!visible.length && (
              <TableRow>
                <TableCell colSpan={10} className="h-44 text-center">
                  <p className="font-medium">
                    {data.allTotal ? "没有匹配的 IP" : "暂无可用 IP"}
                  </p>
                  <p className="mt-2 text-sm text-muted-foreground">
                    {data.allTotal
                      ? "调整搜索词、地区、服务商或 DNS 筛选后重试。"
                      : "暂时没有可见入口，请检查节点连通性和探针检测结果。"}
                  </p>
                  {filtersActive && <Button variant="outline" size="sm" className="mt-3" onClick={clearFilters}>清除筛选</Button>}
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
        <div className="flex flex-wrap items-center justify-between gap-3 border-t p-4 text-xs text-muted-foreground">
          <span aria-live="polite">
            共 {data.total} 个 IP
          </span>
          <ListPagination data={data} onPage={setPage} onSize={setSize} loading={refreshing}/>
        </div>
      </div>
    </div>
  );
}
