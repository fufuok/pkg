// Package web 负责 HTTP 生命周期和路由装配.
package web

import (
	"context"
	"fmt"
	"time"

	"github.com/fufuok/pkg/web/gin/engine"
	"github.com/fufuok/pkg/web/gin/middleware"
	"github.com/gin-gonic/gin"

	"github.com/fufuok/pkgapp/conf"
	"github.com/fufuok/pkgapp/web/router/api"
	"github.com/fufuok/pkgapp/web/router/sys"
)

// stopTimeout 是等待在途请求的上限, 取接口最长正常耗时. 全部模块的 Stop 合计须小于 pkg 重启动作的 25 秒.
const stopTimeout = 10 * time.Second

// M 是 Web 生命周期模块.
type M struct{}

// Start 异步启动 Web.
func (m *M) Start() error {
	go initWeb()
	return nil
}

// Runtime 刷新可热更的 Web 配置.
func (m *M) Runtime() error {
	cfg := conf.Main().WebConf
	if err := middleware.UseWhitelistCache(cfg.WhitelistLRUCapacity, cfg.WhitelistLRULifetime); err != nil {
		return err
	}
	// server_addr、路由和 TLS 不在这里切换, 修改后需要重启.
	return engine.SetTrustedProxies()
}

// Stop 停止接入并等待在途请求完成. 最后注册因而最先停止, 在途请求结束前业务模块仍可用.
// 超时返回错误, pkg 记录后继续停止其余模块.
func (m *M) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	if err := engine.Shutdown(ctx); err != nil {
		return fmt.Errorf("shutdown web: %w", err)
	}
	return nil
}

// initWeb 组装路由并启动监听, Stop 后返回. 引擎已内置端口保持, 无需改用 graceful.Listen.
func initWeb() {
	setup := func(app *gin.Engine) *gin.Engine {
		// 按业务、系统、异常的既定顺序装配, 系统行为交给 pkg.
		api.SetupRouter(app)
		sys.SetupRouter(app)
		engine.SetupSYSRouter(app)
		engine.SetupExceptionRouter(app)
		return app
	}
	engine.Run(setup)
}
