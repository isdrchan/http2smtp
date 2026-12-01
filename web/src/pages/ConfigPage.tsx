import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";
import { Eye, EyeOff, Loader2, RotateCw, Save } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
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
import { api, ApiError } from "@/lib/api";
import type { ConfigItem } from "@/types";

// 配置管理页：t_config 可视化编辑 + 校验 + 确认保存 + 热加载 + 平滑重启

// 客户端校验规则（与服务端 validateConfigValue 保持一致，先拦一道减少无效往返）
function validate(key: string, value: string): string | null {
  const v = value.trim();
  const intIn = (min: number, max: number) => {
    const n = Number(v);
    return Number.isInteger(n) && n >= min && n <= max ? null : `应为 ${min}-${max} 的整数`;
  };
  switch (key) {
    case "smtp_host":
      if (!v) return "不能为空";
      if (v.length > 255) return "长度不能超过 255";
      return null;
    case "smtp_port":
      return intIn(1, 65535);
    case "http_listen_port":
      return intIn(1, 65535);
    case "send_task_interval_seconds":
      return intIn(1, 86400);
    case "max_retry_count":
      return intIn(0, 100);
    case "smtp_timeout_seconds":
      return intIn(1, 600);
    case "smtp_encryption":
      return ["ssl", "starttls", "none"].includes(v) ? null : "应为 ssl / starttls / none";
    case "smtp_ssl_skip_verify":
      return v === "true" || v === "false" ? null : "应为 true / false";
    case "recipient_email":
      if (!v) return "不能为空";
      if (v.length > 128) return "长度不能超过 128";
      if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(v)) return "邮箱格式不正确";
      return null;
    case "smtp_username":
    case "smtp_from_name":
      return v.length > 128 ? "长度不能超过 128" : null;
    case "smtp_password":
      return value.length > 512 ? "长度不能超过 512" : null;
    default:
      return value.length > 512 ? "长度不能超过 512" : null;
  }
}

