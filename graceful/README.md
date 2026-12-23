# 重启与端口保持: 技术实现

本文说明 pkg 如何在升级和重启时不丢失已接收的请求, 供 pkg 维护者和接入应用的开发者阅读. 只想接入时看「应用接入」和「运维」两节, 可运行示例见 [examples/pkgapp](../examples/pkgapp/README.md).

## 解决什么问题

重启丢数据有两个独立的原因, 分别处理:

| 原因 | 处理 | 由谁实现 |
| --- | --- | --- |
| 旧进程直接退出, 在途请求和内存队列丢失 | 退出前有界执行各模块 `Stop` | pkg 提供机制, 应用在 `Stop` 中排空自己的数据 |
| 旧进程退出到新进程监听之间端口关闭, 新请求被拒绝, UDP 报文被丢弃 | 守护进程保管监听 socket, 端口始终打开 | pkg |

不做的事:

- **不迁移已建立的连接.** TLS 状态和用户态读写缓冲无法跨进程交接, 旧连接在排空后关闭, 客户端重新连接.
- **不同时运行新旧进程.** 两个进程会同时写同一日志文件, 争用文件锁并重复执行定时任务.
- **不保证新版本可用.** 新版本启动失败时服务中断, 与普通重启相同.

## 工作原理

监听 socket 是内核对象, 只要还有一个进程持有它的 fd, 端口就不会关闭. 以 `-d` 启动时, xdaemon 守护进程的生命周期长于 worker, 由它持有 fd 副本即可.

```mermaid
sequenceDiagram
    participant C as 客户端
    participant K as 内核监听socket
    participant A as 旧worker
    participant D as 守护进程
    participant B as 新worker
    A->>K: 创建监听
    A->>D: 交付fd副本
    A->>D: 声明启动完成
    Note over A: 触发重启
    A->>K: 停止接入
    C->>K: 新连接和UDP报文排队
    A->>A: 排空在途请求和队列
    A->>D: 进程退出
    D->>B: 启动
    B->>D: 索取保管的监听
    D->>B: 返回同一批fd
    B->>K: 继续接收排队的数据
    B->>D: 声明启动完成
```

从停止接入到新 worker 开始接收是**停顿期**, 时长等于排空加启动. 期间:

- TCP 新连接由内核完成握手, 在 accept 队列等待, 客户端只感到延迟. 队列长度受 `net.core.somaxconn` 限制.
- UDP 报文留在 socket 接收缓冲, 写满后丢弃. 容量估算见「UDP 容量」.

## 组成

| 位置 | 职责 |
| --- | --- |
| [graceful](graceful.go) | worker 侧公共 API: 取回, 创建, 交付和释放监听 |
| [internal/holder](../internal/holder/holder_linux.go) | 控制通道协议, 守护进程侧的保管者. 只依赖标准库 |
| [xdaemon](../xdaemon/keeper_linux.go) | 为每个 worker 建立控制通道, worker 退出后决定监听去留 |
| [master](../master/restart.go) | 重启动作: 取消远端拉取, 有界执行 `Stop`, 退出 |
| [web/internal/listener](../web/internal/listener/registry.go) | Gin/Fiber 共用的停机登记表 |

只有 Linux 且以 `-d` 运行时保管监听. 其他情况下 `graceful` 的函数等同 `net` 包的普通监听, 应用代码不需要区分.

## 重启流程

触发来源有四个: 主程序文件变化 (watcher 检测), 配置要求的重启, SIGHUP, worker 异常退出. 前三个会先排空; 异常退出无法排空, 但端口仍然保持.

动作由环境变量 `PKG_BINARY_CHANGE_ACTION` 决定, 启动时读取一次:

| 值 | 排空 | 端口保持 |
| --- | --- | --- |
| `restart` (默认) | 是, 最多 25 秒 | 否 |
| `graceful` | 是, 最多 25 秒 | 是 |
| `sigterm` | 是, 不设上限 | 否 |
| `ignore` | 不重启, 只告警 | 否 |

由 watcher 触发或配置要求的重启, 步骤如下:

1. 安装软件包期间检测到主程序变化时推迟, 等安装结束再处理. 否则 dpkg 可能停在半配置状态.
2. 取消远端配置拉取, 避免停机期间改写配置文件.
3. 按注册的逆序执行各模块 `Stop`. 单个模块返回错误只记录日志, 其余模块继续停止.
4. 全部完成或到达 25 秒后, 以退出码 0 退出. 守护进程随即启动新 worker.

