export function formatNumber(value: number) {
  return new Intl.NumberFormat("zh-CN").format(value || 0);
}

export function formatCompactNumber(value: number) {
  if (value >= 1e8)
    return `${(value / 1e8).toFixed(value >= 1e9 ? 0 : 1).replace(/\.0$/, "")} 亿`;
  if (value >= 1e4)
    return `${(value / 1e4).toFixed(1).replace(/\.0$/, "")} 万`;
  return formatNumber(value);
}

export function formatDateTime(value?: string | null) {
  if (!value) return "";
  return new Date(value).toLocaleString("zh-CN", {
    timeZone: "Asia/Shanghai",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
}
