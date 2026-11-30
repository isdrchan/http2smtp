// Package version 提供服务版本号定义。
//
// 默认值为源码内置版本；构建时可通过 ldflags 覆盖，实现同一份代码产出不同版本号：
//
//	go build -ldflags "-X http2smtp/internal/version.Version=0.2" ./cmd/server
package version

// Version 服务版本号（运行日志中体现，用于排查问题时定位发布批次）
var Version = "0.1"