SIGHUP 和 SIGTERM 走信号退出路径, 同样执行 `Stop`, 但没有 25 秒上限, 由 systemd 的 `TimeoutStopSec` 约束.

### 启动成功的判定

worker 退出时, 守护进程需要知道保管的监听该留还是该放. 规则是: 声明过启动成功就全部保留, 否则全部释放. 声明有两个时机:

- **`Settle`**: `Start` 之后在后台执行. 至少观察 3 秒, 并等上一个 worker 的监听全部取回, 最长 10 秒. 观察期是必要的, 因为应用常在 `Start` 之后异步监听, 过早声明会把紧接着的启动失败当成正常退出. 到期后关闭没有取回的监听.
- **`Handover`**: `master.Stop` 开始时执行, 立即生效. 能执行到 `Stop` 说明启动已成功, 所以启动后很快又重启时端口仍然保持. 此时尚未取回的监听也会保留, 之后才到期的 `Settle` 不再关闭它们.

守护进程在 worker 连续 4 次运行不足 10 秒后退出, 保管的监听随之关闭. 声明过启动成功, 退出码为 0 且运行满 1 秒的重启不计入.

### Web 停机顺序

`engine.Shutdown(ctx)` 对 Gin 和 Fiber 行为一致:

1. 关闭本进程的监听, 不再接入. 启用端口保持时, 新连接从此在内核排队.
2. 等待 100 毫秒. 期间写出的响应都带 `Connection: close`, 包括停机前就已进入的请求, 让客户端用完即关.
3. 关闭空闲连接, 等在途请求完成.
4. `ctx` 到期时返回错误, 未完成的请求不会被主动中断, 随进程退出而断开.

第 2 步是必要的: `net/http` 和 `fasthttp` 开始停机时都会立即关闭空闲连接, `net/http` 还会丢弃刚接入连接的首个请求. 正要在这些连接上发请求的客户端会收到 EOF, 而非幂等请求不会自动重试.

## 控制通道协议

守护进程为每个 worker 创建一对 `SOCK_SEQPACKET` unix socket, worker 端固定为 fd 3, 编号写入环境变量 `PKG_LISTENER_HOLDER_V1_FD`. fd 通过 `SCM_RIGHTS` 传递, 报文体为 JSON. 请求只由 worker 发起, 守护进程逐条应答.

| 请求 | 含义 |
| --- | --- |
| `claim` | 索取全部保管中的监听. 每个标识返回一条 `held`, 最后返回 `ok` |
| `hold` | 交付一个标识的整组 fd, 替换同名的旧副本 |
| `drop` | 释放一个标识 |
| `trim` | 释放本 worker 未交付过的全部监听 |
| `commit` | 声明启动成功, 之后退出时保管的监听全部保留 |

约束:

- 标识是 `network:addr` 文本, 例如 `tcp::8080`. 只保管固定端口的 TCP 和 UDP, 端口 0 和 unix socket 不保管.
- 单个标识最多 253 个 fd, 这是内核单条报文的上限. 超过时记录 Warn, 该组不保管.
- worker 在包初始化时接管通道并清除环境变量, 安装命令等子进程不会继承. 通道创建者必须是父进程, 用 `SO_PEERCRED` 校验, 避免孙进程误用.
- **协议只增不改.** 守护进程不随应用升级替换, 新 worker 会长期面对旧守护进程. 不兼容的变更必须换用新的环境变量名.

实现时的一个陷阱: fd 必须在 `RawConn.Control` 内用 `F_DUPFD_CLOEXEC` 复制. 对 `net` 包 `File()` 的结果调用 `Fd()` 会清除共享的 `O_NONBLOCK`, 使正在使用的监听变成阻塞模式.

## 异常处理

