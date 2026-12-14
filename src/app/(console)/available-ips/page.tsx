"use client";

import { Suspense } from "react";
import Link from "next/link";
import { Button } from "@/components/ui/button";
import { useSearchParams } from "next/navigation";
import { emptyPage } from "@/lib/paged-query";
import type { AvailableIP } from "@/lib/types";
import { AvailableIPList } from "@/components/available-ip-list";

const initial = emptyPage<AvailableIP>();

export default function AvailableIPsPage() {
  return <Suspense><Pool /></Suspense>;
}

function Pool() {
  const ip = useSearchParams().get("ip") ?? "";
  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h1 className="text-2xl font-semibold tracking-tight">可用 IP</h1>
        <div className="flex flex-wrap gap-2">
          <Button asChild><Link href="/preferred">运营商优选</Link></Button>
          <Button asChild variant="outline"><Link href="/certificate-issues">证书异常 IP</Link></Button>
          <Button asChild variant="outline"><Link href="/probes">前往连通性测试</Link></Button>
        </div>
      </div>
      <AvailableIPList key={ip} initialItems={initial} initialSearch={ip} />
    </div>
  );
}
