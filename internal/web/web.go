// Package web 内嵌前端构建产物（Vite 构建的 SPA 静态资源），实现单二进制分发、完全离线可用。
package web

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

// distFS 内嵌 web/dist 全部产物（前端构建命令：cd web && npm install && npm run build）
//
//go:embed all:dist
var distFS embed.FS

// Handler 返回 SPA 静态资源处理器：
//   - 命中真实文件 → 直接返回（协商缓存头由 net/http FileServer 处理）；
//   - 未命中（前端路由路径，如 /records）→ 回退 index.html，由前端路由接管渲染。
func Handler() http.Handler {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		panic(err) // embed 静态内容，dist 必然存在，此处不可能触发
	}
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p == "" {
			p = "index.html"
		}
		// 未命中的路径统一回退 index.html（SPA 客户端路由），保证刷新/直达子路由可用
		if _, err := fs.Stat(sub, p); err != nil {
			r.URL.Path = "/"
		}
		fileServer.ServeHTTP(w, r)
	})
}
