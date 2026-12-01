import { useEffect, useRef, useState } from "react";
import type { LogEntry } from "@/types";

// 实时日志订阅 Hook：
//   SSE 连接（EventSource 原生断线自动重连，服务端按 Last-Event-ID 去重续传）
//   + 客户端环形缓冲（超容量丢弃最旧）+ 暂停/恢复（暂停期间积压，恢复时合并）。
export function useLogStream(cap = 5000) {
  const [entries, setEntries] = useState<LogEntry[]>([]);
  const [connected, setConnected] = useState(false);
  const [paused, setPausedState] = useState(false);
  const [pendingCount, setPendingCount] = useState(0);

  // 暂停标记与积压队列走 ref：SSE 回调闭包内实时读取，避免重连 useEffect
  const pausedRef = useRef(false);
  const pendingRef = useRef<LogEntry[]>([]);

  useEffect(() => {
    const es = new EventSource("/api/admin/logs/stream");
    es.onopen = () => setConnected(true);
    es.onerror = () => setConnected(false);
    es.onmessage = (ev) => {
      let e: LogEntry;
      try {
        e = JSON.parse(ev.data);
      } catch {
        return; // 跳过无法解析的帧
      }
      if (pausedRef.current) {
        // 暂停中：仅入积压队列（同样有界，防止内存膨胀）
        pendingRef.current.push(e);
        if (pendingRef.current.length > cap) {
          pendingRef.current.splice(0, pendingRef.current.length - cap);
        }
        setPendingCount(pendingRef.current.length);
        return;
      }
      setEntries((prev) => {
        const next = prev.length >= cap ? prev.slice(prev.length - cap + 1) : prev.slice();
        next.push(e);
        return next;
      });
    };
    return () => es.close();
  }, [cap]);

  // 切换暂停/恢复；恢复时把积压日志合并进主缓冲
  const setPaused = (p: boolean) => {
    pausedRef.current = p;
    setPausedState(p);
    if (!p) {
      const merged = pendingRef.current;
      pendingRef.current = [];
      setPendingCount(0);
      if (merged.length) {
        setEntries((prev) => [...prev, ...merged].slice(-cap));
      }
    }
  };

  // 清空客户端缓冲（不影响服务端环形缓冲）
  const clear = () => {
    setEntries([]);
    pendingRef.current = [];
    setPendingCount(0);
  };

  return { entries, connected, paused, setPaused, pendingCount, clear };
}
