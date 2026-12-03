import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";
import { ChevronLeft, ChevronRight, Loader2, RefreshCw, Search, Trash2, X } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { Card, CardContent } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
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
import type { SendRecord } from "@/types";

// 发信记录管理页：分页列表 + 状态筛选 + 关键词搜索 + 单条/批量删除 + 详情查看

// 状态定义（与后端 t_send_record.status 对齐）
const STATUS_LIST = [
  { value: 0, label: "待发送" },
  { value: 1, label: "发送中" },
  { value: 2, label: "发送成功" },
  { value: 3, label: "发送失败" },
];

// 状态徽标渲染：不同状态配色区分
function StatusBadge({ status }: { status: number }) {
  const item = STATUS_LIST.find((s) => s.value === status);
  switch (status) {
    case 2:
      return <Badge className="border-transparent bg-emerald-600 text-white">发送成功</Badge>;
    case 3:
      return <Badge variant="destructive">发送失败</Badge>;
    case 1:
      return <Badge className="border-transparent bg-blue-600 text-white">发送中</Badge>;
    default:
      return <Badge variant="secondary">待发送</Badge>;
  }
}

interface PageData {
  total: number;
  page: number;
  page_size: number;
  items: SendRecord[];
  stats: RecordStats; // 全量统计指标（随每次查询返回并联动刷新）
}

// 全量统计指标（后端 recordStats）
interface RecordStats {
  total_all: number; // 发信记录全量总条数
  today: number; // 今日新增
  month: number; // 本月新增
}

// 统计指标条目：单行布局——label 左对齐、数值右对齐，基线对齐保证四项纵向整齐
function StatItem({ label, value }: { label: string; value?: number }) {
  return (
    <div className="flex items-baseline justify-between gap-2">
      <span className="whitespace-nowrap text-xs text-muted-foreground">{label}</span>
      <span className="text-lg font-semibold leading-6 tabular-nums">{value ?? "—"}</span>
    </div>
  );
}

// 正文缓存（记录 ID → 完整正文）：悬浮浮层懒加载详情后缓存，避免重复请求
const bodyCache = new Map<number, string>();

// 主题单元格：鼠标悬浮延迟 250ms 弹出浮层展示完整邮件正文（移出立即消失），
// 点击主题文本直接打开详情弹窗。外层容器不加 truncate（防浮层被裁剪），
// 浮层限宽且左对齐，不会遮挡行尾操作按钮区。
// 稳定性要点：浮层与主题之间的间隙用浮层容器的 pt-1 内边距填充（而非 mt-1 外边距），
// 使"主题 → 间隙 → 浮层"全程都在本容器的鼠标范围内，避免移入浮层途中触发 mouseleave 导致闪灭。
function SubjectCell({ record, onOpenDetail }: { record: SendRecord; onOpenDetail: (id: number) => void }) {
  const [open, setOpen] = useState(false);
  // null = 未加载；"" 空正文；非空为正文内容
  const [body, setBody] = useState<string | null>(bodyCache.get(record.id) ?? null);
  const timer = useRef<number | null>(null);

  // 组件卸载清理定时器，防止内存泄漏与卸载后 setState
  useEffect(() => {
    return () => {
      if (timer.current) window.clearTimeout(timer.current);
    };
  }, []);

  // 悬浮进入：延迟展示浮层；正文未缓存时拉取详情（失败退回列表预览文本）
  const handleEnter = () => {
    timer.current = window.setTimeout(async () => {
      setOpen(true);
      if (!bodyCache.has(record.id)) {
        try {
          const d = await api.get<SendRecord>(`/api/admin/records/detail?id=${record.id}`);
          bodyCache.set(record.id, d.body);
        } catch {
          bodyCache.set(record.id, record.body); // 拉取失败退回列表预览（截断文本）
        }
      }
      setBody(bodyCache.get(record.id) ?? "");
    }, 250);
  };

  // 悬浮移出：立即取消定时器并关闭浮层（浮层为本容器子元素，移入浮层不触发）
  const handleLeave = () => {
    if (timer.current) window.clearTimeout(timer.current);
    setOpen(false);
  };

  return (
    // 外层 block 占满单元格宽度：主题列由表格布局分配剩余宽度，此处不再限制 max-w
    <span
      className="relative block"
      onMouseEnter={handleEnter}
      onMouseLeave={handleLeave}
      onClick={() => onOpenDetail(record.id)}
    >
      <span className="block cursor-pointer truncate hover:underline" title={record.subject}>
        {record.subject || <span className="text-muted-foreground">（无主题）</span>}
      </span>
      {open && (
        // 外层容器仅负责占住"主题与浮层之间的间隙"（pt-1 属于元素自身区域，鼠标经过不触发 mouseleave）；
        // 点击浮层内容时阻断事件冒泡，避免透传到主题列本身的 onClick（打开详情弹窗）
        <span
          className="absolute left-0 top-full z-50 block w-96 max-w-[80vw] pt-1"
          onClick={(e) => e.stopPropagation()}
        >
          <span className="block rounded-md border bg-popover p-3 text-xs shadow-lg">
            <span className="mb-1 block font-semibold text-muted-foreground">邮件正文</span>
            <span className="block max-h-48 overflow-auto whitespace-pre-wrap font-mono leading-5">
              {body ?? "正文加载中…"}
            </span>
          </span>
        </span>
      )}
    </span>
  );
}

