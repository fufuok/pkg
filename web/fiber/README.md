# Fiber 封装

当前适配 Fiber v3.6.1. `engine.Run` 和 `RunGroups` 先装配恢复/压缩中间件, 再执行应用 setup; `SetupExceptionRouter` 应最后注册.

公开 GET 与只读 POST 的响应缓存见 [HTTP 缓存说明](../README.md). 缓存为路由显式注册, 不由 engine 全局启用.

响应缓存须注册在 `WithTimeout` 外层, 推荐 `WebLogger -> 缓存 -> 唯一 WithTimeout -> 业务`; 支持单层异步超时, 不支持异步 timeout 嵌套或业务自行启动协程访问 Ctx. `WithTimeout` 在启动工作协程前用私有类型键调用 `SetLocal`, 内层缓存仅在入口识别标记后整段透传, 不命中也不存储. 全局 `WithTimeoutDefault` 位于路由缓存之前时, 路由缓存同样全部透传; 外置的原生或第三方异步 timeout 不设置该标记, 不在保护范围. 详见 [HTTP 缓存说明](../README.md).

## 启动信息与临时消息

HTTP/HTTPS 监听均设置 `DisableStartupMessage: true`, 不显示 Fiber 启动欢迎信息. pkg 的服务启动日志仍按日志配置输出.

`DisableFlashMessages` 是 v3.6 新增的重定向临时消息开关, 默认 false, 与欢迎信息无关. 它影响 `Redirect().With`、`WithInput` 和 `fiber_flash` cookie. pkg 保留上游默认行为.

## 请求体上限

`web_conf.body_limit` 只用于 Fiber, 单位为字节. 正数作为明确上限, 0、-1 和其他负数统一回退 `config.WebBodyLimit`, 默认 8MiB. 不再约定 -1 无限; Fiber v3.5/v3.6 本身都将非正数回退为4MiB, pkg 在传入上游前统一默认值.

分组配置中, `body_limit=0` 表示沿用主配置的上限, 正数覆盖主配置, 负数回退 `config.WebBodyLimit`.

默认值和边界由配置层处理: 主配置加载使用 `parseWebConfig`, 程序传入的覆盖配置使用 `NormalizeWebConf`, 分组经 `NormalizeWebGroupConf` 复用同一归一化规则. 引擎直接使用已处理的 `BodyLimit`, 不重复补默认值.

```json
{
  "web_conf": {
    "body_limit": 67108864
  }
}
```

以上允许最大64MiB请求体. 上传文件、multipart边界和普通表单字段共用该预算, 文件大小应为其他表单内容留余量; 超出限制返回413. 下载响应、`SendFile` 和代理响应不受该请求体设置限制. 大文件上传应按业务设置明确预算, 不用极大数值模拟无限.

Gin 封装当前没有使用该字段, 不因本次 Fiber 适配增加 Gin 请求体限制. Gin 的 `MaxMultipartMemory` 是 multipart 内存阈值, 超出部分可落临时文件, 不是上传总大小限制; 如需限制 Gin 请求体, 应另行使用 `http.MaxBytesReader` 等明确实现.

BodyLimit、监听地址、TLS 和代理信任配置在创建 App 时生效, 修改后需要重启相应服务.

## 代理 IP 验证

Gin/Fiber 共用 `trusted_proxies` 这一份可信代理 IP/CIDR 配置. Fiber 的两个开关职责独立:

| 配置项 | 作用 |
| --- | --- |
| `enable_trusted_proxy_check` | 检查直接连接来源是否可信, 决定是否采用代理传来的 IP、Host 和协议等信息 |
| `enable_ip_validation` | 校验代理头中的 IP, 并从多级 XFF 链中提取单个客户端 IP |

pkg 原有 Fiber 封装已经支持可信来源检查和列表, 本次补齐 IP 校验开关映射. Gin 的常规 `ClientIP()` 路径内置来源检查和代理链解析, 无需这两个独立开关; `trusted_platform` 是 Gin 优先读取的平台 IP 头, 该头须由受控入口保证可靠.

使用 X-Forwarded-For 多级代理链作为日志或名单的单一客户端标识时, 配置:

```json
{
  "web_conf": {
    "proxy_header": "X-Forwarded-For",
    "enable_trusted_proxy_check": true,
    "enable_ip_validation": true,
    "trusted_proxies": ["192.0.2.10/32"]
  }
}
```

把示例地址替换为实际代理地址或网段. `enable_ip_validation` 默认 false, 保持旧配置兼容; 开启后验证地址并从右向左跳过可信代理, 选取第一个不可信地址. 未启用时 XFF 可能返回整串, 不能直接按单IP匹配名单. 未受信来源或未启用可信代理检查时, 当前 Fiber v3 忽略代理头并使用连接来源IP.

分组沿用 WebConf 的布尔继承规则: 主配置为 true 时, 分组零值 false 表示继承, 不用于关闭主配置的选项. Gin 忽略这些 Fiber 专属开关.

