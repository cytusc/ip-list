"use client";

import { useState, useTransition } from "react";
import { AlertCircle, Loader2 } from "lucide-react";
import { toast } from "sonner";
import { saveNode } from "@/app/actions";
import type { Node } from "@/lib/types";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Textarea } from "@/components/ui/textarea";
import { Switch } from "@/components/ui/switch";
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
  DialogDescription,
  DialogFooter,
} from "@/components/ui/dialog";

export function ConfigForm({
  item,
  onClose,
  onSaved,
}: {
  item: Node | null;
  onClose: () => void;
  onSaved?: () => void;
}) {
  const initial = {
    share_uri: item?.share_uri ?? "",
    name: item?.name || "",
    address: item?.address ?? "",
    port: String(item?.port ?? 8080),
    enabled: item?.enabled ?? true,
    description: item?.description || "",
  };
  const [values, setValues] = useState(initial);
  const [fields, setFields] = useState<Record<string, string>>({});
  const [error, setError] = useState("");
  const [pending, startTransition] = useTransition();
  const set = (key: keyof typeof values, value: string | boolean) => {
    setValues((previous) => ({
      ...previous,
      [key]: value,
    }));
    setFields((previous) => ({ ...previous, [key]: "" }));
  };
  function close() {
    if (pending) return;
    if (
      JSON.stringify(values) !== JSON.stringify(initial) &&
      !window.confirm("配置尚未保存，确定放弃修改吗？")
    )
      return;
    onClose();
  }
  const field = (
    key: "name" | "address" | "port",
    title: string,
    placeholder: string,
    help?: string,
  ) => (
    <div className="space-y-2">
      <Label htmlFor={key}>
        {title}
        <span className="text-destructive">*</span>
      </Label>
      <Input
        id={key}
        value={values[key]}
        onChange={(event) => set(key, event.target.value)}
        onBlur={(event) => {
          if (!event.target.validity.valid)
            setFields((previous) => ({
              ...previous,
              [key]: event.target.validationMessage,
            }));
        }}
        placeholder={placeholder}
        required={!values.share_uri || key === "name"}
        disabled={
          pending ||
          (
            Boolean(values.share_uri) &&
            (key === "address" || key === "port"))
        }
        type={key === "port" ? "number" : "text"}
        min={key === "port" ? 1 : undefined}
        max={key === "port" ? 65535 : undefined}
        maxLength={key === "name" ? 80 : 253}
        aria-invalid={Boolean(fields[key])}
        aria-describedby={
          fields[key] ? `${key}-error` : help ? `${key}-help` : undefined
        }
        className="h-10 bg-white"
      />
      {help && !fields[key] && (
        <p
          id={`${key}-help`}
          className="text-[11px] leading-5 text-muted-foreground"
        >
          {help}
        </p>
      )}
      {fields[key] && (
        <p
          id={`${key}-error`}
          className="flex items-start gap-1 text-xs text-destructive"
        >
          <AlertCircle className="mt-0.5 size-3 shrink-0" />
          {fields[key]}
        </p>
      )}
    </div>
  );
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) close();
      }}
    >
      <DialogContent
        className="max-h-[90dvh] overflow-y-auto sm:max-w-[600px]"
        onInteractOutside={(event) => event.preventDefault()}
      >
        <DialogHeader>
          <DialogTitle>
            {item ? "编辑" : "新增"}
            节点
          </DialogTitle>
          <DialogDescription>
            填写节点基础信息和用于连通性测试的分享链接。
          </DialogDescription>
        </DialogHeader>
        <form
          className="space-y-5 pt-3"
          onSubmit={(event) => {
            event.preventDefault();
            setError("");
            setFields({});
            const data = { ...values, port: Number(values.port) };
            startTransition(async () => {
              try {
                const result = await saveNode(item?.id || null, data);
                if (result.ok) {
                  if (result.warning) toast.warning(result.warning);
                  else toast.success(`节点已${item ? "更新" : "创建"}`);
                  if (onSaved) onSaved();
                  onClose();
                } else {
                  setError(result.error);
                  setFields(result.fields || {});
                }
              } catch {
                setError("保存失败，请检查网络后重试，输入内容已保留");
              }
            });
          }}
        >
          {field("name", "节点名称", "例如：上海主节点")}
          <div className="space-y-2">
            <Label htmlFor="share_uri">VLESS / Trojan 链接（选填）</Label>
            <Textarea
              id="share_uri"
              value={values.share_uri}
              disabled={pending}
              maxLength={8192}
              onChange={(event) => set("share_uri", event.target.value)}
              className="break-all font-mono text-xs"
            />
            <p className="text-xs text-muted-foreground">
              保存时从链接提取地址和端口。仅启用的 VLESS 或 Trojan gRPC 节点可用于连通性测试。
            </p>
            {fields.share_uri && (
              <p role="alert" className="text-xs text-destructive">
                {fields.share_uri}
              </p>
            )}
          </div>
          <div className="grid grid-cols-[1fr_110px] items-start gap-4">
            {field(
              "address",
              "节点地址",
              "192.168.1.10",
              "支持 IPv4 或域名",
            )}
            {field("port", "端口", "8080")}
          </div>
          <div className="space-y-2">
            <Label htmlFor="description">
              备注
              <span className="text-xs font-normal text-muted-foreground">
                选填
              </span>
            </Label>
            <Textarea
              id="description"
              value={values.description}
              maxLength={500}
              disabled={pending}
              placeholder="添加用途或其他说明…"
              onChange={(event) => set("description", event.target.value)}
              className="min-h-20 resize-none"
            />
            <p className="text-right text-[10px] text-muted-foreground">
              {values.description.length} / 500
            </p>
            {fields.description && (
              <p className="text-xs text-destructive">{fields.description}</p>
            )}
          </div>
          <div className="flex items-center justify-between rounded-lg border bg-slate-50 p-4">
            <div>
              <Label htmlFor="enabled">启用节点</Label>
              <p className="mt-1.5 text-[11px] text-muted-foreground">
                {values.enabled
                  ? "配置将标记为已启用"
                  : "保留配置，标记为已停用"}
              </p>
            </div>
            <Switch
              id="enabled"
              checked={values.enabled}
              disabled={pending}
              onCheckedChange={(checked) => set("enabled", checked)}
            />
          </div>
          {error && (
            <p
              role="alert"
              className="flex items-start gap-2 rounded-md bg-red-50 p-3 text-sm leading-6 text-red-700"
            >
              <AlertCircle className="mt-1 size-4 shrink-0" />
              {error}
            </p>
          )}
          <DialogFooter className="border-t pt-5">
            <Button
              type="button"
              variant="outline"
              onClick={close}
              disabled={pending}
            >
              取消
            </Button>
            <Button type="submit" disabled={pending}>
              {pending ? (
                <>
                  <Loader2 className="animate-spin" />
                  正在保存…
                </>
              ) : (
                "保存配置"
              )}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