export default function RecordsPage() {
  const [data, setData] = useState<PageData | null>(null);
  const [loading, setLoading] = useState(true);
  // 查询条件
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);
  const [status, setStatus] = useState("all"); // all | 0 | 1 | 2 | 3
  const [keyword, setKeyword] = useState(""); // 输入框（未应用）
  const [appliedKeyword, setAppliedKeyword] = useState(""); // 已应用的关键词（点击搜索/回车后生效）
  // 选择与删除
  const [selected, setSelected] = useState<Set<number>>(new Set());
  const [deleteIds, setDeleteIds] = useState<number[] | null>(null); // 待删除（确认对话框打开时非空）
  const [deleting, setDeleting] = useState(false);
  // 详情对话框
  const [detail, setDetail] = useState<SendRecord | null>(null);
  const [detailLoading, setDetailLoading] = useState(false);
  // 跳页输入
  const [jumpPage, setJumpPage] = useState("");

  // 分页查询（查询条件变化自动刷新）
  const load = useCallback(async () => {
    setLoading(true);
    try {
      const params = new URLSearchParams({
        page: String(page),
        page_size: String(pageSize),
      });
      if (status !== "all") params.set("status", status);
      if (appliedKeyword) params.set("keyword", appliedKeyword);
      const d = await api.get<PageData>(`/api/admin/records?${params}`);
      setData(d);
      setSelected(new Set()); // 翻页/筛选后清空选择
    } catch (e) {
      toast.error((e as ApiError).message);
    } finally {
      setLoading(false);
    }
  }, [page, pageSize, status, appliedKeyword]);

  useEffect(() => {
    load();
  }, [load]);

  const totalPages = useMemo(
    () => (data ? Math.max(1, Math.ceil(data.total / data.page_size)) : 1),
    [data]
  );

  // 应用搜索（回车或点击按钮）：重置到第一页
  const applySearch = () => {
    setAppliedKeyword(keyword.trim());
    setPage(1);
  };

  // 清空搜索：同时清掉输入框与已应用的搜索条件，并回到第一页
  const clearSearch = () => {
    setKeyword("");
    setAppliedKeyword("");
    setPage(1);
  };

  // 全选/取消全选（当前页）
  const allChecked = !!data && data.items.length > 0 && data.items.every((r) => selected.has(r.id));
  const toggleAll = () => {
    if (!data) return;
    setSelected(allChecked ? new Set() : new Set(data.items.map((r) => r.id)));
  };

  // 执行删除（单个/批量共用）
  const doDelete = async () => {
    if (!deleteIds) return;
    setDeleting(true);
    try {
      const d = await api.del<{ deleted: number }>("/api/admin/records", { ids: deleteIds });
      toast.success(`已删除 ${d.deleted} 条记录`);
      setDeleteIds(null);
      // 当前页删空后回退一页
      if (data && data.items.length === deleteIds.length && page > 1) {
        setPage(page - 1);
      } else {
        await load();
      }
    } catch (e) {
      toast.error((e as ApiError).message);
    } finally {
      setDeleting(false);
    }
  };

  // 查看详情（全文）
  const openDetail = async (id: number) => {
    setDetailLoading(true);
    setDetail(null);
    try {
      const d = await api.get<SendRecord>(`/api/admin/records/detail?id=${id}`);
      setDetail(d);
    } catch (e) {
      toast.error((e as ApiError).message);
    } finally {
      setDetailLoading(false);
    }
  };

  // 跳转指定页
  const doJump = () => {
    const n = parseInt(jumpPage, 10);
    if (Number.isInteger(n) && n >= 1 && n <= totalPages) {
      setPage(n);
      setJumpPage("");
    } else {
      toast.error(`页码应为 1-${totalPages} 的整数`);
    }
  };

  return (
    <div className="space-y-4">
      <div>
        <h1 className="text-xl font-semibold">发信记录</h1>
        <p className="text-sm text-muted-foreground">t_send_record 发信记录查询与管理</p>
      </div>

      {/* 筛选工具栏 */}
      <Card>
        <CardContent className="flex flex-wrap items-center gap-2 p-4">
          {/* 搜索输入框：有内容时右侧显示清空按钮 */}
          <div className="relative w-full sm:w-72">
            <Input
              value={keyword}
              onChange={(e) => setKeyword(e.target.value)}
              onKeyDown={(e) => e.key === "Enter" && applySearch()}
              placeholder="搜索主题 / 发件人 / 收件人"
              className="pr-8"
            />
            {keyword && (
              <button
                type="button"
                onClick={clearSearch}
                aria-label="清空搜索"
                title="清空搜索"
                className="absolute right-2 top-1/2 -translate-y-1/2 rounded-sm text-muted-foreground transition-colors hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            )}
          </div>
          <Select
            value={status}
            onValueChange={(v) => {
              setStatus(v);
              setPage(1);
            }}
          >
            <SelectTrigger className="w-36" aria-label="状态筛选">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="all">全部状态</SelectItem>
              {STATUS_LIST.map((s) => (
                <SelectItem key={s.value} value={String(s.value)}>
                  {s.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Button variant="secondary" onClick={applySearch}>
            <Search className="h-4 w-4" />
            搜索
          </Button>
          {/* 刷新：保留当前筛选条件重新拉取列表与统计指标 */}
          <Button variant="outline" onClick={() => load()} disabled={loading}>
            {loading ? <Loader2 className="h-4 w-4 animate-spin" /> : <RefreshCw className="h-4 w-4" />}
            刷新
          </Button>
          <div className="ml-auto">
            <Button
              variant="destructive"
              disabled={selected.size === 0}
              onClick={() => setDeleteIds([...selected])}
            >
              <Trash2 className="h-4 w-4" />
              批量删除（{selected.size}）
            </Button>
          </div>
        </CardContent>
      </Card>

      {/* 统计指标：单卡四列单行布局（移动端两列）；匹配数随搜索条件联动，其余为全量口径（随每次查询一并返回） */}
      <Card>
        <CardContent className="grid grid-cols-2 gap-x-6 gap-y-1.5 px-4 py-2.5 md:grid-cols-4">
          <StatItem label="匹配记录" value={data?.total} />
          <StatItem label="全部记录" value={data?.stats.total_all} />
          <StatItem label="今日新增" value={data?.stats.today} />
          <StatItem label="本月新增" value={data?.stats.month} />
        </CardContent>
      </Card>

      {/* 记录表格 */}
      <Card>
        <CardContent className="p-4">
          {loading ? (
            <div className="space-y-2">
              {Array.from({ length: 6 }).map((_, i) => (
                <Skeleton key={i} className="h-10 w-full" />
              ))}
            </div>
          ) : !data || data.items.length === 0 ? (
            <p className="py-10 text-center text-sm text-muted-foreground">暂无记录</p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead className="w-10">
                    <Checkbox checked={allChecked} onCheckedChange={toggleAll} aria-label="全选" />
                  </TableHead>
                  {/* 列宽策略：主题列 w-full 占满剩余宽度；其余列不设固定宽度、内容不折行，由浏览器按内容自适应 */}
                  <TableHead className="w-16">ID</TableHead>
                  <TableHead className="w-full">主题</TableHead>
                  <TableHead className="hidden whitespace-nowrap md:table-cell">发件人</TableHead>
                  <TableHead className="hidden whitespace-nowrap lg:table-cell">收件人</TableHead>
                  {/* 状态列：nowrap 防止徽标文字被挤压折行（宽度自适应文字内容） */}
                  <TableHead className="whitespace-nowrap">状态</TableHead>
                  <TableHead className="hidden whitespace-nowrap sm:table-cell">重试</TableHead>
                  <TableHead className="hidden whitespace-nowrap md:table-cell">创建时间</TableHead>
                  <TableHead className="text-right">操作</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {data.items.map((r) => (
                  <TableRow key={r.id} data-state={selected.has(r.id) ? "selected" : undefined}>
                    <TableCell>
                      <Checkbox
                        checked={selected.has(r.id)}
                        onCheckedChange={(c) => {
                          const next = new Set(selected);
                          if (c) next.add(r.id);
                          else next.delete(r.id);
                          setSelected(next);
                        }}
                        aria-label={`选择 ${r.id}`}
                      />
                    </TableCell>
                    <TableCell className="whitespace-nowrap font-mono text-xs">{r.id}</TableCell>
                    {/* max-w-0 + w-full：主题列占满剩余宽度且内容不参与列宽计算，truncate 正常生效 */}
                    <TableCell className="w-full max-w-0">
                      <SubjectCell record={r} onOpenDetail={openDetail} />
                    </TableCell>
                    {/* 其余列：不折行、无固定宽度，按内容最大长度自适应 */}
                    <TableCell className="hidden whitespace-nowrap md:table-cell">
                      {r.sender_name || "-"}
                    </TableCell>
                    <TableCell className="hidden whitespace-nowrap lg:table-cell">{r.recipient_email}</TableCell>
                    {/* 状态列：nowrap 保证徽标文字完整单行显示、不被主题列挤压 */}
                    <TableCell className="whitespace-nowrap">
                      <StatusBadge status={r.status} />
                    </TableCell>
                    <TableCell className="hidden sm:table-cell">{r.retry_count}</TableCell>
                    <TableCell className="hidden whitespace-nowrap text-xs text-muted-foreground md:table-cell">
                      {r.created_at}
                    </TableCell>
                    <TableCell className="text-right">
                      <div className="flex justify-end gap-1">
                        <Button variant="ghost" size="sm" onClick={() => openDetail(r.id)}>
                          详情
                        </Button>
                        <Button variant="ghost" size="sm" className="text-red-600" onClick={() => setDeleteIds([r.id])}>
                          删除
                        </Button>
                      </div>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      {/* 分页工具栏：每页条数 / 上一页 / 页码 / 下一页 / 跳页 */}
      {data && (
        <div className="flex flex-wrap items-center justify-between gap-2 text-sm">
          <div className="flex items-center gap-2">
            <span className="text-muted-foreground">每页</span>
            <Select
              value={String(pageSize)}
              onValueChange={(v) => {
                setPageSize(Number(v));
                setPage(1);
              }}
            >
              <SelectTrigger className="h-8 w-20" aria-label="每页条数">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {[10, 20, 50, 100].map((n) => (
                  <SelectItem key={n} value={String(n)}>
                    {n}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <span className="text-muted-foreground">
              共 {data.total} 条 / {totalPages} 页
            </span>
          </div>
          <div className="flex items-center gap-2">
            <Button variant="outline" size="sm" disabled={page <= 1 || loading} onClick={() => setPage(page - 1)}>
              <ChevronLeft className="h-4 w-4" />
              上一页
            </Button>
            <span>
              第 {page} / {totalPages} 页
            </span>
            <Button
              variant="outline"
              size="sm"
              disabled={page >= totalPages || loading}
              onClick={() => setPage(page + 1)}
            >
              下一页
              <ChevronRight className="h-4 w-4" />
            </Button>
            <Input
              value={jumpPage}
              onChange={(e) => setJumpPage(e.target.value)}
              onKeyDown={(e) => e.key === "Enter" && doJump()}
              placeholder="页码"
              className="h-8 w-20"
            />
            <Button variant="secondary" size="sm" onClick={doJump}>
              跳转
            </Button>
          </div>
        </div>
      )}

      {/* 删除确认对话框（单个/批量共用） */}
      <AlertDialog open={deleteIds !== null} onOpenChange={(o) => !o && setDeleteIds(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>确认删除 {deleteIds?.length ?? 0} 条发信记录？</AlertDialogTitle>
            <AlertDialogDescription>
              {deleteIds && deleteIds.length <= 5
                ? `将删除记录：${deleteIds.join("、")}。`
                : "将删除选中的全部记录。"}
              删除后不可恢复（进行中的发送不受影响，状态回写将自动跳过）。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>取消</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
              onClick={(e) => {
                e.preventDefault(); // 等删除完成后再关对话框
                doDelete();
              }}
            >
              {deleting && <Loader2 className="h-4 w-4 animate-spin" />}
              确认删除
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* 详情对话框（完整正文与错误信息） */}
      <Dialog open={detail !== null || detailLoading} onOpenChange={(o) => !o && setDetail(null)}>
        <DialogContent className="max-w-2xl">
          <DialogHeader>
            <DialogTitle>发信记录详情</DialogTitle>
            <DialogDescription>
              {detail ? `#${detail.id} · ${detail.created_at}` : "加载中…"}
            </DialogDescription>
          </DialogHeader>
          {detailLoading ? (
            <div className="space-y-2">
              <Skeleton className="h-6 w-full" />
              <Skeleton className="h-6 w-2/3" />
              <Skeleton className="h-40 w-full" />
            </div>
          ) : detail ? (
            <div className="max-h-[60vh] space-y-3 overflow-auto text-sm">
              <div className="grid grid-cols-2 gap-2 md:grid-cols-3">
                <div>
                  <span className="text-muted-foreground">状态：</span>
                  <StatusBadge status={detail.status} />
                </div>
                <div>
                  <span className="text-muted-foreground">重试次数：</span>
                  {detail.retry_count}
                </div>
                <div>
                  <span className="text-muted-foreground">发送成功时间：</span>
                  {detail.sent_at ?? "-"}
                </div>
                <div>
                  <span className="text-muted-foreground">发件人：</span>
                  {detail.sender_name || "-"}
                </div>
                <div className="col-span-2">
                  <span className="text-muted-foreground">收件人：</span>
                  {detail.recipient_email}
                </div>
              </div>
              <div>
                <span className="text-muted-foreground">主题：</span>
                {detail.subject || "（无主题）"}
              </div>
              <div>
                <span className="text-muted-foreground">正文：</span>
                <pre className="mt-1 max-h-60 overflow-auto whitespace-pre-wrap rounded-md bg-muted p-3 font-mono text-xs">
                  {detail.body || "（空）"}
                </pre>
              </div>
              {detail.error_msg && (
                <div>
                  <span className="text-muted-foreground">最近错误：</span>
                  <pre className="mt-1 whitespace-pre-wrap rounded-md bg-red-50 p-3 font-mono text-xs text-red-700">
                    {detail.error_msg}
                  </pre>
                </div>
              )}
            </div>
          ) : null}
        </DialogContent>
      </Dialog>
    </div>
  );
}
