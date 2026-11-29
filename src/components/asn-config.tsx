"use client";

import { useEffect, useState, type FormEvent } from "react";
import { Check, Globe2, Info, Loader2, MapPin, Save } from "lucide-react";
import { toast } from "sonner";
import { api } from "@/lib/api";
import { saveASNConfig } from "@/app/actions";
import { formatCompactNumber, formatNumber } from "@/lib/format";
import { countryFlag, countryName } from "@/components/ip-location";
import type { ASNDetail, ASNRecord } from "@/lib/types";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { cn } from "@/lib/utils";

function regionKey(country: string) {
  return country || "__unknown__";
}

function regionTitle(country: string) {
  return country ? `${countryName(country)} · ${country}` : "未知地区";
}

/**
 * ASN 地区配置：只保存该 ASN 勾选了哪些地区，供后台自动化连通性测试取 IP。
 * 这里不选择节点、不填写检测参数，也不启动或排队任何检测任务。
 */
export function ASNConfigDialog({
  asn,
  open,
  onOpenChange,
  initialDetail,
  initialCountries,
  onSaved,
}: {
  asn: ASNRecord;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  initialDetail?: ASNDetail;
  initialCountries?: string[];
  onSaved?: (countries: string[]) => void;
}) {
  const [detail, setDetail] = useState<ASNDetail | null>(() =>
    initialDetail?.asn.id === asn.id ? initialDetail : null,
  );
  const [loading, setLoading] = useState(
    () => initialDetail?.asn.id !== asn.id,
  );
  const [loadError, setLoadError] = useState("");
  const [selected, setSelected] = useState<Set<string>>(
    () =>
      new Set(
        (
          initialCountries?.length
            ? initialCountries
            : asn.region_countries ?? []
        ).map(regionKey),
      ),
  );
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);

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

  const regions = detail?.regions ?? [];
  const selectedRegions = regions.filter((region) =>
    selected.has(regionKey(region.country)),
  );
  const selectedPrefixes = Array.from(
    new Set(
      selectedRegions.flatMap((region) =>
        region.prefixes.map((item) => item.prefix),
      ),
    ),
  );
  const selectedAddresses = selectedRegions.reduce(
    (sum, region) => sum + region.address_count,
    0,
  );
  const canSave = !loading && Boolean(detail) && !saving;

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
    if (!canSave) return;
    setSaving(true);
    const countries = Array.from(
      new Set(selectedRegions.map((region) => region.country)),
    ).map((country) => country || "");
    saveASNConfig(asn.id, countries)
      .then((result) => {
        if (!result.ok) {
          setError(result.error);
          return;
        }
        setSelected(new Set(result.countries.map(regionKey)));
        onSaved?.(result.countries);
        onOpenChange(false);
        toast.success(
          result.countries.length
            ? `AS${asn.asn_number} 地区配置已保存，后台测试将使用所选地区`
            : `AS${asn.asn_number} 地区配置已清空`,
        );
      })
      .catch(() => setError("地区配置保存失败，请稍后重试"))
      .finally(() => setSaving(false));
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (saving) return;
        onOpenChange(next);
      }}
    >
      <DialogContent className="max-h-[92dvh] overflow-x-hidden overflow-y-auto [&>*]:min-w-0 sm:max-w-3xl">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <Globe2 className="size-5 text-primary" />
            AS{asn.asn_number} 地区配置
          </DialogTitle>
          <DialogDescription>
            勾选需要纳入后台自动化连通性测试的地区。这里只保存地区选择，不会启动、
            排队或修改任何检测任务；后台测试会从已保存地区的前缀中取 IP。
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
                  disabled={!regions.length || saving}
                  onClick={() =>
                    setSelected(
                      new Set(regions.map((region) => regionKey(region.country))),
                    )
                  }
                >
                  全选
                </Button>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  disabled={!selected.size || saving}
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
              <p
                role="alert"
                className="rounded-lg border border-red-200 bg-red-50 p-3 text-sm text-red-700"
              >
                {loadError}
              </p>
            ) : regions.length ? (
              <div className="grid max-h-[52dvh] gap-2 overflow-y-auto pr-1 sm:grid-cols-2">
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
                      disabled={saving}
                      className={cn(
                        "flex min-w-0 items-center gap-3 rounded-xl border p-3 text-left transition-colors",
                        checked
                          ? "border-primary bg-primary/5"
                          : "bg-white hover:border-slate-300 hover:bg-slate-50",
                      )}
                    >
                      <span
                        className="flex size-9 shrink-0 items-center justify-center rounded-lg bg-slate-100 text-lg"
                        aria-hidden
                      >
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

          {error && (
            <p
              role="alert"
              className="rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700"
            >
              {error}
            </p>
          )}

          <DialogFooter className="gap-3 border-t pt-4 sm:justify-between">
            <div className="min-w-0 text-xs text-muted-foreground">
              <p className="flex items-center gap-1.5">
                <MapPin className="size-3.5" />
                已选 {selectedRegions.length} 个地区 ·{" "}
                {formatNumber(selectedPrefixes.length)} 个网段 ·{" "}
                {formatNumber(selectedAddresses)} 个地址
              </p>
              <p className="mt-1 flex items-start gap-1.5 leading-5">
                <Info className="mt-0.5 size-3.5 shrink-0" />
                保存空选择会清除该 ASN 的地区配置；后台测试未配置地区时不会测试该 ASN。
              </p>
            </div>
            <div className="flex shrink-0 flex-wrap justify-end gap-2">
              <Button
                type="button"
                variant="outline"
                disabled={saving}
                onClick={() => onOpenChange(false)}
              >
                取消
              </Button>
              <Button type="submit" disabled={!canSave}>
                {saving ? <Loader2 className="animate-spin" /> : <Save />}
                {saving ? "保存中…" : "保存地区"}
              </Button>
            </div>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
