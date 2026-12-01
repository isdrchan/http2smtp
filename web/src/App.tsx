import { useEffect, useState } from "react";
import { BrowserRouter, Routes, Route, NavLink, Navigate } from "react-router-dom";
import { Mail, ScrollText, Send, Settings } from "lucide-react";
import { Toaster } from "@/components/ui/sonner";
import { cn } from "@/lib/utils";
import { api } from "@/lib/api";
import type { Meta } from "@/types";
import ConfigPage from "@/pages/ConfigPage";
import RecordsPage from "@/pages/RecordsPage";
import TestPage from "@/pages/TestPage";
import LogsPage from "@/pages/LogsPage";

// 导航项定义（桌面侧边栏与移动端顶栏共用；发信记录为默认首页，置于首位）
const navItems = [
  { to: "/records", label: "发信记录", icon: Mail },
  { to: "/config", label: "配置管理", icon: Settings },
  { to: "/test", label: "发信测试", icon: Send },
  { to: "/logs", label: "实时日志", icon: ScrollText },
];

// 应用根组件：布局（响应式：桌面侧边栏 / 移动端顶栏）+ 路由 + Toast 容器
export default function App() {
  const [meta, setMeta] = useState<Meta | null>(null);

  // 页头加载服务元信息（版本号）；失败静默（服务重启轮询期间属正常）
  useEffect(() => {
    api
      .get<Meta>("/api/admin/meta")
      .then(setMeta)
      .catch(() => {});
  }, []);

  // 导航链接渲染（active 高亮）
  const renderNav = (mobile: boolean) =>
    navItems.map(({ to, label, icon: Icon }) => (
      <NavLink
        key={to}
        to={to}
        className={({ isActive }) =>
          cn(
            "flex items-center gap-2 rounded-md px-3 py-2 text-sm font-medium transition-colors",
            mobile && "whitespace-nowrap",
            isActive
              ? "bg-primary text-primary-foreground"
              : "text-muted-foreground hover:bg-accent hover:text-accent-foreground"
          )
        }
      >
        <Icon className="h-4 w-4" />
        {label}
      </NavLink>
    ));

  return (
    <BrowserRouter>
      <div className="flex min-h-screen bg-muted/40">
        {/* 桌面侧边栏（≥md 显示）：sticky 固定定位，主内容滚动时保持可视位置不偏移 */}
        <aside className="hidden md:flex md:sticky md:top-0 md:h-screen md:w-56 md:flex-col md:shrink-0 border-r bg-background">
          <div className="flex h-14 shrink-0 items-center gap-2 border-b px-4 font-semibold">
            <Mail className="h-5 w-5" />
            http2smtp 管理台
          </div>
          <nav className="flex-1 space-y-1 overflow-y-auto p-2">{renderNav(false)}</nav>
          <div className="border-t p-4 text-xs text-muted-foreground">
            {meta ? `版本 v${meta.version} · 端口 ${meta.listen_port}` : "http2smtp"}
          </div>
        </aside>

        <div className="flex min-w-0 flex-1 flex-col">
          {/* 移动端顶栏（<md 显示，横向滚动导航） */}
          <header className="border-b bg-background md:hidden">
            <div className="flex h-12 items-center gap-2 px-4 font-semibold">
              <Mail className="h-5 w-5" />
              http2smtp 管理台
            </div>
            <nav className="flex gap-1 overflow-x-auto px-2 pb-2">{renderNav(true)}</nav>
          </header>

          <main className="flex-1 p-4 md:p-6">
            <Routes>
              {/* 默认首页跳转发信记录页（用户最常用的列表页） */}
              <Route path="/" element={<Navigate to="/records" replace />} />
              <Route path="/config" element={<ConfigPage />} />
              <Route path="/records" element={<RecordsPage />} />
              <Route path="/test" element={<TestPage />} />
              <Route path="/logs" element={<LogsPage />} />
              {/* 未匹配路径回到首页（发信记录） */}
              <Route path="*" element={<Navigate to="/records" replace />} />
            </Routes>
          </main>
        </div>
      </div>
      <Toaster />
    </BrowserRouter>
  );
}
