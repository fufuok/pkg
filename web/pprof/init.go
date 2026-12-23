package pprof

import (
	"net/http"
	_ "net/http/pprof" // #nosec G108
	"strings"

	"github.com/fufuok/pkg/config"
	"github.com/fufuok/pkg/graceful"
	"github.com/fufuok/pkg/logger"
)

// Run 开启统计和性能工具, 阻塞至监听关闭; 未配置地址时立即返回.
// 监听经 graceful.Listen 获取, 启用时跨重启保持端口打开; 监听或服务失败记录 Error, 不影响主程序.
func Run() {
	addr := strings.TrimSpace(config.Config().WebConf.PProfAddr)
	if addr == "" {
		return
	}
	ln, err := graceful.Listen("tcp", addr)
	if err != nil {
		logger.Error().Err(err).Str("addr", addr).Msg("Failed to start pprof server")
		return
	}
	if err := http.Serve(ln, nil); err != nil { // #nosec G114
		logger.Error().Err(err).Str("addr", addr).Msg("Pprof server stopped")
	}
}