| 情况 | 结果 |
| --- | --- |
| 新 worker 在声明启动成功之前退出 | 守护进程释放全部监听, 下次启动等同普通重启. 否则, 新版本如果改用其他方式绑定同一端口, 每次启动都会失败 |
| 新版本不再使用某端口 | 启动后最多 10 秒由 `Settle` 关闭, 期间该端口的连接排队 |
| 新版本改了地址写法, 如 `:80` 改为 `0.0.0.0:80` | 绑定冲突时释放未取回的旧监听并重试一次 |
| UDP 组的 socket 数变多 | 先对取回的 socket 执行 `control`, 再补建. 因此可以从 1 个没有 `SO_REUSEPORT` 的 socket 直接扩容, 排队的报文不丢失 |
| UDP 组的 socket 数变少 | 仍取回旧的整组, 全部返回给应用. 应用必须读取每一个, 因为内核会继续向它们分配报文 |
| 控制通道出错或 2 秒无应答 | 记录 Error 并不再使用, 当前监听不受影响, 只是下次重启有端口空窗 |
| 停用 `graceful` 后重启 | `Setup` 让守护进程释放旧监听, 再按普通方式绑定 |
| 守护进程被替换或终止 | 保管的监听一起关闭, 等同普通重启 |
| 某个端口没有改用本包 | 只有该端口存在空窗, 不影响其他端口 |

## 应用接入

1. **Web 模块**: 引擎和 pprof 已内置端口保持. 在 `Stop` 中调用 `engine.Shutdown(ctx)`.
2. **自行监听的 TCP 端口**: `net.Listen` 换成 `graceful.Listen`, 返回值的动态类型不变.
3. **自行监听的 UDP 端口**: 换成 `graceful.ListenPacketGroup`. 组内 socket 数大于 1 时, `control` 必须设置 `SO_REUSEPORT`.
4. **接受自定义监听函数的第三方引擎**: 传入 `graceful.Listen`.
5. **内存队列**: 在 `Stop` 中按"停止接入, 等生产者退出, 关闭队列, 限时等消费者处理完"的顺序排空.

```go
func (m *M) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return engine.Shutdown(ctx)
}
```

需要注意:

- 入口模块最后注册, 这样最先停止, 排空期间它依赖的模块仍然可用.
- 每个 `Stop` 都要自己设上限, 全部合计小于 25 秒.
- 关闭监听后, `Serve` 类函数会返回错误. 停机时必须忽略它, 不能走到 `log.Fatal`, 否则排空中途进程就退出了.
- 运行期永久停用一个端口时, 关闭监听后还要调用 `graceful.Release`. 否则端口仍处于打开状态, 新连接会一直排队. 关闭后重新监听同一地址不需要调用.
- 不使用 `master` 的程序须自行调用 `Setup` (创建监听之前), `go Settle()` (启动完成之后) 和 `Handover` (计划内退出时, 停止业务之前).

### UDP 容量

停顿期内的报文全部放在接收缓冲. 可承受的停顿时长约为:

```text
socket 数 × 每 socket 可存报文数 ÷ 每秒报文数
```

内核按 skb 占用计费, 不是按报文长度, 而 skb 占用由网卡驱动决定. 在 vmxnet3 网卡上实测, 申请 8 MiB 时, 每个 socket 存 7711 个报文, 500 和 1400 字节相同, 即每个报文约占 2.2 KiB. 其他缓冲按比例换算:

| 申请的缓冲 | 每 socket 可存报文数 |
| --- | --- |
| 212992 (常见默认上限) | 约 195 |
| 8 MiB | 7711 (实测) |
| 32 MiB | 约 30800 |

例如 16 个 socket, 每秒 7 万个报文: 按公式, 默认上限只够约 45 毫秒, 8 MiB 约 1.8 秒, 32 MiB 约 7 秒. 实际更低, 因为 `SO_REUSEPORT` 按四元组分配, 各 socket 不均匀, 建议按公式结果的一半使用. 不要用 loopback 测容量: 500 字节报文在 loopback 上能存 13107 个, 明显偏高.

申请值受 `net.core.rmem_max` 限制, 超出部分静默截断; 所有 UDP socket 的总占用还受 `net.ipv4.udp_mem` 限制.

## 运维

首次启用, 每个节点执行一次:

1. 在 `env/<bin>.env` 写入 `PKG_BINARY_CHANGE_ACTION=graceful`.
2. 发布新版本. 这一次由旧版本程序执行重启, 仍按旧行为处理.
3. `systemctl restart`. 按配置升级只替换 worker, 旧的守护进程不会保管监听.
4. 确认 worker 日志出现 `Listener holding enabled`.

