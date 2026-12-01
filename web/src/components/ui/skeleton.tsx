import { cn } from "@/lib/utils";

// 骨架屏组件（shadcn/ui）：数据加载中的占位
function Skeleton({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  return <div className={cn("animate-pulse rounded-md bg-muted", className)} {...props} />;
}

export { Skeleton };
