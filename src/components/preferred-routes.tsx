"use client";

import { useEffect, useState } from "react";
import Link from "next/link";
import { useSearchParams } from "next/navigation";
import { RefreshCw } from "lucide-react";
import { api } from "@/lib/api";
import { countryName } from "@/components/ip-location";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { ListPagination } from "@/components/list-pagination";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";

const carriers = { telecom: "电信", unicom: "联通" };
type Carrier = keyof typeof carriers;
const lines = Object.keys(carriers) as Carrier[];
type Profile = {
  online: boolean;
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
};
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

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    api<Result>(`/available-ips/preferred?protocol=${protocol}`, { signal })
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
  }, [protocol, version]);

  const regions = Object.entries(result?.countries ?? {}).sort(([a], [b]) => a.localeCompare(b));
  const records = Object.entries(result?.quality ?? {}).flatMap(([ip, group]) =>
    lines.flatMap(line => {
      const profile = group[line];
      return profile ? [{ ip, line, profile }] : [];
    }),
  );
  const filtered = records.filter(row => row.ip.includes(search.trim()));
  const currentPage = Math.min(page, Math.max(1, Math.ceil(filtered.length / pageSize)));
  const start = (currentPage - 1) * pageSize;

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
            <p>{Object.keys(result.quality).length} 个 IP · {records.length} 条线路 · 当前在线 {records.filter(r => r.profile.online).length} · 有下载样本 {records.filter(r => r.profile.downloads > 0).length}</p>
            <Input className="max-w-xs" value={search} onChange={e => { setSearch(e.target.value); setPage(1); }}
              aria-label="搜索档案 IP" placeholder="搜索档案 IP" />
          </div>
          <p className="text-sm text-muted-foreground">按入口 IP 和运营商分别建档。五轮中至少三轮配对成功即建档，下载测速随后独立进行。在线状态取自近期 Ping。点击 IP 可在可用池搜索。</p>
          <div className="overflow-hidden rounded-xl border bg-white">
            <Table aria-label="质量档案" className="tabular-nums">
              <TableHeader className="bg-slate-50">
                <TableRow>
                  <TableHead className="sticky left-0 z-10 bg-slate-50 pl-4">入口 IP</TableHead>
                  <TableHead>运营商</TableHead>
                  <TableHead>状态</TableHead>
                  <TableHead>入选地区</TableHead>
                  {["Ping", "URLTest", "绝对差值"].map(name => (
                    <TableHead key={name} className="py-2 text-right">
                      {name} (ms)
                      <span className="block text-xs font-normal text-muted-foreground">P50 / P95</span>
                    </TableHead>
                  ))}
                  <TableHead className="text-right">配对</TableHead>
                  <TableHead className="text-right">下载</TableHead>
                  <TableHead className="text-right">网速中位数 (MiB/s)</TableHead>
                  <TableHead className="pr-4 text-right">测量时间</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {filtered.slice(start, start + pageSize).map(({ ip, line, profile: q }) => (
                  <TableRow key={ip + line} className="group">
                    <TableCell className="sticky left-0 bg-white pl-4 group-hover:bg-slate-50">{address(ip)}</TableCell>
                    <TableCell>{carriers[line]}</TableCell>
                    <TableCell>
                      <span className={q.online ? "text-emerald-700" : "text-amber-800"}>{q.online ? "在线" : "未确认在线"}</span>
                      {q.recheck_requested && <span className="ml-2 text-xs">待复测</span>}
                    </TableCell>
                    <TableCell>{regions.filter(([, group]) => group[line][0] === ip).map(([code]) => code).join("、") || "—"}</TableCell>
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
                {records.length ? "没有匹配的档案" : "当前协议暂无正式档案，普通配对仍可参与优选。"}
              </p>
            )}
            <ListPagination data={{ total: filtered.length, page: currentPage, pageSize }} onPage={setPage}
              onSize={size => { setPageSize(size); setPage(1); }} loading={loading} />
          </div>
        </>
      ) : (
        <>
          <p className="text-sm leading-6 text-muted-foreground">
            每个地区的电信、联通各选一条，Ping 与绝对差值之和越低越优。已建档线路按在线状态和 P95 评估，其余使用近 24 小时的有效配对。点击 IP 可在可用池搜索。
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
