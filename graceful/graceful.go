// Package graceful 让监听端口跨进程重启保持打开, 消除重启与升级时的端口空窗.
//
// 工作方式 (Linux, 以 -d 运行且启用时): 每个经本包创建的监听都把 fd 副本交给 xdaemon 守护进程保管.
// 旧 worker 先停止接入、排空并退出, 守护进程再拉起新 worker; 期间内核 socket 一直存活, 新连接完成握手后排队,
// UDP 报文留在接收缓冲, 新 worker 取回同一批 socket 继续处理. 新旧 worker 从不并存, 应用无需处理双写与独占资源.
//
// 边界:
//   - 停顿 (排空加启动) 期间请求在排队而不是被处理; 接收缓冲或 accept 队列写满后仍会丢弃.
//   - 已建立的连接不迁移, 随旧 worker 排空后关闭.
//   - 没有经过本包的监听仍按原方式重新绑定, 只有该端口存在空窗, 不影响其他端口.
//   - systemctl restart 会替换守护进程, 保管的监听随之关闭.
//
// 其他平台、未以 -d 运行、守护进程为旧版本或未启用时, 全部函数等同普通监听.
package graceful

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	// settleMin 是启动后的观察期. 应用常在 Start 之后异步监听, 此时立即声明启动完成会让紧接着的启动失败被当成正常退出.
	settleMin = 3 * time.Second

	// settleTimeout 是 Settle 等待应用取回全部监听的期限. 二者包内测试可缩短.
	settleTimeout = 10 * time.Second

	// std 是进程级单例, 平台相关字段见 holding.
	std state
)

// state 串行化监听的取回、创建与保管.
type state struct {
	mu sync.Mutex
	holding
}

// Setup 决定本进程的监听是否交给守护进程保管. 必须在创建任何监听之前调用; master.Start 自动调用,
// 依据为 PKG_BINARY_CHANGE_ACTION=graceful. enable 为 false 时通知守护进程释放上一个 worker 留下的监听, 避免端口冲突.
func Setup(enable bool) {
	std.mu.Lock()
	defer std.mu.Unlock()
	std.setup(enable)
}

// Settle 声明启动完成: 至少观察 3 秒, 并等待上一个 worker 的监听被全部取回 (最长 10 秒), 然后关闭其余的.
// 此后本进程无论如何退出, 保管的监听都留给下一个 worker. 在此之前退出且没有调用 Handover 视为启动失败, 守护进程释放
// 全部监听, 使下一次启动不受保管中的监听影响. Handover 已先调用时不再关闭任何监听. 未启用时立即返回.
// master.Start 末尾在 goroutine 中自动调用.
func Settle() {
	for start := time.Now(); !std.settled(time.Since(start)); {
		time.Sleep(50 * time.Millisecond)
	}
	std.mu.Lock()
	defer std.mu.Unlock()
	std.commit()
}

// Handover 声明计划内退出, 须在启动成功后、关闭业务之前调用; master.Stop 自动调用. 与 Settle 不同, 它立即生效且不关闭
// 尚未取回的监听: 启动后很快又重启时, 应用可能还没来得及取回, 应原样留给下一个 worker; 此后到期的 Settle 也不再关闭它们.
// 可重复调用, 未启用时为空操作.
func Handover() {
	std.mu.Lock()
	defer std.mu.Unlock()
	std.keepAll()
}

