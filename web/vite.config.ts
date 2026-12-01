import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import { fileURLToPath, URL } from "node:url";

// Vite 构建配置：产物输出到 ../internal/web/dist，由 Go go:embed 内嵌进单一二进制
export default defineConfig({
  plugins: [react()],
  resolve: {
    // "@" 路径别名，对齐 shadcn/ui 组件的导入约定
    alias: {
      "@": fileURLToPath(new URL("./src", import.meta.url)),
    },
  },
  build: {
    outDir: "../internal/web/dist",
    emptyOutDir: true, // 构建前清空产物目录，避免残留旧 hash 文件
  },
  server: {
    // 前端开发模式代理到本地 Go 服务（默认 8080 端口），前后端联调
    proxy: {
      "/api": "http://127.0.0.1:8080",
      "/healthz": "http://127.0.0.1:8080",
    },
  },
});
