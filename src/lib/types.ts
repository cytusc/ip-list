export type User = { id: string; username: string };
export type Node = {
  share_uri: string;
  id: string;
  name: string;
  address: string;
  port: number;
  enabled: boolean;
  description: string;
  created_at: string;
  updated_at: string;
};
export type Network = {
  registry_country: string;
  registry_holder: string;
  available_count?: number;
  disabled_protocols?: string[];
  asn: string;
  provider: string;
  id: string;
  name: string;
  cidr: string;
  enabled: boolean;
  description: string;
  created_at: string;
  updated_at: string;
};
export type ActionResult =
  | { ok: true; warning?: string }
  | { ok: false; error: string; fields?: Record<string, string> };

/** ASN 管理：RIPEstat 概况 + 仅 IPv4 的宣告前缀，前缀按归属地区拆分。 */
export type ASNRecord = {
  id: string;
  asn_number: number;
  name: string;
  holder: string;
  registry: string;
  registry_country: string;
  registered_on: string;
  announced: boolean;
  prefix_count: number;
  address_count: number;
  region_count: number;
  /** 已保存的 ASN 地区配置；空字符串代表未知地区。 */
  region_countries?: string[];
  description: string;
  last_error: string;
  synced_at?: string | null;
  created_at: string;
  updated_at: string;
};
export type ASNPrefix = { prefix: string; country: string; city: string };
export type ASNRegion = {
  country: string;
  prefix_count: number;
  address_count: number;
};
export type ASNDetail = {
  asn: ASNRecord;
  regions: ASNRegion[];
  /** 当前被自动跳过、等待复测的 /24 数量。 */
  dead_prefix_count?: number;
};

export type ScanResult = {
  certificate?: CertificateCheck;
  ip: string;
  status: "success" | "failed";
  delay_ms: number;
  change?: "new" | "lost" | "recovered";
  previous_delay_ms?: number;
  error?: string;
};
export type ScanInput = {
  incremental?: boolean;
  node_id: string;
  network_ids?: string[];
  /** ASN 地区测试直接使用 CIDR 列表，无需先写入网段配置。 */
  cidrs?: string[];
  url: string;
  timeout_ms: number;
  concurrency: number;
  interval_minutes: number;
  full_every: number;
  /** asn_region 表示后台按 ASN 已选地区自动排队的一批扫描。 */
  source?: "asn_region" | string;
  asn_id?: string;
  asn_number?: number;
  country?: string;
  /** 后台 ASN 批次是否启用 ICMP 预筛。 */
  ping_first?: boolean;
  ping_checked?: number;
  ping_passed?: number;
  ping_skipped?: number;
};
export type ScanJob = {
  protocol?: string;
  input?: ScanInput;
  round?: number;
  scope?: "full" | "available" | "incremental";
  next_run_at?: string;
  started_at?: string;
  finished_at?: string;
  id: string;
  node_name: string;
  url: string;
  cidrs: string[];
  /** 任务在持久队列中排队，尚未取得协议执行锁。 */
  queued?: boolean;
  status: "queued" | "running" | "waiting" | "completed" | "cancelled" | "interrupted";
  total: number;
  completed: number;
  success: number;
  results: ScanResult[];
  error?: string;
};
/** 一轮连通性检测记录：列表一条记录对应一次轮次，而不是整个任务。 */
export type ScanRecord = {
  id: number;
  job_id: string;
  round: number;
  protocol: string;
  node_name: string;
  scope: "full" | "available" | "incremental";
  url: string;
  cidrs: string[];
  input: ScanInput;
  started_at: string;
  finished_at?: string | null;
  total: number;
  completed: number;
  success: number;
  status: ScanJob["status"];
  error?: string;
  results: ScanResult[];
  /** 数据来自正在运行的任务快照，而不是已保存的记录 */
  live?: boolean;
  next_run_at?: string | null;
};
/** 后台仍在进行的任务：巡检等待下一轮时没有任何记录处于运行状态。 */
export type ActiveScan = {
  cidrs?: string[];
  job_id: string;
  protocol: string;
  node_name: string;
  round: number;
  status: "running" | "waiting";
  total: number;
  completed: number;
  success: number;
  interval_minutes: number;
  next_run_at?: string | null;
};
export type ScanNetwork = Pick<Network, "cidr" | "name" | "provider" | "asn">;
export type ScanRecordList = {
  networks?: ScanNetwork[];
  network_progress?: { total: number; completed: number; pending: number };
  items: ScanRecord[];
  active: ActiveScan | null;
};

