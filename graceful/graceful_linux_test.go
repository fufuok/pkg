//go:build linux

package graceful

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/fufuok/pkg/assert"
	"github.com/fufuok/pkg/internal/holder"
)

// TestMain 缩短启动观察期, 需要观察期的用例自行调整.
func TestMain(m *testing.M) {
	settleMin = 0
	os.Exit(m.Run())
}

// startWorker 让 std 扮演守护进程 h 拉起的新 worker, 返回模拟进程退出的函数 (监听由调用方先关闭).
func startWorker(t *testing.T, h *holder.Holder, enable bool) (exit func()) {
	t.Helper()
	s, child, err := h.Attach()
	assert.Nil(t, err)
	fd, err := syscall.Dup(int(child.Fd()))
	assert.Nil(t, err)
	assert.Nil(t, child.Close())
	conn, err := holder.Open(fd)
	assert.Nil(t, err)
	std.holding = holding{conn: conn}
	Setup(enable)
	return func() {
		for _, fds := range std.pool {
			holder.CloseFDs(fds)
		}
		conn.Close()
		s.Close()
		std.holding = holding{}
	}
}

// freeAddr 返回一个当前空闲的本机地址.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	assert.Nil(t, err)
	defer ln.Close()
	return ln.Addr().String()
}

// refused 报告 addr 当前是否拒绝连接.
func refused(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err == nil {
		_ = c.Close()
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

// reusePort 是 UDP 组使用的 control.
func reusePort(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) { _ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, 15, 1) })
}

// TestTCPQueuedAcrossWorkers 验证旧 worker 退出到新 worker 监听之间建立的连接不被拒绝, 由新 worker 处理.
func TestTCPQueuedAcrossWorkers(t *testing.T) {
	h, addr := holder.New(t.Logf), freeAddr(t)
	exit := startWorker(t, h, true)
	ln, err := Listen("tcp", addr)
	assert.Nil(t, err)
	Settle()
	// 交付副本后监听必须仍为非阻塞: 阻塞的 accept 不会因 Close 返回.
	accepted := make(chan error, 1)
	go func() { _, err := ln.Accept(); accepted <- err }()
	time.Sleep(20 * time.Millisecond)
	assert.Nil(t, ln.Close())
	select {
	case err := <-accepted:
		assert.True(t, errors.Is(err, net.ErrClosed))
	case <-time.After(3 * time.Second):
		t.Fatal("Accept not interrupted by Close")
	}
	exit()

	c, err := net.DialTimeout("tcp", addr, time.Second)
	assert.Nil(t, err)
	defer c.Close()
	_, err = c.Write([]byte("queued"))
	assert.Nil(t, err)

	exit = startWorker(t, h, true)
	defer exit()
	ln, err = Listen("tcp", addr)
	assert.Nil(t, err)
	defer ln.Close()
	Settle()
	peer, err := ln.Accept()
	assert.Nil(t, err)
	defer peer.Close()
	buf := make([]byte, 16)
	n, err := peer.Read(buf)
	assert.Nil(t, err)
	assert.Equal(t, "queued", string(buf[:n]))
}

// TestUDPGroupAcrossWorkers 验证停顿期间的报文不丢失; 组变小时仍返回全部 socket, 变大时补建.
func TestUDPGroupAcrossWorkers(t *testing.T) {
	h, addr := holder.New(t.Logf), freeAddr(t)
	exit := startWorker(t, h, true)
	conns, err := ListenPacketGroup("udp4", addr, 4, reusePort)
	assert.Nil(t, err)
	assert.Equal(t, 4, len(conns))
	Settle()
	for _, c := range conns {
		assert.Nil(t, c.Close())
	}
	exit()

	const packets = 200
	for i := range packets {
		// 每个报文用独立源端口, 覆盖组内全部 socket.
		c, err := net.Dial("udp4", addr)
		assert.Nil(t, err)
		_, err = c.Write([]byte(strconv.Itoa(i)))
		assert.Nil(t, err)
		_ = c.Close()
	}

	exit = startWorker(t, h, true)
	conns, err = ListenPacketGroup("udp4", addr, 2, reusePort)
	assert.Nil(t, err)
	assert.Equal(t, 4, len(conns))
	Settle()
	got := 0
	buf := make([]byte, 16)
	for _, c := range conns {
		for {
			_ = c.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
			if _, _, err := c.ReadFrom(buf); err != nil {
				break
			}
			got++
		}
		assert.Nil(t, c.Close())
	}
	assert.Equal(t, packets, got)
	exit()

	exit = startWorker(t, h, true)
	defer exit()
	conns, err = ListenPacketGroup("udp4", addr, 6, reusePort)
	assert.Nil(t, err)
	assert.Equal(t, 6, len(conns))
	for _, c := range conns {
		assert.Nil(t, c.Close())
	}
}

