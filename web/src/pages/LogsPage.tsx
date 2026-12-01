import { useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";
import { Download, Eraser, Pause, Play, Search } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { useLogStream } from "@/lib/useLogStream";
import { cn } from "@/lib/utils";

// 实时日志页：SSE 流式展示 + 自动滚动 + 暂停 + 级别/关键词筛选 + 导出

// DOM 渲染条数上限（超出仅显示最新部分，保证长驻页面流畅）
const MAX_RENDER = 1000;

// 日志级别配色
const levelColor: Record<string, string> = {
  INFO: "text-blue-600",
  WARN: "text-amber-600",
  ERROR: "text-red-600",
  DEBUG: "text-muted-foreground",
};

export default function LogsPage() {
  const { entries, connected, paused, setPaused, pendingCount, clear } = useLogStream(5000);
  const [level, setLevel] = useState("ALL");
  const [keyword, setKeyword] = useState("");
  const [autoScroll, setAutoScroll] = useState(true);
  const [clearOpen, setClearOpen] = useState(false); // 清空确认
  const boxRef = useRef<HTMLDivElement>(null);

  // 筛选：级别 + 关键词（匹配消息与属性）
  const filtered = useMemo(() => {
    const kw = keyword.trim().toLowerCase();
    return entries.filter(
      (e) =>
        (level === "ALL" || e.level === level) &&
        (!kw ||
          e.msg.toLowerCase().includes(kw) ||
          e.attrs.some((a) => a.k.toLowerCase().includes(kw) || a.v.toLowerCase().includes(kw)))
    );
  }, [entries, level, keyword]);

  const display = filtered.length > MAX_RENDER ? filtered.slice(-MAX_RENDER) : filtered;

  // 自动滚动到底部
  useEffect(() => {
    if (autoScroll && !paused && boxRef.current) {
      boxRef.current.scrollTop = boxRef.current.scrollHeight;
    }
  }, [display.length, autoScroll, paused]);

  // 导出当前筛选结果为 .log 文本文件（纯客户端生成，无需服务端参与）
  const exportLogs = () => {
    if (filtered.length === 0) {
      toast.error("当前筛选结果为空，无可导出日志");
      return;
    }
    const text = filtered
      .map((e) => {
        const attrs = e.attrs.length ? " " + e.attrs.map((a) => `${a.k}=${a.v}`).join(" ") : "";
        return `${e.time} [${e.level}] ${e.msg}${attrs}`;
      })
      .join("\n");
    const blob = new Blob([text], { type: "text/plain;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = `http2smtp-logs-${new Date().toISOString().slice(0, 19).replace(/[:T]/g, "-")}.log`;
    a.click();
    URL.revokeObjectURL(url);
    toast.success(`已导出 ${filtered.length} 条日志`);
  };

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h1 className="text-xl font-semibold">实时日志</h1>
          <p className="text-sm text-muted-foreground">服务运行日志实时流式展示（最近 2000 条可回放）</p>
        </div>
        {/* 连接状态指示 */}
        <div className="flex items-center gap-2 text-sm text-muted-foreground">
          <span
            className={cn(
              "inline-block h-2.5 w-2.5 rounded-full",
              connected ? "bg-emerald-500" : "bg-red-500"
            )}
          />
          {connected ? "已连接" : "连接断开，自动重连中…"}
        </div>
      </div>

      <Card>
        <CardHeader className="flex-row flex-wrap items-center justify-between space-y-0">
          <div className="space-y-1.5">
            <CardTitle>日志流</CardTitle>
            <CardDescription>
              共 {entries.length} 条{filtered.length !== entries.length && `，匹配 ${filtered.length} 条`}
              {filtered.length > MAX_RENDER && `，仅显示最新 ${MAX_RENDER} 条`}
              {paused && pendingCount > 0 && `，暂停中积压 ${pendingCount} 条`}
            </CardDescription>
          </div>
          <div className="flex flex-wrap items-center gap-3">
            <div className="flex items-center gap-2 text-sm text-muted-foreground">
              <Switch checked={autoScroll} onCheckedChange={setAutoScroll} />
              自动滚动
            </div>
            <Button variant="secondary" size="sm" onClick={() => setPaused(!paused)}>
              {paused ? <Play className="h-4 w-4" /> : <Pause className="h-4 w-4" />}
              {paused ? `继续（+${pendingCount}）` : "暂停"}
            </Button>
            <Button variant="outline" size="sm" onClick={() => setClearOpen(true)}>
              <Eraser className="h-4 w-4" />
              清空
            </Button>
            <Button variant="outline" size="sm" onClick={exportLogs}>
              <Download className="h-4 w-4" />
              导出
            </Button>
          </div>
        </CardHeader>
        <CardContent className="space-y-2">
          {/* 筛选工具栏：级别下拉 + 关键词输入 */}
          <div className="flex flex-wrap gap-2">
            <Select value={level} onValueChange={setLevel}>
              <SelectTrigger className="w-32" aria-label="日志级别">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="ALL">全部级别</SelectItem>
                <SelectItem value="INFO">INFO</SelectItem>
                <SelectItem value="WARN">WARN</SelectItem>
                <SelectItem value="ERROR">ERROR</SelectItem>
              </SelectContent>
            </Select>
            <div className="relative w-full sm:w-72">
              <Search className="absolute left-2.5 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" />
              <Input
                value={keyword}
                onChange={(e) => setKeyword(e.target.value)}
                placeholder="关键词搜索（消息与属性）"
                className="pl-8"
              />
            </div>
          </div>

          {/* 日志内容区：终端风格 */}
          <div
            ref={boxRef}
            className="h-[60vh] overflow-auto rounded-md bg-zinc-950 p-3 font-mono text-xs leading-5 text-zinc-200"
          >
            {display.length === 0 ? (
              <p className="text-zinc-500">暂无匹配日志</p>
            ) : (
              display.map((e) => (
                <div key={e.seq}>
                  <span className="text-zinc-500">{e.time.slice(11, 23)} </span>
                  <span className={levelColor[e.level] ?? "text-zinc-200"}>[{e.level}]</span>{" "}
                  <span>{e.msg}</span>
                  {e.attrs.length > 0 && (
                    <span className="text-zinc-400">
                      {" "}
                      {e.attrs.map((a) => `${a.k}=${a.v}`).join(" ")}
                    </span>
                  )}
                </div>
              ))
            )}
          </div>
        </CardContent>
      </Card>

      {/* 清空确认对话框 */}
      <AlertDialog open={clearOpen} onOpenChange={setClearOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>确认清空当前日志缓冲？</AlertDialogTitle>
            <AlertDialogDescription>
              仅清空页面已接收的日志（客户端缓冲），服务端日志与控制台输出不受影响；
              新日志将继续实时流入。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction onClick={clear}>确认清空</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
