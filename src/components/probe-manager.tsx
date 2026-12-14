"use client";
import Link from "next/link";
import { useState, useTransition } from "react";
import { Activity, ArrowRight, Clock, History, Loader2, RotateCcw } from "lucide-react";
import { toast } from "sonner";
import { cancelScan, startScan } from "@/app/actions";
import { protocolLabels, connectivityLabel } from "@/lib/protocol";
import { availabilityTone, formatDuration, formatTime, percent } from "@/lib/cf";
import { networkAddressCount } from "@/lib/network";
import { ListPagination } from "@/components/list-pagination";
import { usePagedList } from "@/components/use-paged-list";
import type { PageResult } from "@/lib/pagination";
import { NewProbeDialog } from "@/components/probe-form";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import {
  Table,
  TableHeader,
  TableHead,
  TableRow,
  TableBody,
  TableCell,
} from "@/components/ui/table";
import {
  Select,
  SelectTrigger,
  SelectValue,
  SelectContent,
  SelectItem,
} from "@/components/ui/select";
import type {
  ActiveScan,
  ScanRecord,
  ScanRecordList,
  ScanNetwork,
} from "@/lib/types";

const statusText: Record<string, string> = {
  queued: "排队中",
  running: "检测中",
  waiting: "等待下轮",
  completed: "已完成",
  cancelled: "已停止",
  interrupted: "已中断",
};