systemd 单元要求 `Type=forking`, 以 `-d` 启动, `TimeoutStopSec` 大于应用的排空时间, 建议 35 秒.

| 日志 | 位置 | 含义 |
| --- | --- | --- |
| `Listener holding enabled` | worker | 已启用, `inherited` 是本次取回的监听 |
| `Listener holding unavailable, ports will be closed during restart` | worker | 没有可用的守护进程, 等同 `restart` |
| `Unused inherited listener closed` | worker | 新版本没有使用该监听 |
| `Failed to stop module` | worker | 模块排空失败或超时 |
| `Stop timed out before restart` | worker | 25 秒内没有完成全部 `Stop` |
| `keep N listeners open for the next worker` | daemon.log | 正常交接 |
| `release N held listeners: worker exited before startup completed` | daemon.log | 新 worker 启动失败 |

停用时把动作改为 `restart`, 不要删除该行: 守护进程的环境中可能仍保留旧值. `env/<bin>.env` 会覆盖 systemd 单元的 `Environment=`, 临时改动作也要改这个文件.

手动重启 worker 时, SIGHUP 只能发给 worker. 不要用 `killall -HUP`: 守护进程收到 SIGHUP 会直接退出, 端口关闭, 直到 systemd 重新拉起服务.

```bash
kill -HUP $(pgrep -P $(systemctl show -p MainPID --value <服务名>))
```

`systemctl restart` 会同时替换守护进程, 仍有端口空窗. 需要这种场景也保持端口时, 应使用 systemd 的 socket 单元, 本包目前不支持.

## 验证结果

客户端与服务端同机, POST 请求不自动重试.

真实 deb 包和 systemd 服务, 在 Ubuntu 20.04 真机 (内核 5.4, 4 核) 上的结果. 同一脚本在 WSL2 (内核 6.18) 上结论相同:

| 场景 | 请求数 | 失败 | UDP 发送与接收 |
| --- | --- | --- | --- |
| `dpkg -i` 升级, 由文件监视触发重启 | 98421 | 0 | 209994, 相等 |
| 连续 8 次 SIGHUP, 间隔 1.5 秒 | 33671 | 0 | 79987, 相等 |
| 新配置停用 UDP 端口, 2 秒后再次重启 | 21316 | 0 | - |
| 从已发布的旧版 pkg 升级, 旧守护进程不支持保管 | - | - | 正常启动, 等同 `restart` |
| 回滚到旧版 pkg | - | - | 首次启动因端口被保管而失败, 随后自动恢复, 约 0.3 秒 |

最大时延 249 毫秒. 以下是 WSL2 (16 核) 上直接替换二进制或发送 SIGHUP 的结果:

| 场景 | 重启次数 | 请求数 | 失败 |
| --- | --- | --- | --- |
| Gin 和 Fiber, 请求间隔不超过 40 毫秒 | 13 | 926176 | 0 |
| Gin, 200 个连接, 请求间隔 0 到 1 秒 | 3 | 16873 | 1 (EOF) |
| 对照: `restart`, 不保持端口 | 1 | 219791 | 744 |

同时以每秒 2000 或 5000 包发送 UDP, 启用端口保持的场景接收总数与发送总数逐一相等; 对照丢失 178 个.

那 1 次失败是 HTTP/1.1 keep-alive 的固有竞态: 服务端关闭空闲连接的同时, 客户端正好在该连接上发出请求. 重要的非幂等接口应使用幂等键并允许重试.

尚未验证: 真实业务负载下的停顿时长, 以及由远端配置触发的 deb 下载安装与端口保持的组合.

## 为什么不采用新旧进程重叠

早期实现先启动新 worker, 就绪后再停止旧 worker, 目标是零停顿, 并在新版本启动失败时保留旧进程. 实测后放弃:

- 有端口没有接入时, 新进程绑定失败. 若应用因此退出, 失败保活失效; 若只记录日志, 升级显示成功, 但该端口一直不可用.
- 新旧进程同时写一个滚动日志文件会丢日志.
- 使用排他文件锁的应用, 新进程无法启动.
- 重叠期间内存翻倍, 定时任务重复执行.

当前方案用数秒以内的排队换取更少的约束: 应用不需要为双进程做任何处理, 漏接的端口也只影响自己.
