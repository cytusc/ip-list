"use client";

import { Suspense } from "react";
import { useSearchParams } from "next/navigation";
import { emptyPage } from "@/lib/paged-query";
import type { BlacklistedIP } from "@/lib/types";
import { BlacklistManager } from "@/components/blacklist-manager";

const initial = emptyPage<BlacklistedIP>();

export default function BlacklistPage() {
  return <Suspense><Blacklist /></Suspense>;
}

function Blacklist() {
  const ip = useSearchParams().get("ip") ?? "";
  return <BlacklistManager key={ip} initialItems={initial} initialSearch={ip} />;
}