export default function ConfigPage() {
  const [items, setItems] = useState<ConfigItem[]>([]);
  const [loading, setLoading] = useState(true);
  // 编辑中的值（key → value）；仅保存与原值不同的项
  const [edits, setEdits] = useState<Record<string, string>>({});
  const [saving, setSaving] = useState(false);
  const [saveOpen, setSaveOpen] = useState(false); // 保存确认对话框
  const [restartOpen, setRestartOpen] = useState(false); // 重启确认对话框
  const [restarting, setRestarting] = useState(false); // 重启进行中（轮询新进程就绪）
  const [showPw, setShowPw] = useState(false); // 密码明文显示开关
  const pollTimer = useRef<number | null>(null); // 重启轮询定时器（卸载时清理）

  // 加载配置列表
  const load = useCallback(async () => {
    setLoading(true);
    try {
      const data = await api.get<{ items: ConfigItem[] }>("/api/admin/config");
      setItems(data.items);
      setEdits({});
    } catch (e) {
      toast.error((e as ApiError).message);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    load();
    return () => {
      if (pollTimer.current) window.clearInterval(pollTimer.current);
    };
  }, [load]);

  // 已修改的配置项（原值对比）
  const dirtyItems = useMemo(
    () => items.filter((it) => (edits[it.key] ?? it.value) !== it.value),
    [items, edits]
  );
  // 修改项中的校验错误（key → 错误信息）
  const errors = useMemo(() => {
    const m: Record<string, string> = {};
    for (const it of dirtyItems) {
      const msg = validate(it.key, edits[it.key] ?? "");
      if (msg) m[it.key] = msg;
    }
    return m;
  }, [dirtyItems, edits]);
  const hasError = Object.keys(errors).length > 0;

  // 执行保存：确认对话框后调用
  const doSave = async () => {
    setSaving(true);
    try {
      const data = await api.put<{ updated: number; need_restart: boolean }>("/api/admin/config", {
        items: dirtyItems.map((it) => ({ key: it.key, value: edits[it.key] })),
      });
      toast.success(`已保存 ${data.updated} 项配置（热配置即时生效）`);
      setSaveOpen(false);
      if (data.need_restart) {
        // 监听端口为冷配置：保存后引导平滑重启
        setRestartOpen(true);
      } else {
        await load();
      }
    } catch (e) {
      toast.error((e as ApiError).message);
    } finally {
      setSaving(false);
    }
  };

  // 执行平滑重启：触发后轮询 /api/admin/meta 直到新进程就绪（超时 90s）
  const doRestart = async () => {
    setRestartOpen(false);
    setRestarting(true);
    try {
      await api.post("/api/admin/restart");
      toast.info("重启请求已受理，等待服务就绪…");
    } catch (e) {
      toast.error((e as ApiError).message);
      setRestarting(false);
      return;
    }
    const deadline = Date.now() + 90_000;
    pollTimer.current = window.setInterval(async () => {
      if (Date.now() > deadline) {
        window.clearInterval(pollTimer.current!);
        pollTimer.current = null;
        setRestarting(false);
        toast.error("等待服务就绪超时，请检查服务状态");
        return;
      }
      try {
        await api.get("/api/admin/meta");
        window.clearInterval(pollTimer.current!);
        pollTimer.current = null;
        setRestarting(false);
        toast.success("服务平滑重启完成");
        await load();
      } catch {
        // 新进程尚未就绪（连接被拒属预期），继续轮询
      }
    }, 1000);
  };

  // 单个配置项的编辑控件（按 key 特化：枚举用下拉、密码用密码框）
  const renderControl = (it: ConfigItem) => {
    const value = edits[it.key] ?? it.value;
    const onChange = (v: string) => setEdits((prev) => ({ ...prev, [it.key]: v }));
    if (it.key === "smtp_encryption") {
      return (
        <Select value={value} onValueChange={onChange}>
          <SelectTrigger className="w-full sm:w-64" aria-label={it.key}>
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="ssl">ssl（隐式 TLS，465）</SelectItem>
            <SelectItem value="starttls">starttls（显式 TLS，587）</SelectItem>
            <SelectItem value="none">none（明文，25）</SelectItem>
          </SelectContent>
        </Select>
      );
    }
    if (it.key === "smtp_ssl_skip_verify") {
      return (
        <Select value={value} onValueChange={onChange}>
          <SelectTrigger className="w-full sm:w-64" aria-label={it.key}>
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="false">false（校验证书，推荐）</SelectItem>
            <SelectItem value="true">true（跳过校验，仅内网自签场景）</SelectItem>
          </SelectContent>
        </Select>
      );
    }
    if (it.key === "smtp_password") {
      return (
        <div className="relative w-full sm:w-96">
          <Input
            type={showPw ? "text" : "password"}
            value={value}
            onChange={(e) => onChange(e.target.value)}
            autoComplete="off"
            className="pr-10"
          />
          <button
            type="button"
            onClick={() => setShowPw((s) => !s)}
            className="absolute right-2 top-1/2 -translate-y-1/2 text-muted-foreground hover:text-foreground"
            aria-label={showPw ? "隐藏密码" : "显示密码"}
          >
            {showPw ? <EyeOff className="h-4 w-4" /> : <Eye className="h-4 w-4" />}
          </button>
        </div>
      );
    }
    return (
      <Input
        value={value}
        onChange={(e) => onChange(e.target.value)}
        className="w-full sm:w-96"
        aria-label={it.key}
      />
    );
  };

  return (
    <div className="mx-auto max-w-4xl space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h1 className="text-xl font-semibold">配置管理</h1>
          <p className="text-sm text-muted-foreground">
            编辑 t_config 配置项；SMTP/重试/间隔等保存后即时生效，监听端口需平滑重启
          </p>
        </div>
        <div className="flex gap-2">
          <Button variant="outline" onClick={() => setRestartOpen(true)} disabled={restarting}>
            {restarting ? <Loader2 className="h-4 w-4 animate-spin" /> : <RotateCw className="h-4 w-4" />}
            {restarting ? "重启中…" : "平滑重启"}
          </Button>
          <Button onClick={() => setSaveOpen(true)} disabled={dirtyItems.length === 0 || hasError || saving}>
            {saving ? <Loader2 className="h-4 w-4 animate-spin" /> : <Save className="h-4 w-4" />}
            保存修改{dirtyItems.length > 0 ? `（${dirtyItems.length}）` : ""}
          </Button>
        </div>
      </div>

      {/* 重启进行中的全页提示条 */}
      {restarting && (
        <div className="flex items-center gap-2 rounded-md border border-amber-300 bg-amber-50 px-4 py-3 text-sm text-amber-800">
          <Loader2 className="h-4 w-4 animate-spin" />
          服务正在平滑重启（优雅退出进行中的发送后拉起新进程），就绪后自动恢复…
        </div>
      )}

      {/* 校验错误汇总提示 */}
      {hasError && (
        <div className="rounded-md border border-red-300 bg-red-50 px-4 py-3 text-sm text-red-700">
          存在 {Object.keys(errors).length} 项配置校验未通过，请修正后再保存。
        </div>
      )}

      <Card>
        <CardHeader>
          <CardTitle>业务配置（t_config）</CardTitle>
          <CardDescription>
            共 {items.length} 项；修改后点击"保存修改"，服务每轮任务热读取配置
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-5">
          {loading ? (
            // 加载骨架
            Array.from({ length: 6 }).map((_, i) => <Skeleton key={i} className="h-14 w-full" />)
          ) : (
            items.map((it) => {
              const dirty = (edits[it.key] ?? it.value) !== it.value;
              const err = errors[it.key];
              return (
                <div key={it.key} className="space-y-1.5">
                  <div className="flex flex-wrap items-baseline gap-2">
                    <Label className="font-mono">{it.key}</Label>
                    {dirty && <span className="text-xs text-amber-600">已修改</span>}
                    <span className="text-xs text-muted-foreground">{it.remark}</span>
                  </div>
                  {renderControl(it)}
                  {err && <p className="text-xs text-red-600">{err}</p>}
                  <p className="text-xs text-muted-foreground">更新时间：{it.updated_at}</p>
                </div>
              );
            })
          )}
        </CardContent>
      </Card>

      {/* 保存确认对话框：列出全部变更项 */}
      <AlertDialog open={saveOpen} onOpenChange={setSaveOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>确认保存配置修改？</AlertDialogTitle>
            <AlertDialogDescription asChild>
              <div className="space-y-2">
                <p>以下 {dirtyItems.length} 项配置将被写入 t_config：</p>
                <ul className="max-h-56 space-y-1 overflow-auto rounded-md bg-muted p-2 font-mono text-xs">
                  {dirtyItems.map((it) => (
                    <li key={it.key}>
                      {it.key}:{" "}
                      <span className="text-muted-foreground line-through">{it.value || "（空）"}</span>
                      {" → "}
                      <span className="font-semibold">
                        {it.key.includes("password") ? "***" : edits[it.key]}
                      </span>
                    </li>
                  ))}
                </ul>
              </div>
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={saving}>取消</AlertDialogCancel>
            <AlertDialogAction
              onClick={(e) => {
                e.preventDefault(); // 阻止默认关闭，等保存完成后再关
                doSave();
              }}
            >
              {saving && <Loader2 className="h-4 w-4 animate-spin" />}
              确认保存
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* 平滑重启确认对话框 */}
      <AlertDialog open={restartOpen} onOpenChange={(o) => !restarting && setRestartOpen(o)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>确认平滑重启服务？</AlertDialogTitle>
            <AlertDialogDescription>
              服务将优雅退出（进行中的邮件发送自然完成后状态完整回写，不丢信、不重复发送），
              随后自动拉起新进程，全程约需数秒到数十秒。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={restarting}>取消</AlertDialogCancel>
            <AlertDialogAction onClick={doRestart}>
              <RotateCw className="h-4 w-4" />
              立即重启
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
