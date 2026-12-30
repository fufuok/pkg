package engine

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/compress"
	"github.com/valyala/fasthttp"

	"github.com/fufuok/pkg/config"
	"github.com/fufuok/pkg/graceful"
	"github.com/fufuok/pkg/json"
	"github.com/fufuok/pkg/logger"
	"github.com/fufuok/pkg/logger/sampler"
	"github.com/fufuok/pkg/web/fiber/middleware"
	"github.com/fufuok/pkg/web/fiber/response"
	"github.com/fufuok/pkg/web/fiber/tproxy"
	"github.com/fufuok/pkg/web/internal/listener"
)

// servers 登记本包已启动的应用与监听, 供 Shutdown 关闭.
var servers listener.Registry

type App func(app *fiber.App) *fiber.App

// ServerGroup 描述同一进程内一组独立 fiber.App 的监听配置和路由注册函数.
// 适用于一个应用按业务域拆分端口, 避免多个端口共享同一套路由表.
type ServerGroup struct {
	Name    string
	WebConf config.WebConf
	Setup   App
}

// Run 启用 Web 服务. 可选传入 webConf, 传入时优先使用, 便于同一应用按不同配置启动并监听不同端口.
func Run(setup App, webConf ...config.WebConf) {
	cfg := config.Config().WebConf
	codeHTTPSAddr := ""
	if len(webConf) > 0 {
		cfg = config.NormalizeWebConf(cfg, webConf[0])
		codeHTTPSAddr = webConf[0].ServerHttpsAddr
	}

	if cfg.Name == "" {
		cfg.Name = config.AppName
	}
	if err := initMiddlewareCache(cfg); err != nil {
		log.Fatalln("Failed to initialize whitelist/blacklist config:", err, "\nbye.")
	}
	cfg, err := listener.PrepareHTTPS(cfg, codeHTTPSAddr)
	if err != nil {
		log.Fatalln("Failed to start HTTP/HTTPS Server ["+cfg.Name+"]:", err, "\nbye.")
	}
	runOne(setup, cfg)
}

// RunGroups 启用多组 Web 服务. 每组使用独立 fiber.App 和独立路由表,
// 但复用 config.WebConf 的通用默认项, 适合 API/admin/callback 等业务端口隔离.
func RunGroups(groups ...ServerGroup) {
	base := config.Config().WebConf
	if len(groups) == 0 {
		log.Fatalln("Failed to start HTTP/HTTPS Server groups: groups cannot be empty\nbye.")
	}
	if err := initMiddlewareCache(base); err != nil {
		log.Fatalln("Failed to initialize whitelist/blacklist config:", err, "\nbye.")
	}

	var wg sync.WaitGroup
	for _, group := range groups {
		if group.Setup == nil {
			log.Fatalln("Failed to start HTTP/HTTPS Server: setup cannot be nil\nbye.")
		}
		groupConf := group.WebConf
		if configured, ok := base.Groups[group.Name]; ok {
			groupConf = config.NormalizeWebConf(configured, group.WebConf)
		}
		cfg := config.NormalizeWebGroupConf(base, group.Name, groupConf)
		if cfg.Name == "" {
			cfg.Name = config.AppName
		}
		wg.Go(func() {
			cfg, err := listener.PrepareHTTPS(cfg, group.WebConf.ServerHttpsAddr)
			if err != nil {
				log.Fatalln("Failed to start HTTP/HTTPS Server ["+cfg.Name+"]:", err, "\nbye.")
			}
			runOne(group.Setup, cfg)
		})
	}
	// 错误在对应任务中直接退出, 不等待其他长驻监听; 正常情况下持续等待服务.
	wg.Wait()
}

