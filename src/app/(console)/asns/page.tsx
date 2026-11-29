"use client";

import { emptyPage } from "@/lib/paged-query";
import type { ASNRecord } from "@/lib/types";
import { ASNManager } from "@/components/asn-manager";

const initial = emptyPage<ASNRecord>();

export default function ASNsPage() {
  return <ASNManager initial={initial} />;
}
