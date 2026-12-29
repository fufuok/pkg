package listener

import (
	"github.com/fufuok/pkg/config"
	"github.com/fufuok/pkg/logger"
)

// PrepareHTTPS 返回引擎启动服务使用的配置. 证书不可用时关闭 HTTPS 并记录 Warn, 带被关闭的地址和原因, 避免端口在没有提示的情况下缺失;
// codeAddr 是代码传入的 HTTPS 地址, 非空时证书必须可用. 返回错误时引擎应退出.
func PrepareHTTPS(cfg config.WebConf, codeAddr string) (config.WebConf, error) {
	cfg, closed, problem, err := config.ResolveWebHTTPS(cfg, codeAddr != "")
	if err == nil && problem != "" {
		logger.Warn().Str("addr", closed).Str("service", cfg.Name).Str("reason", problem).
			Msg("HTTPS disabled, certificate unavailable")
	}
	return cfg, err
}