// TestConflictingAddressRebinds 验证地址写法变化时, 旧监听让位给新监听而不是启动失败.
func TestConflictingAddressRebinds(t *testing.T) {
	h, addr := holder.New(t.Logf), freeAddr(t)
	exit := startWorker(t, h, true)
	ln, err := Listen("tcp4", addr)
	assert.Nil(t, err)
	Settle()
	_ = ln.Close()
	exit()

	exit = startWorker(t, h, true)
	defer exit()
	ln, err = Listen("tcp", addr)
	assert.Nil(t, err)
	assert.Nil(t, ln.Close())
}

// TestDisabledWorkerFreesPorts 验证新 worker 未启用时, Setup 返回后即可用普通方式绑定旧端口, 且本进程监听不再保管.
func TestDisabledWorkerFreesPorts(t *testing.T) {
	h, addr := holder.New(t.Logf), freeAddr(t)
	exit := startWorker(t, h, true)
	ln, err := Listen("tcp", addr)
	assert.Nil(t, err)
	Settle()
	_ = ln.Close()
	exit()
	assert.False(t, refused(addr))

	exit = startWorker(t, h, false)
	raw, err := net.Listen("tcp", addr)
	assert.Nil(t, err)
	_ = raw.Close()
	ln, err = Listen("tcp", addr)
	assert.Nil(t, err)
	Settle()
	_ = ln.Close()
	exit()
	assert.True(t, refused(addr))
}

// TestFailedStartReleases 验证 worker 未 Settle 就退出 (启动失败) 时释放端口, 下一次重拉可用任意方式绑定.
func TestFailedStartReleases(t *testing.T) {
	h, addr := holder.New(t.Logf), freeAddr(t)
	exit := startWorker(t, h, true)
	ln, err := Listen("tcp", addr)
	assert.Nil(t, err)
	Settle()
	_ = ln.Close()
	exit()

	exit = startWorker(t, h, true)
	_, err = net.Listen("tcp", addr)
	assert.True(t, errors.Is(err, syscall.EADDRINUSE))
	exit()
	assert.True(t, refused(addr))
}

// TestSettleClosesUnclaimed 验证新版本不再使用的端口在 Settle 后关闭.
func TestSettleClosesUnclaimed(t *testing.T) {
	old := settleTimeout
	settleTimeout = 30 * time.Millisecond
	defer func() { settleTimeout = old }()
	h, addr := holder.New(t.Logf), freeAddr(t)
	exit := startWorker(t, h, true)
	ln, err := Listen("tcp", addr)
	assert.Nil(t, err)
	Settle()
	_ = ln.Close()
	exit()

	exit = startWorker(t, h, true)
	defer exit()
	assert.False(t, refused(addr))
	Settle()
	assert.True(t, refused(addr))
}

// TestFailedAsyncStartReleases 验证观察期内启动失败时释放端口: 应用在 Start 之后异步监听, 此时即使没有待取回的监听,
// Settle 也不能提前声明启动完成.
func TestFailedAsyncStartReleases(t *testing.T) {
	settleMin = time.Minute
	defer func() { settleMin = 0 }()
	h, addr := holder.New(t.Logf), freeAddr(t)
	exit := startWorker(t, h, true)
	settled := make(chan struct{})
	go func() { defer close(settled); Settle() }()
	time.Sleep(20 * time.Millisecond)
	ln, err := Listen("tcp", addr)
	assert.Nil(t, err)
	assert.Nil(t, ln.Close())
	std.mu.Lock()
	exit()
	std.mu.Unlock()
	assert.True(t, refused(addr))
	<-settled
}

// TestHandoverKeepsAll 验证启动后很快计划内重启时, 已取回和尚未取回的监听都留给下一个 worker.
func TestHandoverKeepsAll(t *testing.T) {
	h, used, unused := holder.New(t.Logf), freeAddr(t), freeAddr(t)
	exit := startWorker(t, h, true)
	for _, addr := range []string{used, unused} {
		ln, err := Listen("tcp", addr)
		assert.Nil(t, err)
		assert.Nil(t, ln.Close())
	}
	Handover()
	exit()

	exit = startWorker(t, h, true)
	ln, err := Listen("tcp", used)
	assert.Nil(t, err)
	Handover()
	assert.Nil(t, ln.Close())
	exit()
	assert.False(t, refused(used))
	assert.False(t, refused(unused))
}

