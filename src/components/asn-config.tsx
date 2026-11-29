"use client";

import Link from "next/link";
import { useRouter } from "next/navigation";
import { useEffect, useMemo, useState, useTransition, type FormEvent } from "react";
import {
  Activity,
  Check,
  Globe2,
  Info,
  Loader2,
  MapPin,
  Play,
  Search,
} from "lucide-react";
import { toast } from "sonner";
import { api } from "@/lib/api";
import { startScan } from "@/app/actions";
import { formatCompactNumber, formatNumber } from "@/lib/format";
import { networkAddressCount } from "@/lib/network";
import { countryFlag, countryName } from "@/components/ip-location";
import { useListOptions } from "@/components/use-list-options";
import type { ASNDetail, ASNRecord, Node } from "@/lib/types";
import { nodeProtocol, protocolLabels } from "@/lib/protocol";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { ListPagination } from "@/components/list-pagination";
import { cn } from "@/lib/utils";

function regionKey(country: string) {
  return country || "__unknown__";
}

function regionTitle(country: string) {
  return country ? `${countryName(country)} · ${country}` : "未知地区";
}

/**
 * ASN 地区测试配置：直接使用已同步的地区前缀发起连通性检测，不写入
 * networks 表，因此可以替代“网段配置”里的手工 CIDR 流程。
 */
