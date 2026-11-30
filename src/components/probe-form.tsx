"use client";
import Link from "next/link";
import { useState, useTransition } from "react";
import { Loader2, Play, Plus } from "lucide-react";
import { toast } from "sonner";
import { startScan } from "@/app/actions";
import { nodeProtocol, protocolLabels, connectivityLabel } from "@/lib/protocol";
import { networkAddressCount as size } from "@/lib/network";
import { NetworkSelector } from "@/components/network-selector";
import { useListOptions } from "@/components/use-list-options";
import { ListPagination } from "@/components/list-pagination";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Dialog,
  DialogTrigger,
  DialogContent,
  DialogHeader,
  DialogTitle,
  DialogDescription,
} from "@/components/ui/dialog";
import {
  Select,
  SelectTrigger,
  SelectValue,
  SelectContent,
  SelectItem,
} from "@/components/ui/select";
import type { ActiveScan, Node, Network, ScanInput } from "@/lib/types";

/** 检测配置收在弹窗里，列表只负责展示历史记录。 */
export function NewProbeDialog({
  nodes,
  networks,
  defaults,
  active,
  onStarted,
}: {
  nodes: Node[];
  networks: Network[];
  defaults?: ScanInput | null;
  active: ActiveScan | null;
  onStarted?: () => void;
}) {
  const [open, setOpen] = useState(false);
  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogTrigger asChild>
        <Button>
          <Plus />
          新建检测
        </Button>
      </DialogTrigger>
      <DialogContent className="max-h-[90dvh] overflow-x-hidden overflow-y-auto [&>*]:min-w-0 sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>新建连通性检测</DialogTitle>
          <DialogDescription>
            选择一个 gRPC 样本节点与若干网段，后台逐 IP 检测；所有协议共用检测结果。
          </DialogDescription>
        </DialogHeader>
        {active && (
          <p className="rounded-lg border border-blue-200 bg-blue-50 p-3 text-sm text-blue-900">
            {active.node_name}（
            {active.protocol === "grpc" ? connectivityLabel : protocolLabels[active.protocol] || active.protocol}）正在
            {active.status === "waiting" ? "等待下一轮" : "检测"}
            。所有协议共用一个检测任务，请等待完成或先停止当前任务。
          </p>
        )}
        <ProbeForm
          nodes={nodes}
          networks={networks}
          defaults={defaults}
          activeProtocol={active?.protocol}
          onStarted={onStarted}
          onDone={() => setOpen(false)}
        />
      </DialogContent>
    </Dialog>
  );
}

