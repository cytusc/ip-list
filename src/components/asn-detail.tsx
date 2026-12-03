"use client";

import { useState } from "react";
import Link from "next/link";
import {
  ArrowLeft,
  Ban,
  CircleAlert,
  CircleCheck,
  Copy,
  Globe2,
  Info,
  Layers,
  Loader2,
  MapPin,
  Network,
  RefreshCw,
  Settings2,
} from "lucide-react";
import { toast } from "sonner";
import { api } from "@/lib/api";
import { syncASN } from "@/app/actions";
import type { ASNDetail, ASNPrefix } from "@/lib/types";
import { emptyPage } from "@/lib/paged-query";
import {
  formatCompactNumber,
  formatDateTime,
  formatNumber,
} from "@/lib/format";
import { countryFlag, countryName } from "@/components/ip-location";
import { ASNConfigDialog } from "@/components/asn-config";
import { ListPagination } from "@/components/list-pagination";
import { usePagedList } from "@/components/use-paged-list";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";

const emptyPrefixes = emptyPage<ASNPrefix>();

async function copyText(text: string, message: string) {
  if (!text) return;
  try {
    await navigator.clipboard.writeText(text);
    toast.success(message);
  } catch {
    toast.error("复制失败，请手动选择文本复制");
  }
}

export function ASNDetailView({ initial }: { initial: ASNDetail }) {
  const [detail, setDetail] = useState(initial);
  const [syncing, setSyncing] = useState(false);
  const [config, setConfig] = useState<{ countries: string[] } | null>(null);
  const asn = detail.asn;
  const prefixes = usePagedList("asn-prefixes", emptyPrefixes, { id: asn.id });

  async function handleSync() {
    setSyncing(true);
    try {
      const result = await syncASN(asn.id);
      if (!result.ok) {
        toast.error(result.error);
        return;
      }
      if (result.warning) toast.warning(result.warning);
      else toast.success(`AS${asn.asn_number} 已同步`);
      const { data } = await api<ASNDetail>(
        `/asns/${encodeURIComponent(asn.id)}`,
        { timeoutMs: 30000 },
      );
      setDetail(data);
      prefixes.refresh();
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "详情刷新失败");
    } finally {
      setSyncing(false);
    }
  }

  const pagePrefixes = prefixes.data.items.map((item) => item.prefix);
  const visibleRegions = detail.regions.map((region) => ({
    ...region,
    prefixes: prefixes.data.items.filter((item) => item.country === region.country),
  })).filter((region) => region.prefixes.length > 0);
  const mainCountry = detail.regions.find((region) => region.country)?.country;

  return (
    <>
      <div className="mb-5">
        <Link
          href="/asns"
          className="inline-flex items-center gap-1.5 text-xs text-muted-foreground hover:text-primary"
        >
          <ArrowLeft className="size-3.5" />
          返回 ASN 管理
        </Link>
      </div>

      <section className="rounded-xl border bg-white p-6">
        <div className="flex flex-wrap items-start justify-between gap-4">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <h1 className="font-mono text-2xl font-semibold tracking-tight">
                AS{asn.asn_number}
              </h1>
              <Badge
                variant="outline"
                className={
                  asn.announced
                    ? "gap-1.5 rounded-md border-0 bg-emerald-50 px-2 py-1 text-[11px] font-normal text-emerald-700"
                    : "gap-1.5 rounded-md border-0 bg-slate-100 px-2 py-1 text-[11px] font-normal text-slate-600"
                }
              >
                <span
                  className={
                    asn.announced
                      ? "size-1.5 rounded-full bg-emerald-500"
                      : "size-1.5 rounded-full bg-slate-400"
                  }
                />
                {asn.announced ? "已宣告" : "未宣告"}
              </Badge>
              <Badge variant="secondary" className="rounded-md font-normal">
                仅 IPv4
              </Badge>
              {!!detail.dead_prefix_count && (
                <Badge
                  variant="outline"
                  className="gap-1 rounded-md border-amber-200 bg-amber-50 font-normal text-amber-700"
                  title="整段 /24 全部失败后自动跳过，7 天后复测"
                >
                  <Ban className="size-3" />
                  自动跳过 {formatNumber(detail.dead_prefix_count)} 个失效 /24
                </Badge>
              )}
              {asn.last_error && (
                <Badge className="gap-1 rounded-md border-0 bg-red-50 font-normal text-red-700">
                  <CircleAlert className="size-3" />
                  同步异常
                </Badge>
              )}
            </div>
            <p className="mt-2 max-w-2xl break-words text-sm text-muted-foreground">
              {asn.name || asn.holder || "暂未获取 ASN 名称"}
            </p>
            {asn.name && asn.holder && (
              <p className="mt-1 max-w-2xl break-words text-xs text-muted-foreground">
                {asn.holder}
              </p>
            )}
            {mainCountry && (
              <p className="mt-2 flex items-center gap-1.5 text-xs text-muted-foreground">
                <span className="text-sm">{countryFlag(mainCountry)}</span>
                主要地区：{countryName(mainCountry)} · {mainCountry}
              </p>
            )}
          </div>
          <div className="flex flex-wrap gap-2">
            <Button
              variant="outline"
              className="h-9"
              disabled={!detail.regions.length}
              onClick={() => setConfig({ countries: asn.region_countries ?? [] })}
            >
              <Settings2 className="size-4" />
              地区配置
            </Button>
            <Button
              variant="outline"
              className="h-9"
              disabled={!pagePrefixes.length || prefixes.loading}
              onClick={() =>
                void copyText(
                  pagePrefixes.join("\n"),
                  `已复制本页 ${pagePrefixes.length} 个 IPv4 网段`,
                )
              }
            >
              <Copy className="size-4" />
              复制本页网段
            </Button>
            <Button className="h-9" disabled={syncing} onClick={() => void handleSync()}>
              {syncing ? (
                <Loader2 className="size-4 animate-spin" />
              ) : (
                <RefreshCw className="size-4" />
              )}
              {syncing ? "同步中…" : "同步数据"}
            </Button>
          </div>
        </div>

        {asn.last_error && (
          <p
            role="alert"
            className="mt-4 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs leading-5 text-red-700"
          >
            最近一次同步失败：{asn.last_error}
          </p>
        )}

        <div className="mt-6 grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
          {[
            {
              label: "IPv4 前缀",
              value: formatNumber(asn.prefix_count),
              title: `${asn.prefix_count} 个 IPv4 宣告网段`,
              icon: Network,
            },
            {
              label: "IPv4 地址",
              value: formatCompactNumber(asn.address_count),
              title: `${formatNumber(asn.address_count)} 个 IPv4 地址`,
              icon: Layers,
            },
            {
              label: "覆盖地区",
              value: String(asn.region_count),
              title: "按网段归属地拆分后的地区数量",
              icon: Globe2,
            },
            {
              label: "最近同步",
              value: asn.synced_at ? formatDateTime(asn.synced_at) : "待同步",
              title: asn.last_error ? asn.last_error : "最近一次成功同步的时间",
              icon: asn.synced_at ? CircleCheck : CircleAlert,
            },
          ].map((stat) => (
            <div key={stat.label} className="rounded-lg bg-slate-50 p-4">
              <p className="flex items-center gap-1.5 text-[11px] font-medium text-muted-foreground">
                <stat.icon className="size-3.5" />
                {stat.label}
              </p>
              <p
                className="mt-2 truncate text-xl font-semibold tabular-nums tracking-tight"
                title={stat.title}
              >
                {stat.value}
              </p>
            </div>
          ))}
        </div>

        <div className="mt-5 grid gap-x-8 gap-y-3 border-t pt-5 text-sm sm:grid-cols-2">
          <div>
            <p className="text-[11px] text-muted-foreground">持有者</p>
            <p className="mt-0.5 break-words">{asn.holder || "暂未获取"}</p>
          </div>
          <div>
            <p className="text-[11px] text-muted-foreground">登记机构 / 注册日期</p>
            <p className="mt-0.5">
              {[
                asn.registry,
                asn.registry_country,
                asn.registered_on,
              ]
                .filter(Boolean)
                .join(" · ") || "暂未获取"}
            </p>
          </div>
          <div>
            <p className="text-[11px] text-muted-foreground">创建时间</p>
            <p className="mt-0.5">{formatDateTime(asn.created_at)}</p>
          </div>
          <div>
            <p className="text-[11px] text-muted-foreground">备注</p>
            <p className="mt-0.5 break-words">
              {asn.description || "暂无备注"}
            </p>
          </div>
        </div>
      </section>

      <section className="mt-8">
        <div className="mb-4 flex flex-wrap items-end justify-between gap-3">
          <div>
            <h2 className="flex items-center gap-2 text-sm font-semibold">
              地区分布
              <Badge
                variant="secondary"
                className="rounded-md font-normal tabular-nums"
              >
                {detail.regions.length}
              </Badge>
            </h2>
            <p className="mt-1 text-xs text-muted-foreground">
              按网段归属地区自动拆分，仅统计 IPv4；未知地区汇总在最后。
            </p>
          </div>
          <p className="text-xs text-muted-foreground">
            共 {formatNumber(asn.prefix_count)} 个网段 ·{" "}
            {formatNumber(asn.address_count)} 个地址
          </p>
        </div>

        {visibleRegions.length ? (
          <div className="grid items-start gap-4 lg:grid-cols-2 2xl:grid-cols-3">
            {visibleRegions.map((region) => {
              const flag = countryFlag(region.country);
              const title = region.country
                ? `${countryName(region.country)} · ${region.country}`
                : "未知地区";
              const text = region.prefixes.map((item) => item.prefix).join("\n");
              return (
                <article
                  key={region.country || "unknown"}
                  className="rounded-xl border bg-white p-4"
                >
                  <div className="flex items-start justify-between gap-3 border-b pb-3">
                    <div className="flex min-w-0 items-center gap-2.5">
                      <span
                        className="flex size-9 shrink-0 items-center justify-center rounded-lg bg-slate-50 text-lg"
                        aria-hidden
                      >
                        {flag || <Globe2 className="size-4 text-slate-400" />}
                      </span>
                      <div className="min-w-0">
                        <p className="truncate text-sm font-semibold" title={title}>
                          {title}
                        </p>
                        <p
                          className="mt-0.5 text-[11px] text-muted-foreground"
                          title={`${formatNumber(region.address_count)} 个 IPv4 地址`}
                        >
                          {formatNumber(region.prefix_count)} 个网段 ·{" "}
                          {formatCompactNumber(region.address_count)} 个地址
                        </p>
                      </div>
                    </div>
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      aria-label={`配置${title}地区`}
                      title="把本地区加入 ASN 地区配置"
                      className="shrink-0 text-slate-500"
                      onClick={() =>
                        setConfig({
                          countries: Array.from(
                            new Set([
                              ...(asn.region_countries ?? []).map(
                                (country) => country || "__unknown__",
                              ),
                              region.country || "__unknown__",
                            ]),
                          ),
                        })
                      }
                    >
                      <Settings2 className="size-3.5" />
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      aria-label={`复制本页${title}的网段`}
                      title="复制本页该地区网段"
                      className="shrink-0 text-slate-500"
                      onClick={() =>
                        void copyText(
                          text,
                          `已复制 ${region.country || "未知地区"} 的 ${region.prefixes.length} 个网段`,
                        )
                      }
                    >
                      <Copy className="size-3.5" />
                    </Button>
                  </div>
                  <div className="mt-2 max-h-72 space-y-0.5 overflow-y-auto pr-1">
                    {region.prefixes.map((item) => (
                      <div
                        key={item.prefix}
                        className="group flex items-center justify-between gap-2 rounded-md px-2 py-1.5 hover:bg-slate-50"
                      >
                        <span className="font-mono text-xs text-slate-700">
                          {item.prefix}
                        </span>
                        <span className="flex min-w-0 items-center gap-1.5">
                          {item.city && (
                            <span
                              className="flex max-w-[140px] items-center gap-1 truncate text-[11px] text-muted-foreground"
                              title={item.city}
                            >
                              <MapPin className="size-3 shrink-0" />
                              <span className="truncate">{item.city}</span>
                            </span>
                          )}
                          <Button
                            variant="ghost"
                            size="icon-xs"
                            aria-label={`复制 ${item.prefix}`}
                            title="复制网段"
                            className="text-slate-400 opacity-100 transition-opacity sm:opacity-0 sm:group-hover:opacity-100 sm:focus-visible:opacity-100"
                            onClick={() =>
                              void copyText(item.prefix, `已复制 ${item.prefix}`)
                            }
                          >
                            <Copy className="size-3" />
                          </Button>
                        </span>
                      </div>
                    ))}
                  </div>
                </article>
              );
            })}
          </div>
        ) : detail.regions.length ? (
          !prefixes.error && <p className="py-8 text-center text-sm text-muted-foreground">正在加载网段…</p>
        ) : (
          <div className="flex min-h-56 flex-col items-center justify-center gap-3 rounded-xl border border-dashed bg-white p-8 text-center">
            <span className="rounded-2xl border bg-slate-50 p-4">
              <Network className="size-7 text-slate-400" />
            </span>
            <h3 className="text-sm font-medium">暂无 IPv4 宣告网段</h3>
            <p className="max-w-md text-xs leading-6 text-muted-foreground">
              该 ASN 当前可能没有宣告 IPv4 前缀，或首次同步尚未成功。可点击同步数据重新获取。
            </p>
            <Button variant="outline" size="sm" disabled={syncing} onClick={() => void handleSync()}>
              <RefreshCw className="size-3.5" />
              立即同步
            </Button>
          </div>
        )}
        {prefixes.error && <p role="alert" className="py-4 text-sm text-destructive">{prefixes.error}</p>}
        {!!detail.regions.length && <ListPagination data={prefixes.data} onPage={prefixes.setPage} onSize={prefixes.setSize} loading={prefixes.loading} />}
      </section>

      <p className="mt-6 flex items-start gap-2 text-xs leading-5 text-muted-foreground">
        <Info className="mt-0.5 size-3.5 shrink-0" />
        地区来自 RIPEstat 的 MaxMind GeoLite
        数据，按网段归属地区拆分；网段可能跨多个城市或国家，这里展示覆盖地址最多的地区。ASN
        概况与宣告前缀来自 RIPEstat，同步结果仅保留 IPv4；地址总数按去重后的容量统计，重叠网段不重复计数。
      </p>

      {config && (
        <ASNConfigDialog
          asn={asn}
          open
          initialDetail={detail}
          initialCountries={config.countries}
          onSaved={(countries) =>
            setDetail((current) => ({
              ...current,
              asn: { ...current.asn, region_countries: countries },
            }))
          }
          onOpenChange={(open) => {
            if (!open) setConfig(null);
          }}
        />
      )}
    </>
  );
}