export function ASNConfigDialog({
  asn,
  open,
  onOpenChange,
  initialDetail,
  initialCountries,
}: {
  asn: ASNRecord;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  initialDetail?: ASNDetail;
  initialCountries?: string[];
}) {
  const router = useRouter();
  const [detail, setDetail] = useState<ASNDetail | null>(() =>
    initialDetail?.asn.id === asn.id ? initialDetail : null,
  );
  const [loading, setLoading] = useState(
    () => initialDetail?.asn.id !== asn.id,
  );
  const [loadError, setLoadError] = useState("");
  const [selected, setSelected] = useState<Set<string>>(
    () => new Set(initialCountries ?? []),
  );
  const [nodeID, setNodeID] = useState("");
  const [url, setURL] = useState("https://www.gstatic.com/generate_204");
  const [timeout, setTimeoutMs] = useState(5000);
  const [concurrency, setConcurrency] = useState(64);
  const [incremental, setIncremental] = useState(true);
  const [error, setError] = useState("");
  const [pending, startTransition] = useTransition();
  const nodeOptions = useListOptions<Node>("nodes", [], { connectivity: "grpc" });

  useEffect(() => {
    if (!open || initialDetail?.asn.id === asn.id || detail) return;
    let cancelled = false;
    api<ASNDetail>(`/asns/${encodeURIComponent(asn.id)}`, { timeoutMs: 30000 })
      .then(({ data }) => {
        if (!cancelled) setDetail(data);
      })
      .catch((reason: unknown) => {
        if (!cancelled) {
          setLoadError(reason instanceof Error ? reason.message : "地区数据加载失败");
        }
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [open, asn.id, initialDetail, detail]);

  const availableNodes = useMemo(
    () =>
      [
        ...new Map(
          [...nodeOptions.data.items, ...nodeOptions.items].map((node) => [node.id, node]),
        ).values(),
      ].filter(
        (node) =>
          node.enabled &&
          ["vless/grpc", "trojan/grpc"].includes(nodeProtocol(node.share_uri)),
      ),
    [nodeOptions.data.items, nodeOptions.items],
  );

  const regions = detail?.regions ?? [];
  const selectedRegions = regions.filter((region) =>
    selected.has(regionKey(region.country)),
  );
  const selectedPrefixes = useMemo(
    () =>
      Array.from(
        new Set(selectedRegions.flatMap((region) => region.prefixes.map((item) => item.prefix))),
      ),
    [selectedRegions],
  );
  const selectedAddresses = selectedRegions.reduce(
    (sum, region) => sum + region.address_count,
    0,
  );
  const selectedPrefixCount = selectedPrefixes.length;
  const tooManyPrefixes = selectedPrefixCount > 1024;
  const tooLargeForFull =
    !incremental &&
    (selectedAddresses > 4096 ||
      selectedPrefixes.some((prefix) => networkAddressCount(prefix) > BigInt(4096)));
  const validNode = availableNodes.some((node) => node.id === nodeID);
  const canStart =
    !loading &&
    Boolean(detail) &&
    validNode &&
    selectedPrefixCount > 0 &&
    !tooManyPrefixes &&
    !tooLargeForFull &&
    !pending;

  function toggleRegion(country: string) {
    const key = regionKey(country);
    setSelected((current) => {
      const next = new Set(current);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  }

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setError("");
    if (!canStart) return;
    startTransition(async () => {
      try {
        const result = await startScan({
          node_id: nodeID,
          network_ids: [],
          cidrs: selectedPrefixes,
          url,
          timeout_ms: timeout,
          concurrency,
          interval_minutes: 0,
          full_every: 0,
          incremental,
        });
        if (!result.ok) {
          setError(result.error);
          return;
        }
        onOpenChange(false);
        const queued = result.job.queued === true || result.job.status === "queued";
        toast.success(
          queued
            ? `AS${asn.asn_number} 地区测试已加入队列，会自动开始`
            : `AS${asn.asn_number} 地区测试已开始`,
          { action: { label: "查看检测", onClick: () => router.push("/probes") } },
        );
      } catch {
        setError("启动请求失败，请稍后重试");
      }
    });
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (pending) return;
        onOpenChange(next);
      }}
    >
      <DialogContent className="max-h-[92dvh] overflow-x-hidden overflow-y-auto [&>*]:min-w-0 sm:max-w-3xl">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <Activity className="size-5 text-primary" />
            AS{asn.asn_number} 地区测试配置
          </DialogTitle>
          <DialogDescription>
            选择该 ASN 中要检测的地区，直接使用地区前缀发起连通性检测；不会写入
            “网段配置”。可连续提交多个配置，任务会进入队列依次执行，结果统一出现在
            连通性测试记录中。
          </DialogDescription>
        </DialogHeader>

        <form className="space-y-5" onSubmit={submit}>
          <section className="space-y-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <h3 className="text-sm font-semibold">选择地区</h3>
                <p className="mt-1 text-xs text-muted-foreground">
                  按 MaxMind 归属拆分，可多选；同一父段与子段重叠时会自动去重。
                </p>
              </div>
              <div className="flex gap-2">
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={!regions.length || pending}
                  onClick={() =>
                    setSelected(new Set(regions.map((region) => regionKey(region.country))))
                  }
                >
                  全选
                </Button>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  disabled={!selected.size || pending}
                  onClick={() => setSelected(new Set())}
                >
                  清空
                </Button>
              </div>
            </div>

            {loading ? (
              <div className="flex min-h-40 items-center justify-center rounded-xl border border-dashed bg-slate-50 text-sm text-muted-foreground">
                <Loader2 className="mr-2 size-4 animate-spin" />
                正在读取 ASN 地区数据…
              </div>
            ) : loadError ? (
              <p role="alert" className="rounded-lg border border-red-200 bg-red-50 p-3 text-sm text-red-700">
                {loadError}
              </p>
            ) : regions.length ? (
              <div className="grid max-h-[34dvh] gap-2 overflow-y-auto pr-1 sm:grid-cols-2">
                {regions.map((region) => {
                  const key = regionKey(region.country);
                  const checked = selected.has(key);
                  return (
                    <button
                      key={key}
                      type="button"
                      role="checkbox"
                      aria-checked={checked}
                      aria-label={`选择${regionTitle(region.country)}`}
                      onClick={() => toggleRegion(region.country)}
                      disabled={pending}
                      className={cn(
                        "flex min-w-0 items-center gap-3 rounded-xl border p-3 text-left transition-colors",
                        checked
                          ? "border-primary bg-primary/5"
                          : "bg-white hover:border-slate-300 hover:bg-slate-50",
                      )}
                    >
                      <span className="flex size-9 shrink-0 items-center justify-center rounded-lg bg-slate-100 text-lg" aria-hidden>
                        {countryFlag(region.country) || (
                          <Globe2 className="size-4 text-slate-400" />
                        )}
                      </span>
                      <span className="min-w-0 flex-1">
                        <span className="block truncate text-sm font-medium">
                          {regionTitle(region.country)}
                        </span>
                        <span className="mt-0.5 block text-[11px] text-muted-foreground">
                          {formatNumber(region.prefix_count)} 个网段 ·{" "}
                          {formatCompactNumber(region.address_count)} 个地址
                        </span>
                      </span>
                      <span
                        className={cn(
                          "flex size-5 shrink-0 items-center justify-center rounded-md border",
                          checked
                            ? "border-primary bg-primary text-white"
                            : "border-slate-300 bg-white text-transparent",
                        )}
                        aria-hidden
                      >
                        <Check className="size-3.5" />
                      </span>
                    </button>
                  );
                })}
              </div>
            ) : (
              <div className="rounded-xl border border-dashed bg-white p-8 text-center text-sm text-muted-foreground">
                该 ASN 暂无可用的 IPv4 地区前缀，请先同步数据。
              </div>
            )}
          </section>

          <section className="space-y-4 border-t pt-5">
            <div>
              <h3 className="text-sm font-semibold">检测设置</h3>
              <p className="mt-1 text-xs text-muted-foreground">
                使用 gRPC 样本节点执行逐 IP 检测，所有协议共用检测结果。
              </p>
            </div>

            <div className="grid gap-4 sm:grid-cols-2">
              <div className="space-y-2">
                <Label htmlFor="asn-config-node">测试节点</Label>
                <Select value={nodeID} onValueChange={setNodeID} disabled={pending}>
                  <SelectTrigger
                    id="asn-config-node"
                    className="w-full min-w-0 [&_[data-slot=select-value]]:block [&_[data-slot=select-value]]:truncate"
                  >
                    <SelectValue placeholder="请选择已导入的 gRPC 节点" />
                  </SelectTrigger>
                  <SelectContent>
                    <div className="p-2">
                      <div className="relative">
                        <Search className="absolute top-2.5 left-2.5 size-3.5 text-slate-400" />
                        <Input
                          aria-label="搜索检测节点"
                          value={nodeOptions.search}
                          onChange={(event) => nodeOptions.setSearch(event.target.value)}
                          placeholder="搜索节点"
                          className="h-8 pl-8"
                          onKeyDown={(event) => event.stopPropagation()}
                        />
                      </div>
                    </div>
                    {availableNodes.map((node) => (
                      <SelectItem value={node.id} key={node.id}>
                        {node.name} ·{" "}
                        {protocolLabels[nodeProtocol(node.share_uri)] ||
                          nodeProtocol(node.share_uri)}
                      </SelectItem>
                    ))}
                    <ListPagination
                      data={nodeOptions.data}
                      onPage={nodeOptions.setPage}
                      loading={nodeOptions.loading}
                    />
                  </SelectContent>
                </Select>
                {!availableNodes.length && (
                  <Link className="text-xs text-primary underline" href="/nodes">
                    前往节点管理导入 gRPC 链接
                  </Link>
                )}
              </div>

              <div className="space-y-2">
                <Label htmlFor="asn-config-url">检测网址</Label>
                <Input
                  id="asn-config-url"
                  type="url"
                  required
                  value={url}
                  onChange={(event) => setURL(event.target.value)}
                  maxLength={2048}
                  disabled={pending}
                />
              </div>

              <div className="grid grid-cols-2 gap-3">
                <div className="space-y-2">
                  <Label htmlFor="asn-config-timeout">超时（毫秒）</Label>
                  <Input
                    id="asn-config-timeout"
                    type="number"
                    min={1000}
                    max={15000}
                    value={timeout}
                    onChange={(event) => setTimeoutMs(Number(event.target.value))}
                    disabled={pending}
                  />
                </div>
                <div className="space-y-2">
                  <Label htmlFor="asn-config-concurrency">并发</Label>
                  <Input
                    id="asn-config-concurrency"
                    type="number"
                    min={1}
                    max={64}
                    value={concurrency}
                    onChange={(event) => setConcurrency(Number(event.target.value))}
                    disabled={pending}
                  />
                </div>
              </div>

              <div className="space-y-2">
                <Label>检测方式</Label>
                <label className="flex h-10 cursor-pointer items-center gap-2 rounded-md border px-3 text-sm">
                  <input
                    type="checkbox"
                    checked={incremental}
                    onChange={(event) => setIncremental(event.target.checked)}
                    disabled={pending}
                    className="size-4 accent-primary"
                  />
                  增量检测（跳过已检测 IP）
                </label>
                <p className="text-[11px] leading-5 text-muted-foreground">
                  关闭后执行全量检测；全量检测单次最多 4096 个地址，超出时请保持增量模式。
                </p>
              </div>
            </div>

            {tooLargeForFull && (
              <p role="alert" className="rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-800">
                全量检测单次最多 4096 个地址，请改回增量检测或减少所选地区。
              </p>
            )}
            {tooManyPrefixes && (
              <p role="alert" className="rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-800">
                一次最多 1024 个地区网段，当前已选 {selectedPrefixCount} 个，请减少地区。
              </p>
            )}
            {error && (
              <p role="alert" className="rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700">
                {error}
              </p>
            )}
          </section>

          <DialogFooter className="gap-3 border-t pt-4 sm:justify-between">
            <div className="min-w-0 text-xs text-muted-foreground">
              <p className="flex items-center gap-1.5">
                <MapPin className="size-3.5" />
                已选 {selectedRegions.length} 个地区 · {selectedPrefixCount} 个网段 ·{" "}
                {formatNumber(selectedAddresses)} 个地址
              </p>
              <p className="mt-1 flex items-start gap-1.5 leading-5">
                <Info className="mt-0.5 size-3.5 shrink-0" />
                整段 /24 全部不通时会自动标记失效并暂时跳过，7 天后复测；地区较大时检测耗时较长，可在连通性测试页停止任务。
              </p>
            </div>
            <div className="flex shrink-0 gap-2">
              <Button
                type="button"
                variant="outline"
                disabled={pending}
                onClick={() => onOpenChange(false)}
              >
                取消
              </Button>
              <Button type="submit" disabled={!canStart}>
                {pending ? <Loader2 className="animate-spin" /> : <Play />}
                {pending ? "启动中…" : "开始测试"}
              </Button>
            </div>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