// Listen 等同 net.Listen, 并在启用时跨重启保持端口打开: 优先取回上一个 worker 的同一监听 (network 与 addr 文本相同),
// 否则新建. 返回值的动态类型与 net.Listen 相同. 只保管固定端口的 TCP 监听, 其他网络和端口 0 直接新建.
// 关闭返回值只停止本进程接入, 端口仍由守护进程保持; 运行期永久停用端口时须再调用 Release.
func Listen(network, addr string) (net.Listener, error) {
	key := holdKey("tcp", network, addr)
	if key == "" {
		return net.Listen(network, addr)
	}
	std.mu.Lock()
	defer std.mu.Unlock()
	ln := std.takeListener(key)
	if ln == nil {
		err := std.create(key, func() (err error) {
			ln, err = net.Listen(network, addr)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	deliver(key, ln)
	return ln, nil
}

// ListenPacketGroup 返回 addr 上至少 n 个 UDP socket, 启用时跨重启保持打开. n 大于 1 时 control 必须设置 SO_REUSEPORT.
// 取回的 socket 多于 n 时全部返回, 调用方必须读取每一个: 内核仍会向它们分配报文.
// 取回的少于 n 时先对它们执行 control 再补建: 旧版本可能只用一个未设置 SO_REUSEPORT 的 socket, 不补设就无法扩容.
// 任一 socket 创建失败时关闭本次获得的全部 socket 并返回错误. 动态类型为 *net.UDPConn; 关闭语义同 Listen.
func ListenPacketGroup(network, addr string, n int, control func(network, address string, c syscall.RawConn) error) ([]net.PacketConn, error) {
	if n < 1 {
		return nil, fmt.Errorf("listen packet group %s %s: invalid size %d", network, addr, n)
	}
	lc := net.ListenConfig{Control: control}
	var conns []net.PacketConn
	fill := func() error {
		for len(conns) < n {
			pc, err := lc.ListenPacket(context.Background(), network, addr)
			if err != nil {
				return err
			}
			conns = append(conns, pc)
		}
		return nil
	}
	key := holdKey("udp", network, addr)
	std.mu.Lock()
	defer std.mu.Unlock()
	if key != "" {
		conns = std.takePackets(key)
	}
	var err error
	switch {
	case len(conns) == 0 && key != "":
		err = std.create(key, fill)
	case len(conns) > 0 && len(conns) < n && control != nil:
		if err = controlEach(conns, control); err == nil {
			err = fill()
		}
	default:
		err = fill()
	}
	if err != nil {
		for _, c := range conns {
			_ = c.Close()
		}
		return nil, fmt.Errorf("listen packet group %s %s: %w", network, addr, err)
	}
	if key != "" {
		deliver(key, conns...)
	}
	return conns, nil
}

// Release 让守护进程关闭 network/addr 的副本, 用于运行期永久停用端口; 参数须与创建时一致. 未保管时为空操作.
// 同一地址关闭后重新 Listen 不需要调用.
func Release(network, addr string) {
	std.mu.Lock()
	defer std.mu.Unlock()
	for _, family := range []string{"tcp", "udp"} {
		if key := holdKey(family, network, addr); key != "" {
			std.drop(key)
		}
	}
}

// controlEach 对已绑定的 UDP socket 执行 control, network 取值与 net.ListenConfig 一致 (udp4 或 udp6).
func controlEach(conns []net.PacketConn, control func(network, address string, c syscall.RawConn) error) error {
	for _, c := range conns {
		uc := c.(*net.UDPConn)
		rc, err := uc.SyscallConn()
		if err != nil {
			return err
		}
		network, addr := "udp4", uc.LocalAddr().(*net.UDPAddr)
		if addr.IP.To4() == nil {
			network = "udp6"
		}
		if err := control(network, addr.String(), rc); err != nil {
			return err
		}
	}
	return nil
}

// deliver 把监听的副本交给守护进程保管, 调用方持有 std.mu.
func deliver[T any](key string, conns ...T) {
	raw := make([]syscall.Conn, 0, len(conns))
	for _, c := range conns {
		if sc, ok := any(c).(syscall.Conn); ok {
			raw = append(raw, sc)
		}
	}
	std.hold(key, raw)
}

// create 新建监听. 先释放保管中的同一监听 (关闭后重新监听的情况); 端口被占用且仍有未取回的监听时,
// 占用者可能是地址写法已变化的旧监听, 全部释放后重试一次.
func (s *state) create(key string, listen func() error) error {
	s.drop(key)
	err := listen()
	if errors.Is(err, syscall.EADDRINUSE) && s.trim() {
		err = listen()
	}
	return err
}

// settled 报告启动 elapsed 后是否可以声明启动完成. 未启用时没有需要等待的内容.
func (s *state) settled(elapsed time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.active() || elapsed >= settleTimeout || elapsed >= settleMin && s.pending() == 0
}

// holdKey 返回监听的保管标识, 不属于 family (tcp/udp) 或端口为 0、无法解析时返回空串.
func holdKey(family, network, addr string) string {
	if !strings.HasPrefix(network, family) {
		return ""
	}
	_, service, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	if port, err := net.LookupPort(network, service); err != nil || port == 0 {
		return ""
	}
	return network + ":" + addr
}
