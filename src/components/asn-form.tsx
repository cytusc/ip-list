"use client";

import { useState, useTransition } from "react";
import { AlertCircle, Loader2 } from "lucide-react";
import { toast } from "sonner";
import { saveASN } from "@/app/actions";
import type { ASNRecord } from "@/lib/types";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Textarea } from "@/components/ui/textarea";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";

export function ASNForm({
  item,
  onClose,
  onSaved,
}: {
  item: ASNRecord | null;
  onClose: () => void;
  onSaved?: () => void;
}) {
  const initial = {
    asn: item ? `AS${item.asn_number}` : "",
    name: item?.name || "",
    description: item?.description || "",
  };
  const [values, setValues] = useState(initial);
  const [fields, setFields] = useState<Record<string, string>>({});
  const [error, setError] = useState("");
  const [pending, startTransition] = useTransition();

  function set(key: keyof typeof values, value: string) {
    setValues((previous) => ({ ...previous, [key]: value }));
    setFields((previous) => ({ ...previous, [key]: "" }));
    setError("");
  }

  function close() {
    if (pending) return;
    if (
      JSON.stringify(values) !== JSON.stringify(initial) &&
      !window.confirm("配置尚未保存，确定放弃修改吗？")
    )
      return;
    onClose();
  }

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) close();
      }}
    >
      <DialogContent
        className="max-h-[90dvh] overflow-y-auto sm:max-w-[560px]"
        onInteractOutside={(event) => event.preventDefault()}
      >
        <DialogHeader>
          <DialogTitle>{item ? `编辑 AS${item.asn_number}` : "添加 ASN"}</DialogTitle>
          <DialogDescription>
            {item
              ? "修改显示名称和备注；ASN 号不可更改，网段数据可在详情页或列表点击同步刷新。"
              : "添加后自动从 RIPEstat 获取 ASN 概况与宣告前缀，仅保留 IPv4，并按 IP 归属地区拆分网段；首次同步可能需要几秒到十几秒。"}
          </DialogDescription>
        </DialogHeader>
        <form
          className="space-y-5 pt-3"
          onSubmit={(event) => {
            event.preventDefault();
            setError("");
            setFields({});
            if (!item) {
              const normalized = values.asn.trim().toUpperCase();
              if (!/^(AS)?\d{1,10}$/.test(normalized.replace(/\s+/g, ""))) {
                setFields({
                  asn: "请输入有效的 ASN 号，例如 AS906 或 906",
                });
                return;
              }
            }
            startTransition(async () => {
              const result = await saveASN(item?.id ?? null, {
                asn: values.asn,
                name: values.name,
                description: values.description,
              });
              if (!result.ok) {
                setError(result.error);
                setFields(result.fields || {});
                return;
              }
              if (result.warning) toast.warning(result.warning);
              else
                toast.success(
                  item ? "ASN 配置已更新" : "ASN 已添加并完成首次同步",
                );
              onSaved?.();
              onClose();
            });
          }}
        >
          <div className="space-y-2">
            <Label htmlFor="asn">
              ASN 号
              <span className="text-destructive">*</span>
            </Label>
            <Input
              id="asn"
              value={values.asn}
              onChange={(event) => set("asn", event.target.value)}
              placeholder="例如 AS906 或 906"
              maxLength={12}
              required
              disabled={pending || Boolean(item)}
              aria-invalid={Boolean(fields.asn)}
              className="h-10 bg-white font-mono"
            />
            {item ? (
              <p className="text-[11px] leading-5 text-muted-foreground">
                ASN 号是配置的唯一标识，如需更换请新增一条记录。
              </p>
            ) : (
              <p className="text-[11px] leading-5 text-muted-foreground">
                支持 AS 前缀或纯数字，例如 AS906、AS32519。
              </p>
            )}
            {fields.asn && (
              <p className="flex items-start gap-1 text-xs text-destructive">
                <AlertCircle className="mt-0.5 size-3 shrink-0" />
                {fields.asn}
              </p>
            )}
          </div>
          {item && (
            <div className="rounded-lg border bg-slate-50/70 px-3 py-2 text-xs text-muted-foreground">
              <p className="break-words">
                持有者：{item.holder || "暂未获取"}
              </p>
              <p className="mt-1">
                当前 IPv4 网段 {item.prefix_count} 个 · 地区 {item.region_count} 个
              </p>
            </div>
          )}
          <div className="space-y-2">
            <Label htmlFor="asn-name">显示名称（可选）</Label>
            <Input
              id="asn-name"
              value={values.name}
              onChange={(event) => set("name", event.target.value)}
              placeholder="留空时显示持有者名称"
              maxLength={80}
              disabled={pending}
              aria-invalid={Boolean(fields.name)}
              className="h-10 bg-white"
            />
            {fields.name && (
              <p className="flex items-start gap-1 text-xs text-destructive">
                <AlertCircle className="mt-0.5 size-3 shrink-0" />
                {fields.name}
              </p>
            )}
          </div>
          <div className="space-y-2">
            <Label htmlFor="asn-description">备注（可选）</Label>
            <Textarea
              id="asn-description"
              value={values.description}
              onChange={(event) => set("description", event.target.value)}
              placeholder="记录用途、线路或采购信息…"
              rows={3}
              maxLength={500}
              disabled={pending}
              aria-invalid={Boolean(fields.description)}
              className="bg-white"
            />
            <p className="text-right text-[11px] text-muted-foreground">
              {values.description.length}/500
            </p>
            {fields.description && (
              <p className="flex items-start gap-1 text-xs text-destructive">
                <AlertCircle className="mt-0.5 size-3 shrink-0" />
                {fields.description}
              </p>
            )}
          </div>
          {error && (
            <p
              role="alert"
              className="rounded-md bg-red-50 p-3 text-sm text-red-700"
            >
              {error}
            </p>
          )}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={pending} onClick={close}>
              取消
            </Button>
            <Button type="submit" disabled={pending}>
              {pending ? (
                <>
                  <Loader2 className="animate-spin" />
                  {item ? "保存中…" : "正在同步…"}
                </>
              ) : item ? (
                "保存修改"
              ) : (
                "添加并同步"
              )}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
