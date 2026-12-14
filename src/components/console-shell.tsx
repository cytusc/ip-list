"use client";
import Link from "next/link";
import { usePathname } from "next/navigation";
import { useTransition } from "react";
import {
  Cloud,
  Route,
  ChartColumn,
  ShieldCheck,
  Server,
  Activity,
  ListChecks,
  LogOut,
  ChevronRight,
  Loader2,
  Ban,
  Radio,
  Globe,
  Globe2,
} from "lucide-react";
import { toast } from "sonner";
import { logout } from "@/app/actions";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";

const groups = [
  { title: "入口与发布", items: [
    { href: "/available-ips", label: "可用 IP", icon: ListChecks },
    { href: "/preferred", label: "运营商优选", icon: Route },
    { href: "/quality", label: "质量档案", icon: ChartColumn },
    { href: "/dns", label: "域名解析", icon: Globe },
  ] },
  { title: "检测与诊断", items: [
    { href: "/cf", label: "CF 优选", icon: Cloud },
    { href: "/probes", label: "连通性测试", icon: Activity },
    { href: "/latency-probes", label: "延迟探针", icon: Radio },
    { href: "/certificate-issues", label: "证书异常 IP", icon: ShieldCheck },
  ] },
  { title: "配置", items: [
    { href: "/nodes", label: "节点管理", icon: Server },
    { href: "/asns", label: "ASN 管理", icon: Globe2 },
    { href: "/blacklist", label: "IP 黑名单", icon: Ban },
  ] },
];
const navigation = groups.flatMap(group => group.items);
export function ConsoleShell({
  username,
  children,
}: {
  username: string;
  children: React.ReactNode;
}) {
  const pathname = usePathname();
  const [pending, startTransition] = useTransition();
  const current = navigation.find(
    (item) => item.href === pathname || pathname.startsWith(item.href + "/"),
  );
  return (
    <div className="min-h-dvh">
      <aside className="fixed inset-y-0 left-0 z-20 hidden w-60 flex-col border-r bg-white md:flex">
        <Link href="/nodes" className="flex h-20 shrink-0 items-center gap-3 px-7">
          <span className="flex size-9 items-center justify-center rounded-xl bg-primary text-white">
            <ShieldCheck className="size-5" />
          </span>
          <span className="text-xl font-semibold tracking-tight">
            IP Guard
            <span className="mt-0.5 block text-[9px] font-medium tracking-[.22em] text-muted-foreground">
              ROUTE MONITOR
            </span>
          </span>
        </Link>
        <nav aria-label="主导航" className="space-y-5 overflow-y-auto px-4 pb-5">
          {groups.map(({ title, items }) => (
            <div key={title}>
              <p className="mb-1 px-3 text-xs font-medium text-slate-500">{title}</p>
              {items.map(({ href, label, icon: Icon }) => (
                <Link
                  key={href}
                  href={href}
                  aria-current={
                    current?.href === href
                      ? "page"
                      : undefined
                  }
                  className={cn(
                    "flex h-10 items-center gap-3 rounded-lg px-3 text-sm font-medium transition-colors hover:bg-muted",
                    current?.href === href
                      ? "bg-accent text-primary hover:bg-accent"
                      : "text-slate-600",
                  )}
                >
                  <Icon className="size-[18px]" />
                  {label}
                  {(current?.href === href) && (
                    <span className="ml-auto size-1.5 rounded-full bg-primary" />
                  )}
                </Link>
              ))}
            </div>
          ))}
        </nav>
      </aside>
      <div className="md:ml-60">
        <header className="flex h-20 items-center justify-between gap-3 border-b bg-white px-5 lg:px-10">
          <div className="flex items-center gap-3 text-sm">
            <ShieldCheck className="size-6 text-primary md:hidden" />
            <span className="hidden text-muted-foreground sm:inline">
              控制台
            </span>
            <ChevronRight className="hidden size-3.5 text-slate-400 sm:inline" />
            <span className="font-medium">{current?.label || "控制台"}</span>
          </div>
          <div className="flex items-center gap-3">
            <span className="flex size-8 items-center justify-center rounded-full bg-blue-50 text-xs font-semibold text-primary">
              {username.slice(0, 2).toUpperCase()}
            </span>
            <div className="hidden text-xs sm:block">
              <p className="font-medium">{username}</p>
              <p className="mt-1 text-[10px] text-muted-foreground">管理员</p>
            </div>
            <span className="mx-1 h-5 border-l" />
            <Button
              aria-label="退出登录"
              variant="ghost"
              size="icon"
              className="text-muted-foreground"
              disabled={pending}
              onClick={() =>
                startTransition(async () => {
                  try {
                    const result = await logout();
                    if (!result.ok) toast.error(result.error);
                  } catch {
                    toast.error("退出失败，请重试");
                  }
                })
              }
            >
              {pending ? <Loader2 className="animate-spin" /> : <LogOut />}
            </Button>
          </div>
        </header>
        <nav
          aria-label="移动端导航"
          className="flex gap-1 overflow-x-auto whitespace-nowrap border-b bg-white px-3 py-2 md:hidden"
        >
          {navigation.map(({ href, label, icon: Icon }) => (
            <Link
              key={href}
              href={href}
              aria-current={
                current?.href === href
                  ? "page"
                  : undefined
              }
              className={cn(
                "flex items-center gap-2 rounded-md px-4 py-2 text-sm",
                current?.href === href
                  ? "bg-accent text-primary"
                  : "text-muted-foreground",
              )}
            >
              <Icon className="size-4" />
              {label}
            </Link>
          ))}
        </nav>
        <main className="mx-auto max-w-[1600px] px-5 py-8 lg:px-10 lg:py-10">
          {children}
        </main>
        <footer className="mx-5 mt-10 flex flex-wrap justify-between gap-2 border-t py-6 text-[11px] text-muted-foreground lg:mx-10">
          <span>IP Guard</span>
          <span>IP 检测与线路优选控制台</span>
        </footer>
      </div>
    </div>
  );
}
