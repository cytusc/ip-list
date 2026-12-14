import type { Metadata } from "next";
import { Toaster } from "@/components/ui/sonner";
import "./globals.css";

export const metadata: Metadata = {
  title: { default: "IP Guard · IP 过滤管理", template: "%s · IP Guard" },
  description: "IP 连通性检测、线路优选与域名解析",
};

export default function RootLayout({
  children,
}: {
  children: React.ReactNode;
}) {
  return (
    <html lang="zh-CN">
      <body className="font-sans">
        {children}
        <Toaster theme="light" richColors position="top-center" closeButton />
      </body>
    </html>
  );
}
