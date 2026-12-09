import usRegions from "../../backend/internal/ipguard/latency-us-regions.json" with { type: "json" };

const usRules = usRegions.map(rule => ({ ...rule, place: new RegExp(rule.place), region: new RegExp(rule.region) }));

// Quality targets for probes in mainland China, not universal reachability limits.
// Reference: https://wondernetwork.com/pings/Shanghai (route-specific RTTs).
export function latencyThresholds(country?: string, region?: string, city?: string) {
  const code = country?.trim().toUpperCase();
  if (code && ["HK", "MO"].includes(code)) return { name: "港澳（中国大陆探针参考）", green: 50, yellow: 80 };
  if (code === "TW") return { name: "台湾（中国大陆探针参考）", green: 60, yellow: 100 };
  if (code && ["JP", "KR"].includes(code)) return { name: "日韩（中国大陆探针参考）", green: 70, yellow: 110 };
  if (code === "SG") return { name: "新加坡（中国大陆探针参考）", green: 80, yellow: 120 };
  if (code && ["MY", "TH", "VN", "PH", "ID", "KH", "LA", "MM", "BN", "TL"].includes(code)) {
    return { name: "东南亚（中国大陆探针参考）", green: 100, yellow: 150 };
  }
  if (code === "US") {
    const place = `${region || ""} ${city || ""}`.toLowerCase();
    const rule = usRules.find(rule => rule.place.test(place) || rule.region.test(region?.trim().toLowerCase() || ""));
    if (rule) return { name: `${rule.name}（中国大陆探针参考）`, green: rule.green, yellow: rule.yellow };
    return { name: "美国（地区未识别，采用美西阈值）", green: 160, yellow: 200 };
  }
  return { name: code ? "其他地区（中国大陆探针参考）" : "未知地区（默认参考）", green: 200, yellow: 250 };
}

export function latencyQuality(delay: number | null, success: boolean | null, country?: string, region?: string, city?: string) {
  if (success == null || (success && (delay == null || !Number.isFinite(delay) || delay < 0))) return "unknown";
  if (!success) return "red";
  const thresholds = latencyThresholds(country, region, city);
  return delay! <= thresholds.green ? "green" : delay! <= thresholds.yellow ? "yellow" : "red";
}
