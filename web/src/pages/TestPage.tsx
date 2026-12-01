import { useEffect, useMemo, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { toast } from "sonner";
import { Loader2, Send } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Textarea } from "@/components/ui/textarea";
import { Badge } from "@/components/ui/badge";
import { Switch } from "@/components/ui/switch";
import { api, ApiError } from "@/lib/api";
import { useLogStream } from "@/lib/useLogStream";
import type { SendResp } from "@/types";

// 发信测试调试页：可视化表单 → 触发 /api/send → 展示响应结果 + 实时调试日志

// 日志级别配色（与实时日志页一致）
const levelColor: Record<string, string> = {
  INFO: "text-blue-600",
  WARN: "text-amber-600",
  ERROR: "text-red-600",
  DEBUG: "text-muted-foreground",
};

// 发送结果（含耗时）
interface SendResult extends SendResp {
  elapsedMs: number;
}

export default function TestPage() {
  // 表单字段
  const [subject, setSubject] = useState("测试邮件");
  const [senderName, setSenderName] = useState("");
  const [body, setBody] = useState("Hello http2smtp\n这是一封测试邮件。");
  const [sending, setSending] = useState(false);
  const [result, setResult] = useState<SendResult | null>(null);

  // 实时调试日志（小容量缓冲）与关键词过滤
  const { entries, connected } = useLogStream(200);
  const [logFilter, setLogFilter] = useState("");
  const [autoScroll, setAutoScroll] = useState(true);
  const logBoxRef = useRef<HTMLDivElement>(null);

  // 发送测试请求
  const doSend = async () => {
    setSending(true);
    const start = performance.now();
    try {
      const resp = await api.postRaw<SendResp>("/api/send", {
        subject,
        body,
        sender_name: senderName,
      });
      const elapsedMs = Math.round(performance.now() - start);
      setResult({ ...resp, elapsedMs });
      if (resp.code === 0) {
        toast.success(`请求成功已入库（记录 ID：${resp.id ?? "未知"}），等待异步发送`);
        // 自动聚焦该记录的调试日志
        if (resp.id) setLogFilter(String(resp.id));
      } else {
        toast.error(`业务失败（code=${resp.code}）：${resp.msg}`);
      }
    } catch (e) {
      toast.error((e as ApiError).message);
    } finally {
      setSending(false);
    }
  };

  // 日志过滤：关键词匹配消息或任意属性值
  const filtered = useMemo(() => {
    const kw = logFilter.trim().toLowerCase();
    if (!kw) return entries;
    return entries.filter(
      (e) =>
        e.msg.toLowerCase().includes(kw) ||
        e.attrs.some((a) => a.k.toLowerCase().includes(kw) || a.v.toLowerCase().includes(kw))
    );
  }, [entries, logFilter]);

  // 自动滚动到底部
  useEffect(() => {
    if (autoScroll && logBoxRef.current) {
      logBoxRef.current.scrollTop = logBoxRef.current.scrollHeight;
    }
  }, [filtered.length, autoScroll]);

  return (
    <div className="mx-auto max-w-4xl space-y-4">
      <div>
        <h1 className="text-xl font-semibold">发信测试</h1>
        <p className="text-sm text-muted-foreground">
          模拟设备请求 /api/send（仅入库即返回，实际发送由定时任务异步完成）
        </p>
      </div>

      <div className="grid gap-4 lg:grid-cols-2">
        {/* 测试表单 */}
        <Card>
          <CardHeader>
            <CardTitle>测试参数</CardTitle>
            <CardDescription>收信邮箱取服务端 t_config.recipient_email 配置</CardDescription>
          </CardHeader>
          <CardContent className="space-y-4">
            <div className="space-y-1.5">
              <Label htmlFor="subject">邮件主题</Label>
              <Input
                id="subject"
                value={subject}
                onChange={(e) => setSubject(e.target.value)}
                placeholder="允许为空"
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="sender">发件人显示名（可选）</Label>
              <Input
                id="sender"
                value={senderName}
                onChange={(e) => setSenderName(e.target.value)}
                placeholder="空则使用配置的 smtp_from_name"
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="body">邮件正文</Label>
              <Textarea
                id="body"
                value={body}
                onChange={(e) => setBody(e.target.value)}
                rows={6}
                placeholder="允许为空"
              />
            </div>
            <Button onClick={doSend} disabled={sending} className="w-full">
              {sending ? <Loader2 className="h-4 w-4 animate-spin" /> : <Send className="h-4 w-4" />}
              {sending ? "发送中…" : "发送测试请求"}
            </Button>
          </CardContent>
        </Card>

        {/* 响应结果 */}
        <Card>
          <CardHeader>
            <CardTitle>响应结果</CardTitle>
            <CardDescription>code=0 表示已入库；发送状态见发信记录页</CardDescription>
          </CardHeader>
          <CardContent>
            {result ? (
              <div className="space-y-2 text-sm">
                <div className="flex items-center gap-2">
                  <Badge variant={result.code === 0 ? "secondary" : "destructive"}>
                    code = {result.code}
                  </Badge>
                  <span>{result.code === 0 ? "成功" : "失败"}</span>
                  <span className="ml-auto text-xs text-muted-foreground">{result.elapsedMs} ms</span>
                </div>
                <div className="rounded-md bg-muted p-3 font-mono text-xs">
                  <pre className="whitespace-pre-wrap">{JSON.stringify(result, null, 2)}</pre>
                </div>
                <p className="text-xs text-muted-foreground">
                  p1 = 服务器时间；p3 = 时区；id = 入库记录 ID（可用于下方日志过滤）
                </p>
                <Link to="/records" className="text-sm text-blue-600 hover:underline">
                  → 前往发信记录页查看异步发送状态
                </Link>
              </div>
            ) : (
              <p className="py-10 text-center text-sm text-muted-foreground">
                尚未发送请求；发送后此处展示响应结果
              </p>
            )}
          </CardContent>
        </Card>
      </div>

      {/* 实时调试日志 */}
      <Card>
        <CardHeader className="flex-row flex-wrap items-center justify-between space-y-0">
          <div className="space-y-1.5">
            <CardTitle>调试日志</CardTitle>
            <CardDescription>
              服务实时日志{connected ? "（已连接）" : "（未连接）"}
              {result?.id ? "，默认过滤最近一次发送的记录 ID" : ""}
            </CardDescription>
          </div>
          <div className="flex items-center gap-3">
            <div className="flex items-center gap-2 text-sm text-muted-foreground">
              <Switch checked={autoScroll} onCheckedChange={setAutoScroll} />
              自动滚动
            </div>
          </div>
        </CardHeader>
        <CardContent className="space-y-2">
          <Input
            value={logFilter}
            onChange={(e) => setLogFilter(e.target.value)}
            placeholder="日志过滤关键词（如记录 ID、subject、error）"
            className="max-w-sm"
          />
          <div
            ref={logBoxRef}
            className="h-72 overflow-auto rounded-md bg-zinc-950 p-3 font-mono text-xs leading-5 text-zinc-200"
          >
            {filtered.length === 0 ? (
              <p className="text-zinc-500">暂无匹配日志</p>
            ) : (
              filtered.map((e) => (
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
    </div>
  );
}
