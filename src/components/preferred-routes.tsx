"use client";

import { useEffect, useState } from "react";
import Link from "next/link";
import { useSearchParams } from "next/navigation";
import { RefreshCw } from "lucide-react";
import { api } from "@/lib/api";
import { countryName } from "@/components/ip-location";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";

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
            <p>共 {records.length} 条线路 · 当前在线 {records.filter(r => r.profile.online).length} · 有下载样本 {records.filter(r => r.profile.downloads > 0).length}</p>
            <Input className="max-w-xs" value={search} onChange={e => setSearch(e.target.value)}
              aria-label="搜索档案 IP" placeholder="搜索档案 IP" />
          </div>
          <p className="text-sm text-muted-foreground">按入口 IP 和运营商分别建档。五轮中至少三轮配对成功即建档，下载测速随后独立进行。在线状态取自近期 Ping。点击 IP 可在可用池搜索。</p>
          {!filtered.length && <p>{records.length ? "没有匹配的档案" : "当前协议暂无正式档案，普通配对仍可参与优选。"}</p>}
          <div className="grid gap-4 xl:grid-cols-2">
            {filtered.map(({ ip, line, profile: q }) => (
              <article key={ip + line} className="space-y-3 rounded-xl border bg-white p-4 text-sm">
                <div className="flex flex-wrap items-center gap-2">
                  {address(ip)} · {carriers[line]}
                  <span className={q.online ? "text-emerald-700" : "text-amber-800"}>{q.online ? "在线" : "未确认在线"}</span>
                  {q.recheck_requested && <span>待复测</span>}
                  {regions.map(([code, group]) => group[line][0] === ip &&
                    <span key={code} className="rounded bg-blue-50 px-2 py-1 text-primary">{code} 入选</span>)}
                </div>
                <table className="w-full text-right tabular-nums">
                  <thead className="bg-slate-50 text-xs text-muted-foreground">
                    <tr><th className="p-2 text-left">延迟 (ms)</th><th>P50</th><th className="pr-2">P95</th></tr>
                  </thead>
                  <tbody>
                    {([["Ping", q.ping_p50_ms, q.ping_p95_ms], ["URLTest", q.urltest_p50_ms, q.urltest_p95_ms], ["绝对差值", q.gap_p50_ms, q.gap_p95_ms]] as const)
                      .map(([name, median, high]) => (
                        <tr key={name} className="border-b"><th className="p-2 text-left font-normal">{name}</th>
                          <td>{median.toFixed(2)}</td><td className="pr-2">{high.toFixed(2)}</td></tr>
                      ))}
                  </tbody>
                </table>
                <p>配对 {q.paired}/5 · 下载 {q.downloads}/3 · {q.speed_mib_s == null ? "暂无有效网速" : `中位数 ${q.speed_mib_s.toFixed(2)} MiB/s`}</p>
                <p className="text-xs text-muted-foreground">测量于 {new Date(q.measured_at).toLocaleString("zh-CN")}</p>
              </article>
            ))}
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