// TestHandoverSurvivesSettle 验证 Handover 之后 Settle 才到期时不再释放未取回的监听: 启动后很快计划内重启, 进程在排空期间
// 活过了 Settle 的期限, 此时未取回的监听已承诺留给下一个 worker.
func TestHandoverSurvivesSettle(t *testing.T) {
	old := settleTimeout
	settleTimeout = 30 * time.Millisecond
	defer func() { settleTimeout = old }()
	h, used, unused := holder.New(t.Logf), freeAddr(t), freeAddr(t)
	exit := startWorker(t, h, true)
	for _, addr := range []string{used, unused} {
		ln, err := Listen("tcp", addr)
		assert.Nil(t, err)
		assert.Nil(t, ln.Close())
	}
	Handover()
	exit()

	exit = startWorker(t, h, true)
	ln, err := Listen("tcp", used)
	assert.Nil(t, err)
	Handover()
	Settle()
	assert.Equal(t, 1, std.pending())
	assert.Nil(t, ln.Close())
	exit()
	assert.False(t, refused(used))
	assert.False(t, refused(unused))
}

// TestUDPGroupGrowsFromPlainSocket 验证旧版本只用一个未设置 SO_REUSEPORT 的 socket 时, 新版本仍可扩容, 且排队的报文不丢失.
func TestUDPGroupGrowsFromPlainSocket(t *testing.T) {
	h, addr := holder.New(t.Logf), freeAddr(t)
	exit := startWorker(t, h, true)
	conns, err := ListenPacketGroup("udp", addr, 1, nil)
	assert.Nil(t, err)
	Settle()
	assert.Nil(t, conns[0].Close())
	exit()
	c, err := net.Dial("udp", addr)
	assert.Nil(t, err)
	defer c.Close()
	_, err = c.Write([]byte("queued"))
	assert.Nil(t, err)

	exit = startWorker(t, h, true)
	defer exit()
	conns, err = ListenPacketGroup("udp", addr, 4, reusePort)
	assert.Nil(t, err)
	assert.Equal(t, 4, len(conns))
	buf := make([]byte, 16)
	_ = conns[0].SetReadDeadline(time.Now().Add(time.Second))
	n, _, err := conns[0].ReadFrom(buf)
	assert.Nil(t, err)
	assert.Equal(t, "queued", string(buf[:n]))
	for _, c := range conns {
		assert.Nil(t, c.Close())
	}
}

// TestFailedGroupReleased 验证取回的整组无法使用时不残留在守护进程中: 关闭后可用普通方式重新绑定.
func TestFailedGroupReleased(t *testing.T) {
	h, addr := holder.New(t.Logf), freeAddr(t)
	exit := startWorker(t, h, true)
	conns, err := ListenPacketGroup("udp", addr, 1, nil)
	assert.Nil(t, err)
	Settle()
	assert.Nil(t, conns[0].Close())
	exit()

	exit = startWorker(t, h, true)
	defer exit()
	_, err = ListenPacketGroup("udp", addr, 2, nil)
	assert.True(t, errors.Is(err, syscall.EADDRINUSE))
	Settle()
	pc, err := net.ListenPacket("udp", addr)
	assert.Nil(t, err)
	assert.Nil(t, pc.Close())
}

// TestRelistenAndRelease 验证运行期关闭后可在同一地址重新监听, Release 后端口关闭.
func TestRelistenAndRelease(t *testing.T) {
	h, addr := holder.New(t.Logf), freeAddr(t)
	exit := startWorker(t, h, true)
	defer exit()
	Settle()
	for range 2 {
		ln, err := Listen("tcp", addr)
		assert.Nil(t, err)
		assert.Nil(t, ln.Close())
		assert.False(t, refused(addr))
	}
	Release("tcp", addr)
	assert.True(t, refused(addr))
}

// TestHolderLost 验证控制通道断开后监听照常工作.
func TestHolderLost(t *testing.T) {
	h, addr := holder.New(t.Logf), freeAddr(t)
	exit := startWorker(t, h, true)
	std.conn.Close()
	ln, err := Listen("tcp", addr)
	assert.Nil(t, err)
	assert.False(t, refused(addr))
	assert.True(t, std.conn == nil)
	_ = ln.Close()
	Settle()
	exit()
}

// TestOpenControlRejectsForeign 验证控制通道创建者不是父进程, 或环境变量非法时不接管, 且环境变量总被清除.
func TestOpenControlRejectsForeign(t *testing.T) {
	for _, raw := range []string{"", "x", "9", fmt.Sprint(holder.ControlFD)} {
		t.Setenv(holder.EnvFD, raw)
		assert.True(t, openControl(-1) == nil, raw)
		_, ok := os.LookupEnv(holder.EnvFD)
		assert.False(t, ok)
	}
}