// newApp 按既定顺序构建并配置 fiber.App: 先注册恢复/压缩中间件, 再注册业务路由.
// cfg 由配置加载或归一化入口补齐默认值, 本函数只映射已处理的配置.
// 恢复/压缩中间件必须先于业务路由注册: Fiber 按注册顺序构建处理链, 路由处理器通常不调用 c.Next(),
// 之后再 Use 的中间件不会包裹已注册路由, 否则业务路由 panic 不会被恢复为 500.
func newApp(setup App, cfg config.WebConf) *fiber.App {
	app := fiber.New(fiber.Config{
		AppName:            cfg.Name,
		IdleTimeout:        120 * time.Second, // 回收请求之间的空闲连接, 不限制在途请求
		BodyLimit:          cfg.BodyLimit,
		DisableKeepalive:   cfg.DisableKeepalive,
		ReduceMemoryUsage:  !cfg.DisableReduceMemoryUsage,
		ProxyHeader:        cfg.ProxyHeader,
		TrustProxy:         cfg.EnableTrustedProxyCheck,
		EnableIPValidation: cfg.EnableIPValidation,
		TrustProxyConfig: fiber.TrustProxyConfig{
			Proxies: cfg.TrustedProxies,
		},
		JSONEncoder:   json.Marshal,
		JSONDecoder:   json.Unmarshal,
		StrictRouting: true,
		ErrorHandler:  errorHandler,
	})

	app.Use(
		middleware.RecoverLogger(),
		compress.New(),
	)

	return setup(app)
}

// runOne 构建服务并等待全部监听; 任一监听错误直接退出整个进程. 全部监听经 Shutdown 停止后返回.
func runOne(setup App, cfg config.WebConf) {
	app := newApp(setup, cfg)
	// 停机期间的响应带 Connection: close. fasthttp 默认不带, 响应后直接关闭 keep-alive 连接,
	// 客户端会在已关闭的连接上发出下一请求而收到 RST (非幂等请求不会自动重试). 与 Gin 引擎的停机行为一致.
	// 包装处理器覆盖调用 Shutdown 前的宽限期, CloseOnShutdown 覆盖其后完成的在途请求.
	// fasthttp.Server 在 fiber.New 时创建且之后不再替换, 此处设置在 Serve 之前生效.
	server := app.Server()
	server.CloseOnShutdown = true
	handler := server.Handler
	server.Handler = func(ctx *fasthttp.RequestCtx) {
		handler(ctx)
		if servers.Draining() {
			ctx.SetConnectionClose()
		}
	}

	var wg sync.WaitGroup
	var tlsConfig *tls.Config
	for rawAddr := range strings.SplitSeq(cfg.ServerHttpsAddr, ",") {
		// trim 并跳过空地址; 未配置 HTTPS 时也不加载证书或创建监听.
		addr := strings.TrimSpace(rawAddr)
		if addr == "" {
			continue
		}
		// 同一 App 的全部监听共享握手记录, 关闭连接时才能由同一 handler 清理.
		if tlsConfig == nil {
			var err error
			tlsConfig, err = initTLSConfig(app, cfg.CertFile, cfg.KeyFile)
			if err != nil {
				log.Fatalln("Failed to start HTTPS Server ["+cfg.Name+"] on "+addr+":", err, "\nbye.")
			}
		}
		wg.Go(func() { serveOne(app, cfg, addr, tlsConfig) })
	}
	for rawAddr := range strings.SplitSeq(cfg.ServerAddr, ",") {
		// trim 并跳过空地址, 避免空串或前后空格导致监听失败
		addr := strings.TrimSpace(rawAddr)
		if addr == "" {
			continue
		}
		wg.Go(func() { serveOne(app, cfg, addr, nil) })
	}
	wg.Wait()
}