function ProbeForm({
  defaults,
  activeProtocol,
  onStarted,
  onDone,
}: {
  nodes: Node[];
  networks: Network[];
  defaults?: ScanInput | null;
  activeProtocol?: string;
  onStarted?: () => void;
  onDone: () => void;
}) {
  const nodeOptions=useListOptions<Node>("nodes",defaults?.node_id ? [defaults.node_id] : [],{connectivity:"grpc"});
  const networkOptions=useListOptions<Network>("asn-scan-ranges",defaults?.cidrs);
  const nodes=nodeOptions.items,networks=networkOptions.items;
  const [nodeID, setNodeID] = useState(
    () =>
      defaults?.node_id ??
      "",
  );
  const [networkIDs, setNetworkIDs] = useState<string[]>(() =>
    defaults?.cidrs ?? [],
  );
  const availableNodes=[...new Map([...nodeOptions.data.items,...nodes.filter(node=>node.id===nodeID)].map(node=>[node.id,node])).values()].filter(node=>node.enabled && ["vless/grpc","trojan/grpc"].includes(nodeProtocol(node.share_uri)));
  const [url, setURL] = useState(
    () => defaults?.url || "https://www.gstatic.com/generate_204",
  );
  const [timeout, setTimeoutMs] = useState(() => defaults?.timeout_ms ?? 5000);
  const [concurrency, setConcurrency] = useState(
    () => defaults?.concurrency === 5 ? 64 : (defaults?.concurrency ?? 64),
  );
  const [incremental, setIncremental] = useState(
    () => defaults?.incremental ?? true,
  );
  const [error, setError] = useState("");
  const [pending, startTransition] = useTransition();
  const validNode = availableNodes.some((node) => node.id === nodeID);
  const selected = networks.filter((network) =>
    networkIDs.includes(network.id),
  );
  const upperCount = selected.reduce(
    (sum, network) => sum + size(network.cidr),
    BigInt(0),
  );
  const tooLarge = !incremental && upperCount > BigInt(4096);
  // 所有协议共用 gRPC 检测任务。
  const blocked = !!activeProtocol;
  const busy = pending || blocked;
  return (
    <form
      className="space-y-5"
      onSubmit={(event) => {
        event.preventDefault();
        setError("");
        startTransition(async () => {
          try {
            const result = await startScan({
              node_id: nodeID,
              cidrs: selected.map((network) => network.cidr),
              url,
              timeout_ms: timeout,
              concurrency,
              incremental,
            });
            if (!result.ok) {
              setError(result.error);
              return;
            }
            onDone();
            onStarted?.();
            toast.success("检测已加入队列");
          } catch {
            setError("启动请求失败，请稍后重试");
          }
        });
      }}
    >
      <div className="grid gap-5 sm:grid-cols-2">
        <div className="space-y-2">
          <Label htmlFor="probe-node">测试节点</Label>
          <Select
            value={nodeID}
            onValueChange={setNodeID}
            disabled={busy}
          >
            <SelectTrigger
              id="probe-node"
              className="w-full min-w-0 [&_[data-slot=select-value]]:block [&_[data-slot=select-value]]:truncate"
            >
              <SelectValue placeholder="请选择已导入的 gRPC 节点" />
            </SelectTrigger>
            <SelectContent>
              <Input aria-label="搜索检测节点" value={nodeOptions.search} onChange={event=>nodeOptions.setSearch(event.target.value)} placeholder="搜索节点" onKeyDown={event=>event.stopPropagation()}/>
              {availableNodes.map((node) => (
                <SelectItem value={node.id} key={node.id}>
                  {node.name} ·{" "}
                  {protocolLabels[nodeProtocol(node.share_uri)] ||
                    nodeProtocol(node.share_uri)}
                </SelectItem>
              ))}
              <ListPagination data={nodeOptions.data} onPage={nodeOptions.setPage} loading={nodeOptions.loading}/>
            </SelectContent>
          </Select>
          <p className="text-xs leading-5 text-muted-foreground">
            仅使用 gRPC 检测，结果供所有协议共用。仅替换样本节点的连接 IP，保留其他参数。
          </p>
          {!availableNodes.length && (
            <Link className="text-sm text-primary underline" href="/nodes">
              前往节点管理导入 gRPC 链接
            </Link>
          )}
        </div>
        <div className="space-y-2">
          <Label htmlFor="probe-url">检测网址</Label>
          <Input
            id="probe-url"
            type="url"
            required
            value={url}
            onChange={(event) => setURL(event.target.value)}
            maxLength={2048}
            disabled={busy}
          />
          <p className="text-xs leading-5 text-muted-foreground">
            通过代理连通检测网址并返回延迟即视为可用，不测试 HTTP 状态码。
          </p>
        </div>
      </div>
      <fieldset disabled={busy} className="space-y-3">
        <legend className="mb-2 text-sm font-medium">选择 ASN 已勾选地区的网段</legend>
        <NetworkSelector
          networks={networks}
          options={networkOptions}
          value={networkIDs}
          onChange={setNetworkIDs}
          disabled={busy}
        />
        <p className="text-xs leading-5 text-muted-foreground">
          已选 {selected.length} 个网段，地址总数上限 {upperCount.toString()}
          （重叠地址自动去重）。每次最多检测 4096 个 IP；增量模式仅计算未检测地址。
        </p>
        {tooLarge && (
          <p role="alert" className="text-sm text-destructive">
            所选网段超过单批上限，请减少所选网段。
          </p>
        )}
      </fieldset>
      <div className="space-y-3 rounded-lg bg-slate-50 p-4">
        <Label htmlFor="patrol-interval">检测方式</Label>
        <Select
          value={incremental ? "incremental" : "0"}
          onValueChange={(value) => setIncremental(value === "incremental")}
          disabled={busy}
        >
          <SelectTrigger id="patrol-interval" className="w-full sm:w-64">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="incremental">增量检测 · 仅检测新增 IP</SelectItem>
            <SelectItem value="0">全量检测 · 单次</SelectItem>
          </SelectContent>
        </Select>
        {incremental && (
          <p className="text-xs leading-5 text-muted-foreground">
            跳过已检测的 IP（含失败结果），仅检测新增或上次未完成的地址，保留已有结果。需要复测时选择全量检测。
          </p>
        )}
      </div>
      <div className="flex flex-wrap items-end gap-4">
        <div className="space-y-2">
          <Label htmlFor="probe-timeout">单 IP 超时（毫秒）</Label>
          <Input
            id="probe-timeout"
            className="w-44"
            type="number"
            min={1000}
            max={15000}
            required
            value={timeout}
            disabled={busy}
            onChange={(event) => setTimeoutMs(Number(event.target.value))}
          />
        </div>
        <div className="space-y-2">
          <Label htmlFor="probe-concurrency">并发数</Label>
          <Input
            id="probe-concurrency"
            className="w-28"
            type="number"
            min={1}
            max={64}
            required
            value={concurrency}
            disabled={busy}
            onChange={(event) => setConcurrency(Number(event.target.value))}
          />
        </div>
      </div>
      <p className="text-xs text-muted-foreground">
        默认并发 64；使用 Xray 时所有节点任务合计最多同时检测 64 个 IP，排队不计入单 IP 超时。
      </p>
      <div className="flex flex-wrap justify-end gap-2">
        <Button type="button" variant="outline" onClick={onDone}>
          取消
        </Button>
        <Button
          type="submit"
          disabled={busy || !validNode || !selected.length || tooLarge}
        >
          {pending ? <Loader2 className="animate-spin" /> : <Play />}
          {pending ? "正在启动…" : incremental ? "开始增量检测" : "开始测试"}
        </Button>
      </div>
      {blocked && (
        <p className="text-sm text-amber-700">
          已有连通性检测任务在运行，请等待完成或先在列表中停止。
        </p>
      )}
      {error && (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      )}
    </form>
  );
}
