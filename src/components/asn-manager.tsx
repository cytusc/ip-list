"use client";

import { useState, useTransition } from "react";
import Link from "next/link";
import {
  ArrowUpRight,
  CircleAlert,
  CircleCheck,
  Globe2,
  Info,
  Layers,
  Loader2,
  Network,
  Pencil,
  Plus,
  RefreshCw,
  Search,
  Settings2,
  Trash2,
} from "lucide-react";
import { toast } from "sonner";
import { deleteASN, syncASN } from "@/app/actions";
import type { ASNRecord } from "@/lib/types";
import { formatDateTime, formatNumber } from "@/lib/format";
import { cn } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Badge } from "@/components/ui/badge";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import {
  AlertDialog,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { ASNForm } from "@/components/asn-form";
import { ASNConfigDialog } from "@/components/asn-config";
import { ListPagination } from "@/components/list-pagination";
import { usePagedList } from "@/components/use-paged-list";
import type { PageResult } from "@/lib/pagination";

type ASNPage = PageResult<ASNRecord> & {
  prefixTotal?: number;
  addressTotal?: number;
};

export function ASNManager({ initial }: { initial: PageResult<ASNRecord> }) {
  const [search, setSearch] = useState("");
  const { setSize,data, setData, setPage, refresh, loading, error } = usePagedList<ASNRecord>(
    "asns",
    initial,
    { search },
  );
  const page = data as ASNPage;
  const items = data.items;
  const [editor, setEditor] = useState<{ item: ASNRecord | null } | null>(null);
  const [configuring, setConfiguring] = useState<ASNRecord | null>(null);
  const [deleting, setDeleting] = useState<ASNRecord | null>(null);
  const [deleteError, setDeleteError] = useState("");
  const [syncing, setSyncing] = useState("");
  const [pending, startTransition] = useTransition();

  const stats = [
    {
      title: "ASN 总数",
      value: page.allTotal ?? data.total,
      suffix: "个",
      description: "已添加的自治系统",
      icon: Globe2,
      color: "bg-blue-50 text-blue-600",
    },
    {
      title: "IPv4 前缀",
      value: page.prefixTotal ?? 0,
      suffix: "个",
      description: "仅统计 IPv4 宣告网段",
      icon: Network,
      color: "bg-emerald-50 text-emerald-600",
    },
    {
      title: "IPv4 地址",
      value: page.addressTotal ?? 0,
      suffix: "个",
      description: "去重后的 IPv4 地址容量",
      icon: Layers,
      color: "bg-violet-50 text-violet-600",
    },
  ];

  async function handleSync(item: ASNRecord) {
    setSyncing(item.id);
    try {
      const result = await syncASN(item.id);
      if (!result.ok) {
        toast.error(result.error);
        return;
      }
      if (result.warning) toast.warning(result.warning);
      else toast.success(`AS${item.asn_number} 已同步`);
      refresh();
    } finally {
      setSyncing("");
    }
  }

  return (
    <>
      <div className="mb-8 flex flex-wrap items-center justify-between gap-4">
        <div>
          <div className="mb-2 flex items-center gap-2 text-xs text-muted-foreground">
            <span className="size-1.5 rounded-full bg-primary" />
            自治系统
          </div>
          <h1 className="text-[26px] font-semibold tracking-tight">ASN 管理</h1>
          <p className="mt-2 max-w-2xl text-sm text-muted-foreground">
            添加 ASN 后自动拉取 RIPEstat 的 ASN 概况与宣告前缀，仅保留 IPv4，并按 IP
            归属地区拆分网段。勾选地区后，<Link href="/probes" className="text-primary underline">连通性测试</Link>和 <Link href="/cf" className="text-primary underline">CF 优选</Link>才能选择对应网段。
          </p>
        </div>
        <Button onClick={() => setEditor({ item: null })} className="h-10">
          <Plus className="size-4" />
          添加 ASN
        </Button>
      </div>

      <div className="mb-8 grid gap-4 sm:grid-cols-3 xl:gap-6">
        {stats.map((stat) => (
          <div
            key={stat.title}
            className="flex justify-between rounded-xl border bg-white p-5 xl:p-6"
          >
            <div>
              <p className="text-xs font-medium text-muted-foreground">
                {stat.title}
              </p>
              <p className="mt-3 text-3xl font-semibold tabular-nums tracking-tight">
                {formatNumber(stat.value)}
                <span className="ml-2 text-xs font-normal text-muted-foreground">
                  {stat.suffix}
                </span>
              </p>
              <p className="mt-3 text-[11px] text-muted-foreground">
                {stat.description}
              </p>
            </div>
            <span
              className={cn(
                "flex size-10 items-center justify-center rounded-xl",
                stat.color,
              )}
            >
              <stat.icon className="size-5" />
            </span>
          </div>
        ))}
      </div>

      <section className="overflow-hidden rounded-xl border bg-white">
        <div className="flex flex-wrap items-center justify-between gap-3 border-b px-6 py-5">
          <div className="flex items-center gap-2.5">
            <h2 className="text-sm font-semibold">ASN 列表</h2>
            <Badge
              variant="secondary"
              className="rounded-md font-normal tabular-nums"
            >
              {data.total}
            </Badge>
          </div>
          <p className="text-xs text-muted-foreground">
            详情列出全部地区，配置决定扫描范围
          </p>
        </div>
        <div className="flex flex-wrap items-center justify-between gap-3 px-5 py-4">
          <div className="relative w-full sm:max-w-sm">
            <Search className="absolute top-3 left-3 size-4 text-slate-400" />
            <Input
              value={search}
              aria-label="搜索 ASN"
              onChange={(event) => {
                setSearch(event.target.value);
                setPage(1);
              }}
              placeholder="搜索 ASN、持有者、登记机构或备注…"
              className="h-10 bg-white pl-9"
            />
          </div>
          {loading && (
            <span className="flex items-center gap-1.5 text-xs text-muted-foreground">
              <Loader2 className="size-3.5 animate-spin" />
              正在刷新
            </span>
          )}
        </div>
        {error && (
          <p role="alert" className="px-5 pb-3 text-sm text-destructive">
            {error}
          </p>
        )}
        <Table>
          <TableHeader>
            <TableRow className="bg-slate-50/80 hover:bg-slate-50/80">
              <TableHead className="pl-6">ASN / 名称</TableHead>
              <TableHead>持有者 / 登记机构</TableHead>
              <TableHead className="text-right">IPv4 前缀</TableHead>
              <TableHead className="text-right">IPv4 地址</TableHead>
              <TableHead className="text-right">地区</TableHead>
              <TableHead className="hidden xl:table-cell">最近同步</TableHead>
              <TableHead className="pr-6 text-right">操作</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {items.map((item) => (
              <TableRow key={item.id} className="h-[82px]">
                <TableCell className="pl-6">
                  <div className="flex items-center gap-3">
                    <span className="hidden size-9 shrink-0 items-center justify-center rounded-lg border bg-slate-50 text-slate-500 lg:flex">
                      <Globe2 className="size-4" />
                    </span>
                    <div className="min-w-0">
                      <Link
                        href={`/asns/detail/?id=${item.id}`}
                        className="font-mono text-sm font-semibold hover:text-primary"
                      >
                        AS{item.asn_number}
                      </Link>
                      <p
                        className="mt-1 max-w-[220px] truncate text-xs text-muted-foreground"
                        title={item.name || item.description}
                      >
                        {item.name || item.description || "未填写名称"}
                      </p>
                    </div>
                  </div>
                </TableCell>
                <TableCell className="max-w-64 whitespace-normal text-xs">
                  <p className="line-clamp-2 text-slate-600" title={item.holder}>
                    {item.holder || "暂未获取持有者"}
                  </p>
                  <p className="mt-1 text-[11px] text-muted-foreground">
                    {[item.registry, item.registry_country, item.registered_on]
                      .filter(Boolean)
                      .join(" · ") || "登记信息待同步"}
                  </p>
                </TableCell>
                <TableCell className="text-right font-medium tabular-nums">
                  {formatNumber(item.prefix_count)}
                </TableCell>
                <TableCell className="text-right tabular-nums text-slate-600">
                  {formatNumber(item.address_count)}
                </TableCell>
                <TableCell className="text-right tabular-nums text-slate-600">
                  {item.region_count}
                </TableCell>
                <TableCell className="hidden text-xs text-muted-foreground xl:table-cell">
                  {item.last_error ? (
                    <span
                      className="flex items-center gap-1 text-red-600"
                      title={item.last_error}
                    >
                      <CircleAlert className="size-3.5" />
                      同步失败
                    </span>
                  ) : item.synced_at ? (
                    <span className="flex items-center gap-1 text-emerald-700">
                      <CircleCheck className="size-3.5" />
                      {formatDateTime(item.synced_at)}
                    </span>
                  ) : (
                    "待同步"
                  )}
                </TableCell>
                <TableCell className="pr-5 text-right">
                  <div className="flex justify-end gap-1">
                    <Button
                      variant="outline"
                      size="sm"
                      className="h-8 gap-1.5 px-2.5"
                      aria-label={`配置 AS${item.asn_number} 地区`}
                      title={
                        item.prefix_count
                          ? "配置扫描地区"
                          : "暂无可配置的地区前缀，请先同步"
                      }
                      disabled={!item.prefix_count}
                      onClick={() => setConfiguring(item)}
                    >
                      <Settings2 className="size-3.5" />
                      配置
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon"
                      aria-label={`查看 AS${item.asn_number} 详情`}
                      title="查看详情"
                      className="size-8 text-slate-500"
                      asChild
                    >
                      <Link href={`/asns/detail/?id=${item.id}`}>
                        <ArrowUpRight className="size-3.5" />
                      </Link>
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon"
                      aria-label={`同步 AS${item.asn_number}`}
                      title="重新同步"
                      className="size-8 text-slate-500"
                      disabled={syncing === item.id}
                      onClick={() => void handleSync(item)}
                    >
                      {syncing === item.id ? (
                        <Loader2 className="size-3.5 animate-spin" />
                      ) : (
                        <RefreshCw className="size-3.5" />
                      )}
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon"
                      aria-label={`编辑 AS${item.asn_number}`}
                      title="编辑"
                      className="size-8 text-slate-500"
                      onClick={() => setEditor({ item })}
                    >
                      <Pencil className="size-3.5" />
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon"
                      aria-label={`删除 AS${item.asn_number}`}
                      title="删除"
                      className="size-8 text-slate-500 hover:bg-red-50 hover:text-red-600"
                      onClick={() => {
                        setDeleting(item);
                        setDeleteError("");
                      }}
                    >
                      <Trash2 className="size-3.5" />
                    </Button>
                  </div>
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
        {!items.length && (
          <div className="flex min-h-64 flex-col items-center justify-center gap-3 p-8 text-center">
            <span className="mb-1 rounded-2xl border bg-slate-50 p-4">
              <Globe2 className="size-7 text-slate-400" />
            </span>
            <h3 className="text-sm font-medium">
              {data.allTotal ? "没有匹配的 ASN" : "还没有添加 ASN"}
            </h3>
            <p className="max-w-md text-xs leading-6 text-muted-foreground">
              {data.allTotal
                ? "尝试更换关键词。"
                : "添加 ASN 后会自动获取 ASN 概况与 IPv4 宣告网段，并按地区拆分展示。"}
            </p>
            {data.allTotal ? (
              <Button variant="outline" size="sm" onClick={() => setSearch("")}>
                清除搜索
              </Button>
            ) : (
              <Button
                variant="outline"
                size="sm"
                onClick={() => setEditor({ item: null })}
              >
                <Plus />
                添加 ASN
              </Button>
            )}
          </div>
        )}
        <ListPagination data={data} onPage={setPage} onSize={setSize} loading={loading} />
      </section>

      <p className="mt-5 flex items-start gap-2 text-xs leading-5 text-muted-foreground">
        <Info className="mt-0.5 size-3.5 shrink-0" />
        ASN 概况与宣告前缀来自 RIPEstat；地区按 MaxMind
        网段归属拆分，同一网段可能跨多个国家或城市，实际 IP
        归属可能不同。仅收录 IPv4 前缀。
      </p>

      {editor && (
        <ASNForm
          item={editor.item}
          onClose={() => setEditor(null)}
          onSaved={() => {
            if (!editor.item) setPage(1);
            refresh();
          }}
        />
      )}

      {configuring && (
        <ASNConfigDialog
          asn={configuring}
          open
          onSaved={(countries) => {
            setConfiguring((current) =>
              current ? { ...current, region_countries: countries } : current,
            );
            refresh();
          }}
          onOpenChange={(open) => {
            if (!open) setConfiguring(null);
          }}
        />
      )}

      <AlertDialog
        open={Boolean(deleting)}
        onOpenChange={(open) => {
          if (!open && !pending) setDeleting(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>
              删除 AS{deleting?.asn_number}？
            </AlertDialogTitle>
            <AlertDialogDescription>
              该 ASN 的概况、地区拆分和全部 IPv4 网段记录都会被永久移除，删除后无法恢复。
            </AlertDialogDescription>
          </AlertDialogHeader>
          {deleteError && (
            <p
              role="alert"
              className="rounded-md bg-red-50 p-3 text-sm text-red-700"
            >
              {deleteError}
            </p>
          )}
          <AlertDialogFooter>
            <AlertDialogCancel disabled={pending}>取消</AlertDialogCancel>
            <Button
              variant="destructive"
              disabled={pending}
              onClick={() => {
                if (!deleting) return;
                setDeleteError("");
                startTransition(async () => {
                  const result = await deleteASN(deleting.id);
                  if (result.ok) {
                    toast.success("ASN 已删除");
                    const removedId = deleting.id;
                    setData((previous) => {
                      const current = previous as ASNPage;
                      return {
                        ...previous,
                        items: previous.items.filter((item) => item.id !== removedId),
                        total: Math.max(0, previous.total - 1),
                        allTotal:
                          typeof previous.allTotal === "number"
                            ? Math.max(0, previous.allTotal - 1)
                            : undefined,
                        prefixTotal:
                          typeof current.prefixTotal === "number"
                            ? Math.max(
                                0,
                                current.prefixTotal - deleting.prefix_count,
                              )
                            : undefined,
                        addressTotal:
                          typeof current.addressTotal === "number"
                            ? Math.max(
                                0,
                                current.addressTotal - deleting.address_count,
                              )
                            : undefined,
                      };
                    });
                    setDeleting(null);
                  } else {
                    setDeleteError(result.error);
                  }
                });
              }}
            >
              {pending ? (
                <>
                  <Loader2 className="animate-spin" />
                  正在删除…
                </>
              ) : (
                "确认删除"
              )}
            </Button>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}
