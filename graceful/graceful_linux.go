//go:build linux

package graceful

import (
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"syscall"

	"github.com/fufuok/pkg/internal/holder"
	"github.com/fufuok/pkg/logger"
)

// holding 是与守护进程保管监听有关的状态, 由 state.mu 保护.
type holding struct {
	// conn 是到守护进程的控制通道, nil 表示没有可用的守护进程.
	conn *holder.Conn
	// enabled 为 true 时把监听交给守护进程.
	enabled bool
	// pool 是从守护进程取回、尚未被应用使用的监听 fd.
	pool map[string][]int
	// kept 为 true 表示已声明启动完成, 此后未取回的监听不再因 Settle 到期而释放.
	kept bool
}

// init 在业务代码之前接管控制通道并清除环境变量, 防止安装器等子进程继承. 日志尚未初始化, 失败时按没有守护进程处理,
// 由 Setup 报告.
func init() {
	std.conn = openControl(os.Getppid())
}

// openControl 按环境变量打开控制通道. 通道创建者必须是父进程: 不识别本协议的旧版 worker 会把环境变量和 fd 原样
// 传给自己的子进程, 此时二者都不属于本进程, 保持不动.
func openControl(ppid int) *holder.Conn {
	raw := os.Getenv(holder.EnvFD)
	_ = os.Unsetenv(holder.EnvFD)
	fd, err := strconv.Atoi(raw)
	if err != nil || fd != holder.ControlFD {
		return nil
	}
	cred, err := syscall.GetsockoptUcred(fd, syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	if err != nil || int(cred.Pid) != ppid {
		return nil
	}
	conn, err := holder.Open(fd)
	if err != nil {
		return nil
	}
	return conn
}

// setup 实现 Setup.
func (h *holding) setup(enable bool) {
	if !enable {
		// 只释放, 不声明启动完成: 没有保管的监听, 守护进程仍按原规则统计失败次数.
		h.call(holder.Message{Op: holder.OpTrim}, nil)
		return
	}
	if h.conn == nil {
		logger.Warn().Msg("Listener holding unavailable, ports will be closed during restart")
		return
	}
	h.enabled = true
	h.pool = make(map[string][]int)
	if h.call(holder.Message{Op: holder.OpClaim}, nil) {
		logger.Warn().Strs("inherited", slices.Sorted(maps.Keys(h.pool))).Msg("Listener holding enabled")
	}
}

// call 向守护进程发送请求, 返回是否成功. 失败后不再使用守护进程: 当前监听不受影响, 只是下次重启会有端口空窗.
func (h *holding) call(m holder.Message, fds []int) bool {
	if h.conn == nil {
		return false
	}
	err := h.conn.Call(m, fds, func(key string, fds []int) {
		holder.CloseFDs(h.pool[key])
		h.pool[key] = fds
	})
	if err != nil {
		h.conn.Close()
		h.conn = nil
		logger.Error().Err(err).Msg("Listener holding lost, ports will be closed during restart")
		return false
	}
	return true
}

// active 报告监听是否正由守护进程保管.
func (h *holding) active() bool { return h.enabled && h.conn != nil }

// pending 返回尚未取回的监听数.
func (h *holding) pending() int { return len(h.pool) }

// trim 释放全部未取回的监听, 返回是否有释放. 本进程的副本先关闭, 应答返回时守护进程的副本也已关闭, 端口可重新绑定.
func (h *holding) trim() bool {
	if len(h.pool) == 0 {
		return false
	}
	h.closePool()
	h.call(holder.Message{Op: holder.OpTrim}, nil)
	return true
}

// commit 释放未取回的监听并声明启动完成. 已经声明过时为空操作: Handover 可能先于 Settle 到期 (启动后很快计划内重启,
// 进程在排空期间活过了 Settle 的期限), 此时未取回的监听已承诺原样留给下一个 worker, 不能再释放.
func (h *holding) commit() {
	if h.active() && !h.kept {
		h.closePool()
		h.call(holder.Message{Op: holder.OpTrim}, nil)
	}
	h.keepAll()
}

// keepAll 声明启动完成, 保管中的监听 (含未取回的) 全部留给下一个 worker. 声明在守护进程一侧不可撤销, 只需成功一次.
func (h *holding) keepAll() {
	if h.active() && !h.kept {
		h.kept = h.call(holder.Message{Op: holder.OpCommit}, nil)
	}
}

// closePool 关闭本进程持有的未取回监听. 不能留着不读: UDP 组成员仍会分到报文, TCP 连接会一直排队.
func (h *holding) closePool() {
	for key, fds := range h.pool {
		holder.CloseFDs(fds)
		delete(h.pool, key)
		logger.Warn().Str("listener", key).Msg("Unused inherited listener closed")
	}
}

// hold 把 conns 的 fd 副本作为 key 的整组交给守护进程. 副本在 RawConn.Control 内复制: 对 net 的 File() 结果调用 Fd()
// 会清除共享打开文件描述的 O_NONBLOCK, 使正在使用的监听变成阻塞.
func (h *holding) hold(key string, conns []syscall.Conn) {
	if !h.active() {
		return
	}
	if len(conns) > holder.MaxFDs {
		logger.Warn().Str("listener", key).Int("sockets", len(conns)).Msg("Listener group too large to hold")
		return
	}
	fds := make([]int, 0, len(conns))
	defer func() { holder.CloseFDs(fds) }()
	for _, c := range conns {
		fd, err := dup(c)
		if err != nil {
			logger.Error().Err(err).Str("listener", key).Msg("Listener not held, port will be closed during restart")
			return
		}
		fds = append(fds, fd)
	}
	h.call(holder.Message{Op: holder.OpHold, Key: key}, fds)
}

// dup 复制 c 的 fd (带 CLOEXEC).
func dup(c syscall.Conn) (fd int, err error) {
	rc, err := c.SyscallConn()
	if err != nil {
		return -1, err
	}
	ctlErr := rc.Control(func(raw uintptr) {
		r, _, errno := syscall.Syscall(syscall.SYS_FCNTL, raw, syscall.F_DUPFD_CLOEXEC, 0)
		if errno != 0 {
			err = errno
		}
		fd = int(r)
	})
	if ctlErr != nil {
		return -1, ctlErr
	}
	return fd, err
}

// drop 释放 key 的全部副本: 本进程此前交付的, 尚未取回的, 以及取回后没能重新交付的.
func (h *holding) drop(key string) {
	if h.active() {
		holder.CloseFDs(h.pool[key])
		delete(h.pool, key)
		h.call(holder.Message{Op: holder.OpDrop, Key: key}, nil)
	}
}

// takeListener 取回 key 的 TCP 监听, 没有或不可用时返回 nil.
func (h *holding) takeListener(key string) net.Listener {
	var ln net.Listener
	h.take(key, func(f *os.File) (err error) {
		ln, err = net.FileListener(f)
		return err
	})
	return ln
}

// takePackets 取回 key 的整组 UDP socket.
func (h *holding) takePackets(key string) (conns []net.PacketConn) {
	h.take(key, func(f *os.File) error {
		pc, err := net.FilePacketConn(f)
		if err == nil {
			conns = append(conns, pc)
		}
		return err
	})
	return conns
}

// take 从 pool 取出 key 的全部 fd 交给 adopt; net 包会复制出自己的副本, 原 fd 立即关闭.
func (h *holding) take(key string, adopt func(*os.File) error) {
	fds := h.pool[key]
	delete(h.pool, key)
	for _, fd := range fds {
		f := os.NewFile(uintptr(fd), key)
		if err := adopt(f); err != nil {
			logger.Warn().Err(err).Str("listener", key).Msg("Unusable inherited listener closed")
		}
		_ = f.Close()
	}
}