// serveOne 经 graceful.Listen 获取监听 (启用时跨重启保持端口打开) 并服务, tlsConfig 非 nil 时为 HTTPS.
// 网络沿用 Fiber 默认的 tcp4. app.Listener 忽略 ListenConfig 的 TLS 字段, 因此 HTTPS 先用 tls.NewListener 包装,
// 与 app.Listen 一样克隆 tlsConfig 并保留共享握手记录. 监听或服务错误直接退出; Shutdown 后服务返回并记录 Warn.
func serveOne(app *fiber.App, cfg config.WebConf, addr string, tlsConfig *tls.Config) {
	label := "HTTP"
	if tlsConfig != nil {
		label = "HTTPS"
	}
	logger.Warn().Str("addr", addr).Str("service", cfg.Name).Msg(label + " server started")
	ln, err := graceful.Listen(fiber.NetworkTCP4, addr)
	if err != nil {
		log.Fatalln("Failed to start "+label+" Server ["+cfg.Name+"] on "+addr+":", err, "\nbye.")
	}
	if tlsConfig != nil {
		ln = tls.NewListener(ln, tlsConfig.Clone())
	}
	if !servers.Track(app, ln, stopApp(app)) {
		// Shutdown 已执行: 本包不再启动新服务.
		_ = ln.Close()
		logger.Warn().Str("addr", addr).Str("service", cfg.Name).Msg(label + " server stopped")
		return
	}
	if err := app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}); err != nil {
		log.Fatalln("Failed to start "+label+" Server ["+cfg.Name+"] on "+addr+":", err, "\nbye.")
	}
	// fasthttp 在监听关闭后返回 nil.
	logger.Warn().Str("addr", addr).Str("service", cfg.Name).Msg(label + " server stopped")
}

// stopApp 返回关闭 app 的函数, 尚未开始 Serve 时视为已关闭 (监听已由登记表关闭, 之后 Serve 会立即返回).
// fasthttp 再次关闭监听返回的 net.ErrClosed 由登记表忽略.
func stopApp(app *fiber.App) listener.StopFunc {
	return func(ctx context.Context) error {
		if err := app.ShutdownWithContext(ctx); err != nil && !errors.Is(err, fiber.ErrNotRunning) {
			return err
		}
		return nil
	}
}

// Shutdown 并发优雅关闭本包启动的全部 HTTP/HTTPS 服务: 停止接入, 等待 100ms 让活跃客户端换用新连接, 再等在途请求完成; ctx 到期仍未完成时返回的错误包含 ctx.Err().
// 每次调用最迟在自己的 ctx 到期后约 50ms 返回 (宽限期内关闭完成的以真实结果为准); 返回后底层关闭可能仍在后台继续
// (如并发调用时 fasthttp 持锁排空), 未完成的在途请求不会被中断.
// 之后 Run/RunGroups 正常返回, 进程不退出; 本包不再启动新服务 (进程级停机语义). 由应用在 Pipeline.Stop 中调用; 可重复及并发调用.
func Shutdown(ctx context.Context) error {
	return servers.Shutdown(ctx)
}

// initTLSConfig 加载启动证书并为同一 App 的 HTTPS 监听建立共享握手状态.
// Listen 会克隆 TLSConfig, 但保留同一 GetCertificate 接收者; TLS 最低版本和证书验证不变.
func initTLSConfig(app *fiber.App, certFile, keyFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load HTTPS key pair (cert=%q, key=%q): %w", certFile, keyFile, err)
	}
	shared := new(fiber.TLSHandler)
	app.SetTLSHandler(shared)
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		Certificates:   []tls.Certificate{cert},
		GetCertificate: shared.GetClientInfo,
	}, nil
}

// 请求错误处理
func errorHandler(c fiber.Ctx, err error) error {
	code := fiber.StatusInternalServerError
	if e, ok := errors.AsType[*fiber.Error](err); ok {
		code = e.Code
	}
	if code != fiber.StatusBadRequest {
		sampler.Info().Err(err).
			Str("client_ip", tproxy.GetClientIP(c)).Str("method", c.Method()).Int("status_code", code).
			Msg(c.OriginalURL())
	}
	return response.APIException(c, code, "", nil)
}

func initMiddlewareCache(cfg config.WebConf) error {
	// 黑白名单中间件缓存是包级共享状态, 多组 Web 服务只初始化一次;
	// 主配置无定义时可由应用方在 Start/Runtime 中重新初始化.
	if err := middleware.UseWhitelistCache(cfg.WhitelistLRUCapacity, cfg.WhitelistLRULifetime); err != nil {
		return err
	}
	return middleware.UseBlacklistCache(cfg.BlacklistLRUCapacity, cfg.BlacklistLRULifetime)
}
