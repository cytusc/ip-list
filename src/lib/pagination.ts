export type PageResult<T> = {
  items: T[];
  total: number;
  page: number;
  pageSize: number;
  allTotal?: number;
  enabledCount?: number;
  countries?: string[];
  providers?: string[];
  tierProbes?: { role: "primary" | "secondary"; name: string | null; status: "online" | "offline" | "unconfigured" | "missing" | "disabled" | "duplicate" | "not_icmp" }[];
  tierCounts?: Record<"t1" | "t2" | "unreachable" | "slow" | "unknown", number> | null;
};

export function pageHeaders(response: Response) {
  return {
    total: Number(response.headers.get("X-Total-Count")),
    page: Number(response.headers.get("X-Page")) || 1,
    pageSize: Number(response.headers.get("X-Page-Size")) || 50,
    ...(response.headers.has("X-All-Total") ? { allTotal: Number(response.headers.get("X-All-Total")) } : {}),
    ...(response.headers.has("X-Enabled-Count") ? { enabledCount: Number(response.headers.get("X-Enabled-Count")) } : {}),
  };
}
