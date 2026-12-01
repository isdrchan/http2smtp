import { Toaster as Sonner } from "sonner";

// Toast 通知容器（sonner）：统一操作结果提示（成功/失败）
const Toaster = () => {
  return <Sonner position="top-center" richColors closeButton />;
};

export { Toaster };