## 超时与日志

`WithTimeout` 沿用新版默认503. 真实截止使用独立文本响应 `Service Unavailable`; 业务立即返回 deadline 等超时错误时仍经过应用 ErrorHandler, 可以得到 JSON. 回包不强制结束业务, Handler 应监听 `c.Context().Done()` 合作退出并保留取消错误. 非 nil 业务错误原样返回; 返回 nil 但工作协程入口 context 已截止或被上游取消时改为 `fiber.ErrServiceUnavailable`, 默认 ErrorHandler 下完成分支为 503, 不会被当作成功; 自定义 ErrorHandler 仍可改变完成分支的输出, 不保证与真正截止的独立响应相同. 显式返回的 `context.Canceled` 保留原错误, 完成分支默认可能得到 500; 需要映射为超时响应时通过 `timeoutErrors` 注册. 自定义超时错误沿错误链匹配, 构造时以 `slices.Clone` 保存参数切片快照, 随后改写原切片不影响匹配. 时长非正时完全禁用期限, 同步执行, 不设置缓存透传标记, 也不改写返回值.

WebLogger 位于 timeout 外侧时, 遇到已捕获的真实超时响应不主动记录日志, 直接返回原错误, 跳过客户端IP、方法、URL、正文及自定义日志条件, 避免与尚未结束的 worker 竞争访问 Ctx. Fiber 此时也会跳过应用 ErrorHandler; 应用如需记录, 应在 timeout 外层通过 `c.Next()` 接收错误, 只使用错误、入口耗时和请求进入时提前复制的快照, 不再读取活动 Ctx. 正常完成路径由 `cond` 决定是否记录; 没有真实截止标记的错误仍沿用原错误日志分支, 不受 `cond` 控制, Gin 的错误日志也独立于其条件函数. `c.Elapsed()` 是从服务器开始处理请求计时, 用途不同.

`WithTimeout -> WebLogger -> 业务` 仍有已复现的数据竞争: 日志器读取 LastTimeoutErrorResponse 时, 外层超时协程可能正在写标记. 这是既有问题, 当前未修复; 修复前使用 `WebLogger -> WithTimeout -> 业务`, 不能仅凭是否有 Deadline 推断协程归属. 若并发限制器要限制实际执行中的业务, 则应放在 timeout 内部.

## HTTPS 与代理路径

同一 App 的多个 HTTPS 地址共享一份证书和 TLSHandler, 关闭连接后由同一状态持有者清理握手记录. setup 只执行一次, TLS最低版本保持1.2. 最终配置实际启动 HTTPS 监听时, 证书加载失败直接退出. 常规配置解析阶段发现证书文件不存在时, 仍沿用原行为关闭 HTTPS 地址, HTTP 按原配置运行.

`tproxy.ProxyHandler` 接收管理员配置的固定可信 HTTP(S) 上游, 保留私网、IPv6和跨协议转发. 路径沿用新版 RFC3986规范化和默认安全检查, 查询串保留原编码. 编码斜杠、重复斜杠、反斜杠及 Fiber 无法确认自定义客户端保留的 `%3B`、`%40`、`%3A` 等路径可返回400, 不放宽该限制以兼容旧版.

新增 `SetLocal` 和 `StatusCode` 已用于等价场景. 其他新增能力可直接通过 `fiber.Ctx` 或 setup 收到的 `*fiber.App` 使用, pkg 不增加重复包装.

上游依据: [v3.6.1 配置说明](https://github.com/gofiber/fiber/blob/v3.6.1/docs/api/fiber.md) 和 [代理路径策略](https://github.com/gofiber/fiber/blob/v3.6.1/docs/middleware/proxy.md).

## 停机与端口保持

监听经 `graceful.Listen` 获取, 网络沿用 Fiber 默认的 `tcp4`; 以 `-d` 运行且 `PKG_BINARY_CHANGE_ACTION=graceful` 时, 重启期间端口保持打开. HTTPS 用 `tls.NewListener` 包装共享 tlsConfig 的克隆后交给 `app.Listener` (它忽略 ListenConfig 的 TLS 字段), 握手记录清理行为不变.

`engine.Shutdown(ctx)` 先关闭本包登记的监听, 等待 100ms 后对各 App 调用 `ShutdownWithContext` 等在途请求完成; ctx 到期仍未完成时返回 `ctx.Err()`, 并发或重复调用也按各自的 ctx 返回: 最迟在 ctx 到期后约 50ms 返回, 底层关闭可能仍在后台继续, 未完成的在途请求不会被中断. 等待期间空闲连接仍可发出请求. 停机期间的响应都带 `Connection: close` (包装处理器加 fasthttp `CloseOnShutdown`), 客户端不会在即将关闭的 keep-alive 连接上发出下一请求. 之后 `Run`/`RunGroups` 正常返回 (记录 `HTTP server stopped`), 进程不退出, 本包也不再启动新服务. 应用应在 Web 模块的 `Stop` 中调用它.