export type IPCheck = {
  protocol: string;
  delay_ms: number;
  node_id: string;
  node_name: string;
  checked_at: string;
};
export type AvailableIP = {
  ip: string;
  country?: string;
  asn?: string;
  provider?: string;
  checks: IPCheck[];
  probe_delays: ProbeIPDelay[];
  probe_tier?: "t1" | "t2" | "unreachable" | "slow" | "unknown";
  speed_test?: AvailableIPSpeedTest | null;
  speed_passed: boolean;
  node_dns_status: "synced" | "not_synced" | "disabled" | "unknown";
  url_dns_status: "synced" | "not_synced" | "disabled" | "unknown";
};
export type AvailableIPSpeedTest = AvailableIPSpeedResult & {
  last_success_at?: string | null;
  checked_at: string;
  success: boolean;
};
export type AvailableIPSpeedResult = {
  duration_ms: number;
  speed_mib_s: number;
};
export type LatencyProbe = {
  region?: string;
  id: string;
  name: string;
  interval_seconds: number;
  timeout_ms: number;
  concurrency: number;
  interface_name: string;
  mode: "icmp" | "tcp";
  tcp_port: number;
  enabled: boolean;
  last_seen?: string | null;
  created_at: string;
  online: boolean;
  sample_window_seconds: number;
};
export type ProbeIPDelay = {
  window_end?: string;
  sample_window_seconds?: number;
  mode: "icmp" | "tcp";
  tcp_port: number;
  samples: LatencyProbeResult[];
  online: boolean;
  fresh: boolean;
  probe_id: string;
  name: string;
  delay_ms: number | null;
  success: boolean | null;
  checked_at: string | null;
};
export type LatencyProbeResult = {
  id: number;
  ip: string;
  delay_ms: number;
  success: boolean;
  checked_at: string;
  bucket_seconds?: number;
  sample_count?: number;
  success_count?: number;
  delay_sum?: number;
  min_delay_ms?: number;
  max_delay_ms?: number;
};
export type BlacklistedIP = { ip: string; created_at: string };
export type IPLocationSource = { name: string; country: string; region: string; city: string };
export type IPLocation = {
  status?: "consensus" | "manual" | "conflict" | "insufficient" | "unknown" | "unavailable";
  source?: string;
  sources?: IPLocationSource[];
  country: string;
  region: string;
  city: string;
};
export type GeneratedLink = {
  node_id: string;
  node_name: string;
  protocol: string;
  uri: string;
};

export type CFTarget = {
  id: string;
  name: string;
  url: string;
  created_at: string;
  last_checked_at?: string | null;
  /** 该域名当前可用的 IP 数 */
  available_count?: number;
  /** 所有域名共用的 IP 池可用数 */
  shared_count?: number;
  /** 最近一轮检测的可用率（百分比整数），无记录时为 null */
  availability?: number | null;
  /** 累计可用率（百分比整数） */
  overall?: number | null;
  rounds?: number;
  checked_total?: number | null;
  checked_success?: number | null;
};
export type CFIP = {
  ip: string;
  asn?: string;
  provider?: string;
  http_status: number;
  checked_at: string;
};
export type CFRound = {
  finished_at: string;
  total: number;
  success: number;
  status: "completed" | "cancelled" | "interrupted";
};
export type CFDetail = {
  target: CFTarget;
  items: CFIP[];
  history: CFRound[];
};

export type CertificateCheck = {
  status: "passed" | "invalid" | "error" | "not_required";
  server_name: string;
  subject?: string;
  issuer?: string;
  dns_names?: string[];
  not_after?: string;
  checked_at: string;
  attempts: number;
  error?: string;
};
export type CertificateIssue = {
  ip: string;
  protocol: string;
  node_id: string;
  node_name: string;
  certificate: CertificateCheck;
  checked_at: string;
};
