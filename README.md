# pkg

敏捷开发软件包

最低 Go 版本: 1.27

## 生产契约

以下语义已在生产主模块和启动链上冻结, 不能顺手改算法或输出:

- `xcrypto.Encrypt` / `Decrypt` / `GetenvDecrypt`: AES-CBC + MD5 派生密钥 + base58, 默认 IV 为 `key[:blockSize]`
- `xcrypto.Seal` / `Open` / `SealString` / `OpenString`: 新的通用 AEAD, AES-GCM, 随机 12 字节 nonce, 与 Encrypt 独立
- `utils.ToLower` / `ToUpper` / `Trim*` / `EqualFoldBytes`: ASCII 语义, 不是 Unicode
- `xhash.HashString64` / `Sum32`: 稳定 FNV, 不是 per-process `maphash`
- `utils.FastIntn` / `FastRand` / `Rand`: runtime fastrand + `math/rand` v1, 不是密码学随机

细节见本地 `docs/features/merge-utils-go126-plan.md`. `docs/` 仅作本地技术留底, 不纳入 pkg 提交.

## 时间与时区

应用在 common/master 受控启动初始化成功后默认固定 UTC+8, 不依赖宿主时区或 `TZ`; 可提前设置 `config.DefaultTimeLocation` 选择其他时区. 仅导入 pkg 不会改写全局时区, 不支持运行期切换.

完整用法、纽约极简示例及启动安全边界见 [时区配置与美国时区示例](examples/timezone/README.md).

## 部署

```shell
.
├── bin
│   └── ffapp
├── env
│   └── ffapp.env
├── etc
│   └── ffapp.json
└── log
    ├── daemon.log
    └── ffapp.log
```

### 重启与端口保持

主程序二进制变化 (如 deb 按配置升级后) 的处理由 `env/<bin>.env` 中的 `PKG_BINARY_CHANGE_ACTION` 决定:

- `restart` (默认): 先在 25 秒内执行各模块 `Stop` 排空, 再退出由守护进程重拉. 新旧进程之间有端口空窗.
- `graceful`: 重启过程同 `restart`, 但监听 socket 由 `-d` 守护进程保管, 端口始终打开: 停顿 (排空加启动) 期间新连接排队, UDP 报文留在接收缓冲, 由新进程继续处理. 配置要求的重启, SIGHUP 和 worker 崩溃后的重拉同样生效. 仅支持 Linux; 无 `-d`, Debug 或旧守护进程时等同 `restart`.
- `ignore` / `sigterm`: 只告警 / 向自身发 SIGTERM.

使用 `graceful` 的应用需要:

- 在 Web 模块 `Stop` 中调用 `engine.Shutdown(ctx)`, 等在途请求完成;
- 自行监听的端口改用 `graceful.Listen` / `graceful.ListenPacketGroup` (Gin/Fiber 引擎与 pprof 已内置). 没有改的端口只是仍有空窗, 不影响其他端口;
- 控制 `Stop` 耗时: 它决定请求的排队时间, 以及 UDP 接收缓冲需要容纳的流量;
- UDP 端口按 "包速 × 停顿时长" 核对 `net.core.rmem_max`, 默认值通常只够几十毫秒;
- 每个节点 `systemctl restart` 一次换上新版守护进程 (按配置升级不会替换守护进程), 确认 worker 日志出现 `Listener holding enabled`;
- 手动重启时只向 worker 发送 SIGHUP, 不要用 `killall -HUP`: 守护进程收到后会直接退出.

模块 `Stop` 返回错误时只记录 `Failed to stop module`, 其余模块继续停止.

已建立的连接不迁移. `systemctl restart` 会替换守护进程, 仍有空窗. 停用时把动作显式改写为 `restart`, 不要删行: 守护进程环境中可能仍有旧值.

