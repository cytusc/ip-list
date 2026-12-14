"use client";

import { useEffect, useState } from "react";
import { getDNSStatus } from "@/app/dns-actions";
import { DNSManager } from "@/components/dns-manager";
import type { DNSStatus } from "@/lib/dns";

export default function DNSPage() {
  const [status, setStatus] = useState<DNSStatus | null>(null);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    getDNSStatus()
      .then(setStatus)
      .catch(() => setFailed(true));
  }, []);
  if (failed) return <p role="alert" className="text-destructive">解析状态加载失败，请刷新页面重试。</p>;
  if (!status)
    return <p className="py-16 text-center text-sm text-muted-foreground">正在加载解析状态…</p>;
  return <DNSManager initialStatus={status} />;
}