export function ProbeList({
  initial,
}: {
  initial: ScanRecordList & PageResult<ScanRecord>;
}) {
  const [protocol,setProtocol]=useState("");
  const { setSize,data,setPage,refresh,loading,error}=usePagedList("scan-records",initial,{protocol},data=>(data as typeof initial).active ? 2000 : 10000);
  const [stopping,setStopping]=useState(false);
  const active=(data as typeof initial).active;
  const scanNetworks = (data as typeof initial).networks ?? [];
  const networkProgress = (data as typeof initial).network_progress;
  const protocols=["grpc",...Object.keys(protocolLabels)];
  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0 sm:flex-1">
          <div className="mb-2 flex items-center gap-2 text-xs text-muted-foreground">
            <Activity className="size-4" />
            节点检测
          </div>
          <h1 className="text-2xl font-semibold">连通性检测记录</h1>
          <p className="mt-2 max-w-2xl text-sm leading-6 text-muted-foreground">
            每轮检测保存为一条记录，可回看该轮的可用 IP、延迟与变化。仅使用 gRPC 检测，所有协议共用结果。
          </p>
          <p className="mt-1 max-w-2xl text-xs leading-5 text-muted-foreground">
            增量检测按未测 IP 分批推进；大网段每批最多检测 4096 个地址，同一网段可能有多条记录。下方显示的是本批进度和整个网段的 IP 总数。
          </p>
          <Link
            href="/available-ips"
            className="mt-2 inline-block text-sm text-primary underline underline-offset-4"
          >
            查看可用 IP
          </Link>
          <Link className="ml-4 text-sm text-primary underline" href="/asns">管理 ASN 扫描地区</Link>
        </div>
        <NewProbeDialog
          defaults={data.items[0]?.input}
          active={active}
          onStarted={() => refresh()}
        />
      </div>

      {error && (
        <p
          role="alert"
          className="rounded-lg border border-amber-200 bg-amber-50 p-4 text-sm text-amber-900"
        >
          {error}。正在自动重试，已有记录已保留。
        </p>
      )}

      {networkProgress && (
        <div className="rounded-xl border bg-white p-4 sm:px-5" aria-label="网段总体进度">
          <p className="text-sm font-medium">网段检测进度</p>
          <div className="mt-3 grid grid-cols-3 gap-3 text-sm tabular-nums">
            <div><p className="text-xs text-muted-foreground">ASN 地区分片</p><p className="mt-1 text-xl font-semibold">{networkProgress.total}</p></div>
            <div><p className="text-xs text-muted-foreground">至少完成一轮</p><p className="mt-1 text-xl font-semibold text-emerald-700">{networkProgress.completed}</p></div>
            <div><p className="text-xs text-muted-foreground">待完成（含检测中）</p><p className="mt-1 text-xl font-semibold text-primary">{networkProgress.pending}</p></div>
          </div>
          <p className="mt-3 text-xs leading-5 text-muted-foreground">仅统计 ASN 已勾选地区的分片；后台整批检测完成后计入覆盖，手工黑名单中的 IP 不检测。</p>
        </div>
      )}

      {active && (
        <ActiveBanner
          active={active}
          networks={scanNetworks}
          record={data.items.find(
            (item) =>
              item.job_id === active.job_id && item.round === active.round,
          )}
          stopping={stopping}
          onStop={async () => {
            setStopping(true);
            try {
              const result = await cancelScan(active.job_id);
              if (!result.ok) {
                toast.error(result.error);
                setStopping(false);
                return;
              }
              refresh();
            } catch {
              toast.error("停止失败，请重试");
              setStopping(false);
            }
          }}
        />
      )}

      {data.items.length || protocol ? (
        <>
          <div className="flex flex-wrap items-center justify-between gap-3">
            <p className="text-sm text-muted-foreground">
              共 {data.total} 条记录 · 保留 7 天
            </p>
            <Select
              value={protocol || "all"}
              onValueChange={(value) => {
                setProtocol(value === "all" ? "" : value);
                setPage(1);
              }}
            >
              <SelectTrigger className="w-44" aria-label="按协议筛选">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="all">全部协议</SelectItem>
                {protocols.map((value) => (
                  <SelectItem value={value} key={value}>
                    {value === "grpc" ? connectivityLabel : protocolLabels[value] || value}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          {!loading && !data.items.length && <p className="text-sm text-muted-foreground">该协议暂无记录，请切换筛选条件。</p>}
          <RecordTable
            items={data.items}
            networks={scanNetworks}
            active={active}
            onRetried={() => refresh()}
          />
          <ListPagination data={data} onPage={setPage} onSize={setSize} loading={loading}/>
        </>
      ) : (
        <div className="rounded-xl border border-dashed bg-white/60 px-6 py-14 text-center">
          <History className="mx-auto size-8 text-slate-300" />
          <p className="mt-3 text-sm font-medium">还没有检测记录</p>
          <p className="mt-1 text-sm text-muted-foreground">
            点击「新建检测」选择节点与网段，第一轮完成后会在这里留下记录。
          </p>
        </div>
      )}
    </div>
  );
}

function ActiveBanner({
  active,
  networks,
  record,
  stopping,
  onStop,
}: {
  active: ActiveScan;
  networks: ScanNetwork[];
  record?: ScanRecord;
  stopping: boolean;
  onStop: () => void;
}) {
  const running = active.status === "running";
  const done = active.total
    ? Math.round((active.completed / active.total) * 100)
    : 0;
  return (
    <div className="flex flex-col gap-3 rounded-xl border bg-white p-4 sm:flex-row sm:items-center sm:gap-4 sm:px-5">
      <div className="flex min-w-0 flex-1 items-start gap-3">
        <span
          className={`flex size-9 shrink-0 items-center justify-center rounded-full ${running ? "bg-blue-50 text-primary" : "bg-slate-100 text-slate-500"}`}
        >
          <Activity className={`size-4 ${running ? "animate-pulse" : ""}`} />
        </span>
        <div className="min-w-0 flex-1">
          <p className="flex flex-wrap items-center gap-2 text-sm font-medium">
            <span className="min-w-0 truncate">{active.node_name}</span>
            <span className="shrink-0">第 {active.round} 轮</span>
            <Badge variant="secondary" className="shrink-0">
              {statusText[active.status]}
            </Badge>
            {running && (
              <span className="font-normal text-muted-foreground tabular-nums">
                IP {active.completed} / {active.total}（{done}%）
              </span>
            )}
          </p>
          <p className="mt-1 truncate text-xs text-muted-foreground">
            {running
              ? `本轮可用 ${active.success} 个`
              : active.next_run_at
                ? `下一轮 ${formatTime(active.next_run_at)}`
                : "等待下一轮"}
            {active.interval_minutes
              ? ` · 自动巡检间隔 ${active.interval_minutes} 分钟`
              : ""}
          </p>
          <div className="mt-3 text-sm">
            <p className="mb-1 text-xs text-muted-foreground">{running ? "当前检测网段" : "本轮网段"}</p>
            <ASNRegionLabel input={record?.input} />
            <NetworkSummary cidrs={active.cidrs ?? record?.cidrs ?? []} networks={networks} />
          </div>
          {running && (
            <progress
              aria-label="检测进度"
              className="mt-2 h-1.5 w-full accent-blue-600"
              max={active.total || 1}
              value={active.completed}
            />
          )}
        </div>
      </div>
      <div className="flex shrink-0 items-center gap-2 sm:justify-end">
        {record && (
          <Button variant="ghost" size="sm" asChild>
            <Link href={`/probes/detail?id=${encodeURIComponent(record.id)}`}>查看本轮 →</Link>
          </Button>
        )}
        <Button variant="outline" size="sm" disabled={stopping} onClick={onStop}>
          {stopping ? "正在停止…" : active.interval_minutes ? "停止巡检" : "停止测试"}
        </Button>
      </div>
    </div>
  );
}

function RecordTable({
  items,
  networks,
  active,
  onRetried,
}: {
  items: ScanRecord[];
  networks: ScanNetwork[];
  active: ActiveScan | null;
  onRetried: () => void;
}) {
  const [cancellingQueued,setCancellingQueued]=useState("");
  async function stopQueued(jobID: string) {
    setCancellingQueued(jobID);
    try {
      const result = await cancelScan(jobID);
      if (!result.ok) {
        toast.error(result.error);
        return;
      }
      toast.success("已停止排队任务");
      onRetried();
    } catch {
      toast.error("停止失败，请重试");
    } finally {
      setCancellingQueued("");
    }
  }
  return (
    <>
      <div className="divide-y overflow-hidden rounded-xl border bg-white sm:hidden">
        {items.map((item) => {
          const rate = percent(item.success, item.completed);
          const networkTotal = item.cidrs.reduce((sum, cidr) => sum + networkAddressCount(cidr), BigInt(0));
          return (
            <div key={item.id} className="px-4 py-3">
              <Link
                href={`/probes/detail?id=${encodeURIComponent(item.id)}`}
                className="block transition-colors active:bg-muted/50"
              >
                <div className="flex items-start justify-between gap-3">
                  <div className="min-w-0">
                    <ASNRegionLabel input={item.input} />
                    <NetworkSummary cidrs={item.cidrs} networks={networks} />
                    <p className="mt-0.5 text-xs text-muted-foreground">
                      {item.scope === "incremental" ? "增量 · 当前批次" : `第 ${item.round} 轮 · ${item.scope === "available" ? "复测" : "全量"}`}
                    </p>
                  </div>
                  <Badge
                    variant="outline"
                    className={`shrink-0 ${item.status === "running" ? "text-primary" : ""}`}
                  >
                    {statusText[item.status] ?? item.status}
                  </Badge>
                </div>
                <dl className="mt-2.5 grid grid-cols-2 gap-x-3 gap-y-1 text-xs text-muted-foreground">
                  <div className="flex gap-1">
                    <dt>本批可用 / 已测</dt>
                    <dd className="font-medium text-foreground tabular-nums">
                      {item.success} / {item.completed}
                    </dd>
                  </div>
                  {item.scope === "incremental" && (
                    <div className="col-span-2 text-muted-foreground">
                      本批目标 {item.total.toLocaleString()} · 网段总数 {networkTotal.toLocaleString()} IP
                    </div>
                  )}
                  <div className="flex gap-1">
                    <dt>可用率</dt>
                    <dd className={`tabular-nums ${availabilityTone(rate)}`}>
                      {rate == null ? "—" : `${rate}%`}
                    </dd>
                  </div>
                  <div className="flex gap-1">
                    <dt>开始</dt>
                    <dd className="tabular-nums">{formatTime(item.started_at)}</dd>
                  </div>
                  <div className="flex gap-1">
                    <dt>耗时</dt>
                    <dd className="tabular-nums">
                      {formatDuration(item.started_at, item.finished_at)}
                    </dd>
                  </div>
                </dl>
              </Link>
              {item.status === "interrupted" && !!item.input?.cidrs?.length && (
                <div className="mt-3 flex justify-end">
                  <RetryScanButton
                    item={item}
                    disabled={active?.protocol === item.protocol}
                    onRetried={onRetried}
                  />
                </div>
              )}
            </div>
          );
        })}
      </div>
      <div className="hidden overflow-hidden rounded-xl border bg-white sm:block">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead className="pl-5">开始时间</TableHead>
              <TableHead>网段 / 运营商</TableHead>
              <TableHead className="w-32">轮次</TableHead>
              <TableHead className="w-36">本批可用 / 已测</TableHead>
              <TableHead className="w-24">可用率</TableHead>
              <TableHead className="w-28">耗时</TableHead>
              <TableHead className="w-24">状态</TableHead>
              <TableHead className="w-24 pr-5 text-right">操作</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {items.map((item) => {
              const rate = percent(item.success, item.completed);
              const networkTotal = item.cidrs.reduce((sum, cidr) => sum + networkAddressCount(cidr), BigInt(0));
              return (
                <TableRow key={item.id} className="group relative">
                  <TableCell className="pl-5 text-sm tabular-nums text-muted-foreground">
                    {formatTime(item.started_at)}
                  </TableCell>
                  <TableCell>
                    <Link
                      href={`/probes/detail?id=${encodeURIComponent(item.id)}`}
                      className="font-medium after:absolute after:inset-0 after:content-[''] group-hover:text-primary"
                    >
                      <ASNRegionLabel input={item.input} />
                      <NetworkSummary cidrs={item.cidrs} networks={networks} />
                    </Link>
                  </TableCell>
                  <TableCell className="text-sm text-muted-foreground">
                    {item.scope === "incremental" ? "增量 · 当前批次" : `第 ${item.round} 轮 · ${item.scope === "available" ? "复测可用" : "全量"}`}
                  </TableCell>
                  <TableCell className="text-sm tabular-nums">
                    <span className="font-medium text-emerald-700">
                      {item.success}
                    </span>
                    <span className="text-muted-foreground">
                      {" "}
                      / {item.completed}
                    </span>
                    {item.scope === "incremental" ? (
                      <p className="mt-1 text-[11px] text-muted-foreground">
                        本批目标 {item.total.toLocaleString()} · 网段总数 {networkTotal.toLocaleString()} IP
                      </p>
                    ) : item.completed < item.total ? (
                      <p className="mt-1 text-[11px] text-muted-foreground">本轮目标 {item.total.toLocaleString()} 个</p>
                    ) : null}
                  </TableCell>
                  <TableCell>
                    {rate == null ? (
                      <span className="text-sm text-muted-foreground">—</span>
                    ) : (
                      <span
                        className={`text-sm tabular-nums ${availabilityTone(rate)}`}
                      >
                        {rate}%
                      </span>
                    )}
                  </TableCell>
                  <TableCell className="text-sm tabular-nums text-muted-foreground">
                    <span className="inline-flex items-center gap-1">
                      <Clock className="size-3.5" />
                      {formatDuration(item.started_at, item.finished_at)}
                    </span>
                  </TableCell>
                  <TableCell>
                    <Badge
                      variant="outline"
                      className={
                        item.status === "running" ? "text-primary" : undefined
                      }
                    >
                      {statusText[item.status] ?? item.status}
                    </Badge>
                  </TableCell>
                  <TableCell className="pr-5 text-right">
                    <span className="relative z-10 inline-flex items-center gap-2">
                      {item.status === "queued" && (
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          disabled={cancellingQueued === item.job_id}
                          onClick={() => stopQueued(item.job_id)}
                        >
                          {cancellingQueued === item.job_id ? "正在停止…" : "停止"}
                        </Button>
                      )}
                      {item.status === "interrupted" && !!item.input?.cidrs?.length && (
                        <RetryScanButton
                          item={item}
                          disabled={active?.protocol === item.protocol}
                          onRetried={onRetried}
                        />
                      )}
                      <Link
                        href={`/probes/detail?id=${encodeURIComponent(item.id)}`}
                        className="inline-flex items-center gap-1 text-sm text-primary hover:underline"
                      >
                        查看
                        <ArrowRight className="size-3.5" />
                      </Link>
                    </span>
                  </TableCell>
                </TableRow>
              );
            })}
          </TableBody>
        </Table>
      </div>
    </>
  );
}

function ASNRegionLabel({ input }: { input?: ScanRecord["input"] }) {
  if (!input || input.source !== "asn_region" || !input.asn_number) return null;
  return (
    <p className="mb-1 text-[11px] font-medium text-muted-foreground">
      AS{input.asn_number} · {input.country || "地区"} 地区
    </p>
  );
}

function NetworkSummary({ cidrs, networks }: { cidrs: string[]; networks: ScanNetwork[] }) {
  if (!cidrs.length) return <span className="text-muted-foreground">暂无网段信息</span>;
  return <div className="space-y-2">
    {cidrs.map((cidr) => {
      const network = networks.find((item) => item.cidr === cidr);
      return <div key={cidr} className="min-w-0">
        <p className="break-all font-mono text-sm font-medium">{cidr}</p>
        <p className="mt-0.5 break-words text-xs font-normal text-muted-foreground">
          {[network?.name, network?.provider || "未知运营商", network?.asn].filter(Boolean).join(" · ")}
        </p>
      </div>;
    })}
  </div>;
}

function RetryScanButton({
  item,
  disabled,
  onRetried,
}: {
  item: ScanRecord;
  disabled: boolean;
  onRetried: () => void;
}) {
  const [pending, startTransition] = useTransition();
  return (
    <Button
      type="button"
      variant="outline"
      size="sm"
      className="relative z-10"
      disabled={disabled || pending}
      title={disabled ? "同一协议已有检测任务运行" : undefined}
      onClick={() => {
        startTransition(async () => {
          const result = await startScan({
            ...item.input,
            interval_minutes: 0,
            incremental: false,
          });
          if (!result.ok) {
            toast.error(result.error);
            return;
          }
          toast.success("已重新开始全量检测");
          onRetried();
        });
      }}
    >
      {pending ? <Loader2 className="animate-spin" /> : <RotateCcw />}
      重试
    </Button>
  );
}
