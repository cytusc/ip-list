"use client";

import { useEffect, useState } from "react";
import Link from "next/link";
import { ApiError, api } from "@/lib/api";
import type { ASNDetail } from "@/lib/types";
import { ASNDetailView } from "@/components/asn-detail";
import { Button } from "@/components/ui/button";

export default function Page() {
  const [detail, setDetail] = useState<ASNDetail | null>(null);
  const [missing, setMissing] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    const target = new URLSearchParams(window.location.search).get("id") || "";
    if (!target) {
      // eslint-disable-next-line react-hooks/set-state-in-effect
      setMissing(true);
      return;
    }
    api<ASNDetail>(`/asns/${encodeURIComponent(target)}`, { timeoutMs: 20000 })
      .then(({ data }) => setDetail(data))
      .catch((caught) => {
        if (caught instanceof ApiError && caught.status === 404) setMissing(true);
        else setError(caught instanceof Error ? caught.message : "加载失败");
      });
  }, []);

  if (missing)
    return (
      <div className="rounded-xl border border-dashed bg-white p-8 text-center">
        <p className="font-medium">ASN 配置不存在或已删除</p>
        <Button asChild variant="link" className="mt-2">
          <Link href="/asns">返回 ASN 管理</Link>
        </Button>
      </div>
    );
  if (error)
    return <p className="py-16 text-center text-sm text-red-600">{error}</p>;
  if (!detail)
    return (
      <p className="py-16 text-center text-sm text-muted-foreground">
        正在加载 ASN 详情…
      </p>
    );
  return <ASNDetailView initial={detail} />;
}
