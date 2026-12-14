"use client";

import { useState, useTransition } from "react";
import {
  Server,
  Plus,
  Search,
  Pencil,
  Trash2,
  CircleCheck,
  CirclePause,
  Info,
  Loader2,
} from "lucide-react";
import { toast } from "sonner";
import { deleteNode } from "@/app/actions";
import type { Node } from "@/lib/types";
import { canProbe, nodeProtocol, protocolLabels } from "@/lib/protocol";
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
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  AlertDialog,
  AlertDialogContent,
  AlertDialogHeader,
  AlertDialogTitle,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogCancel,
} from "@/components/ui/alert-dialog";
import { NodeImport } from "@/components/node-import";
import { ConfigForm } from "@/components/config-form";
import { ListPagination } from "@/components/list-pagination";
import { usePagedList } from "@/components/use-paged-list";
import type { PageResult } from "@/lib/pagination";

export function ConfigManager({
  initial,
}: {
  initial: PageResult<Node>;
}) {
  const [search, setSearch] = useState("");
  const [status, setStatus] = useState("all");
  const { setSize,data,setData,setPage,refresh,loading,error}=usePagedList("nodes",initial,{search,status});
  const items=data.items;
  const [editor, setEditor] = useState<{ item: Node | null } | null>(
    null,
  );
  const [deleting, setDeleting] = useState<Node | null>(null);
  const [deleteError, setDeleteError] = useState("");
  const [pending, startTransition] = useTransition();
  const enabledCount=data.enabledCount ?? 0;
  const stats = [
    {
      title: `节点总数`,
      value: data.allTotal ?? data.total,
      description: `已添加的全部节点`,
      icon: Server,
      color: "bg-blue-50 text-blue-600",
    },
    {
      title: "已启用节点",
      value: enabledCount,
      description: `当前标记为启用的节点`,
      icon: CircleCheck,
      color: "bg-emerald-50 text-emerald-600",
    },
    {
      title: "已停用节点",
      value: (data.allTotal ?? data.total) - enabledCount,
      description: "保留配置，暂不参与检测",
      icon: CirclePause,
      color: "bg-amber-50 text-amber-600",
    },
  ];
  const addButton = (
    <Button onClick={() => setEditor({ item: null })} className="h-10">
      <Plus className="size-4" />
      新增节点
    </Button>
  );
  return (
    <>
      <div className="mb-8 flex flex-wrap items-center justify-between gap-4">
        <div>
          <div className="mb-2 flex items-center gap-2 text-xs text-muted-foreground">
            <span className="size-1.5 rounded-full bg-primary" />
            配置管理
          </div>
          <h1 className="text-[26px] font-semibold tracking-tight">
            节点管理
          </h1>
          <p className="mt-2 text-sm text-muted-foreground">
            管理检测用的样本节点。扫描范围由 ASN 管理中选定的地区提供。
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <NodeImport />
          {addButton}
        </div>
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
                {stat.value}
                <span className="ml-2 text-xs font-normal text-muted-foreground">
                  个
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
            <h2 className="text-sm font-semibold">节点列表</h2>
            <Badge
              variant="secondary"
              className="rounded-md font-normal tabular-nums"
            >
              {data.total}
            </Badge>
          </div>
          <p className="text-xs text-muted-foreground">
            管理节点的基础信息与启用状态
          </p>
        </div>
        <div className="flex flex-wrap items-center justify-between gap-3 px-5 py-4">
          <div className="relative w-full sm:max-w-xs">
            <Search className="absolute top-3 left-3 size-4 text-slate-400" />
            <Input
              value={search}
              aria-label={`搜索节点`}
              onChange={(event) => {
                setSearch(event.target.value);
                setPage(1);
              }}
              placeholder="搜索节点名称、地址或备注…"
              className="h-10 bg-white pl-9"
            />
          </div>
          <div className="flex flex-wrap gap-2">
            <Select
              value={status}
              onValueChange={(value) => {
                setStatus(value);
                setPage(1);
              }}
            >
              <SelectTrigger className="w-32 bg-white" aria-label="按状态筛选">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="all">全部状态</SelectItem>
                <SelectItem value="enabled">已启用</SelectItem>
                <SelectItem value="disabled">已停用</SelectItem>
              </SelectContent>
            </Select>
          </div>
        </div>
        {error && <p role="alert" className="px-5 pb-3 text-sm text-destructive">{error}</p>}
        <Table>
          <TableHeader>
            <TableRow className="bg-slate-50/80 hover:bg-slate-50/80">
              <TableHead className="pl-6">节点名称</TableHead>
              <TableHead>节点地址</TableHead>
              <TableHead>状态</TableHead>
              <TableHead className="hidden xl:table-cell">更新时间</TableHead>
              <TableHead className="pr-6 text-right">操作</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {items.map((item) => (
              <TableRow key={item.id} className="h-[78px]">
                <TableCell className="pl-6">
                  <div className="flex items-center gap-3">
                    <span className="hidden size-9 shrink-0 items-center justify-center rounded-lg border bg-slate-50 text-slate-500 lg:flex">
                      <Server className="size-4" />
                    </span>
                    <div className="min-w-0">
                      <p
                        className="max-w-[200px] truncate font-medium"
                        title={item.name}
                      >
                        {item.name}
                      </p>
                      <p
                        className="mt-1 max-w-[200px] truncate text-xs text-muted-foreground"
                        title={item.description}
                      >
                        {item.description || "暂无备注"}
                      </p>
                    </div>
                  </div>
                </TableCell>
                <TableCell className="font-mono text-xs text-slate-600">
                  {item.address.includes(":") ? `[${item.address}]` : item.address}:{item.port}
                  <NodeProtocol node={item} />
                </TableCell>
                <TableCell>
                  <Badge
                    variant="outline"
                    className={cn(
                      "gap-1.5 rounded-md border-0 px-2 py-1 text-[11px] font-normal",
                      item.enabled
                        ? "bg-emerald-50 text-emerald-700"
                        : "bg-slate-100 text-slate-600",
                    )}
                  >
                    <span
                      className={cn(
                        "size-1.5 rounded-full",
                        item.enabled ? "bg-emerald-500" : "bg-slate-400",
                      )}
                    />
                    {item.enabled ? "已启用" : "已停用"}
                  </Badge>
                </TableCell>
                <TableCell className="hidden text-xs text-muted-foreground xl:table-cell">
                  {new Date(item.updated_at).toLocaleString("zh-CN", {
                    timeZone: "Asia/Shanghai",
                    month: "2-digit",
                    day: "2-digit",
                    hour: "2-digit",
                    minute: "2-digit",
                    hour12: false,
                  })}
                </TableCell>
                <TableCell className="pr-5 text-right">
                  <div className="flex justify-end gap-1">
                    <Button
                      variant="ghost"
                      size="icon"
                      aria-label={`编辑${item.name}`}
                      title="编辑"
                      className="size-8 text-slate-500"
                      onClick={() => setEditor({ item })}
                    >
                      <Pencil className="size-3.5" />
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon"
                      aria-label={`删除${item.name}`}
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
              <Server className="size-7 text-slate-400" />
            </span>
            <h3 className="text-sm font-medium">
              {data.allTotal ? "没有匹配的配置" : `还没有节点配置`}
            </h3>
            <p className="max-w-sm text-xs leading-6 text-muted-foreground">
              {data.allTotal
                ? "尝试更换关键词，或清除筛选条件。"
                : "添加第一个节点，用于测试网段内 IP 的代理可用性。"}
            </p>
            {data.allTotal ? (
              <Button
                variant="outline"
                size="sm"
                onClick={() => {
                  setSearch("");
                  setStatus("all");
                  setPage(1);
                }}
              >
                清除筛选
              </Button>
            ) : (
              <Button
                variant="outline"
                size="sm"
                onClick={() => setEditor({ item: null })}
              >
                <Plus />
                新增节点
              </Button>
            )}
          </div>
        )}
        <ListPagination data={data} onPage={setPage} onSize={setSize} loading={loading}/>
      </section>
      <p className="mt-5 flex items-start gap-2 text-xs leading-5 text-muted-foreground">
        <Info className="mt-0.5 size-3.5 shrink-0" />
        仅启用的 VLESS 或 Trojan gRPC 节点可用于连通性测试。请到可用池查看检测结果。
      </p>
      {editor && (
        <ConfigForm
          item={editor.item}
          onClose={() => setEditor(null)}
          onSaved={refresh}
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
              删除节点「{deleting?.name}」？
            </AlertDialogTitle>
            <AlertDialogDescription>
              删除后无法恢复。
              对应节点的检测结果也将移除。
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
                  try {
                    const result = await deleteNode(deleting.id);
                    if (result.ok) {
                      toast.success(`节点已删除`);
                      const removedId = deleting.id;
                      setData((prev) => ({
                        ...prev,
                        items: prev.items.filter((item) => item.id !== removedId),
                        total: Math.max(0, prev.total - 1),
                        allTotal:
                          typeof prev.allTotal === "number"
                            ? Math.max(0, prev.allTotal - 1)
                            : undefined,
                      }));
                      setDeleting(null);
                    } else setDeleteError(result.error);
                  } catch {
                    setDeleteError("删除失败，请检查网络后重试");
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

function NodeProtocol({ node }: { node: Node }) {
  const protocol = nodeProtocol(node.share_uri);
  return (
    <p className="mt-1 font-sans">
      {protocolLabels[protocol] || (protocol ? "其他协议" : "未配置协议")}
      {canProbe(node) && <span className="ml-2 text-emerald-700">可作检测节点</span>}
    </p>
  );
}