实现原理, 异常处理, 容量估算和验证结果见 [graceful/README.md](graceful/README.md), 接入示例见 [examples/pkgapp](examples/pkgapp/README.md#重启与优雅停机).

## Web 空闲连接

Gin/Fiber 的 `engine.Run` 和 `RunGroups` 为 HTTP/HTTPS 设置 `IdleTimeout: 120 * time.Second`. 相比原来的无限空闲等待, 已完成请求的 keep-alive 连接连续空闲 120 秒后会被回收; 客户端下次访问需要重新建连, HTTPS 可能重新握手. Gin 默认 HTTPS 的 HTTP/2 同样继承此空闲期限.

该期限不限制正在处理的请求、上传、下载或 SSE, 也不管理 WebSocket/hijack 接管后的连接. 它不替代读头、TLS 握手或业务处理超时. 前置代理到本服务的连接池空闲期限建议短于 120 秒并留余量, 减少复用临界关闭连接的竞态. 120 秒是 pkg 在资源回收与连接复用之间的默认取舍, 并非 HTTP 标准规定值.

## HTTPS 证书不可用时的行为

Gin 与 Fiber 相同, `Run` 和 `RunGroups` 的每个服务在启动时按最终使用的证书各自判断:

| 情况 | 结果 |
|---|---|
| 配置了 HTTPS 地址, 但证书或私钥没有配置完整, 文件不存在, 是目录, 或所在目录无权限进入 | 只关闭该服务的 HTTPS, 其他监听正常; 记录 Warn `HTTPS disabled, certificate unavailable`, 带服务名, 被关闭的地址和原因 |
| 同上, 且该服务没有 HTTP 地址, 或 HTTPS 地址由代码传入 | 启动失败, 进程退出 |
| 文件存在但无法读取, 内容损坏, 或私钥不匹配 | 启动失败, 进程退出 |
| 没有配置 HTTPS 地址 | 纯 HTTP 服务, 不告警 |

HTTPS 地址是 `server_https_addr`, 或代码传入 `Run`/`RunGroups` 的 `ServerHttpsAddr`. 主服务设置了 `WEB_CERT_FILE` 或 `WEB_KEY_FILE` 时有默认地址; 分组没有默认地址. 代码只传入证书而没有 HTTPS 地址时, 不启用 HTTPS. 复制已解析的配置 (如 `config.Config().WebConf`) 再传入时, 其中的地址和证书一并带入, 包括因证书不可用而关闭的 HTTPS 地址; 只需调整个别项时, 请只传入这些字段.

证书和私钥各自按以下顺序取第一个: 代码传入的 `CertFile`/`KeyFile`; 分组的 `cert_file_env`/`key_file_env` (代码传入的 `CertFileEnv`/`KeyFileEnv` 优先); 主证书 `WEB_CERT_FILE`/`WEB_KEY_FILE`. 分组指定了任意一个变量名, 就不再使用主证书, 即使独立证书不完整或不可用. `Run` 不使用变量名.

## 示例

见: [应用规范范本](examples/pkgapp/README.md) 和 [多服务示例](examples/multiserver/main.go).

Fiber 的请求体上限、代理 IP 验证、超时日志及 HTTPS 行为见 [Fiber 封装说明](web/fiber/README.md).

Gin/Fiber 的 GET 与只读 POST 响应缓存、选型依据和迁移方式见 [HTTP 缓存说明](web/README.md).

当前缓存调整包含已发布 Gin 接口的破坏性变更, 升级前须按迁移章节修改调用与 gzip 顺序; v1.4.0 仍属于同一主版本, 不能据此承诺接口兼容.

旧 MS 拼串与新 HMAC 签名的输入约束和迁移方式见 [微服务签名说明](xsign/README.md).

原生 SQL 按需使用 [sqldb 事务与结果集助手](sqldb/README.md), 可运行 [SQLite 内存数据库示例](examples/sqldb/README.md).

## 敏感信息加密

见: [tools/README.md](tools/README.md)







*ff*
