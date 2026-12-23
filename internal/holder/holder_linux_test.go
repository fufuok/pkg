//go:build linux

package holder

import (
	"net"
	"os"
	"slices"
	"syscall"
	"testing"

	"github.com/fufuok/pkg/assert"
)

// attach 创建会话并打开其 worker 端.
func attach(t *testing.T, h *Holder) (*Session, *Conn) {
	t.Helper()
	s, child, err := h.Attach()
	assert.Nil(t, err)
	fd, err := syscall.Dup(int(child.Fd()))
	assert.Nil(t, err)
	assert.Nil(t, child.Close())
	c, err := Open(fd)
	assert.Nil(t, err)
	t.Cleanup(c.Close)
	return s, c
}

// pipeFD 返回一个可识别 (inode) 的 fd, 由调用方关闭.
func pipeFD(t *testing.T) (fd int, inode uint64) {
	t.Helper()
	var p [2]int
	assert.Nil(t, syscall.Pipe2(p[:], syscall.O_CLOEXEC))
	assert.Nil(t, syscall.Close(p[1]))
	return p[0], inodeOf(t, p[0])
}

// inodeOf 返回 fd 指向对象的 inode.
func inodeOf(t *testing.T, fd int) uint64 {
	t.Helper()
	var st syscall.Stat_t
	assert.Nil(t, syscall.Fstat(fd, &st))
	return st.Ino
}

// claim 取回全部监听, 返回 key 到 inode 的映射并关闭 fd.
func claim(t *testing.T, c *Conn) map[string][]uint64 {
	t.Helper()
	got := map[string][]uint64{}
	assert.Nil(t, c.Call(Message{Op: OpClaim}, nil, func(key string, fds []int) {
		for _, fd := range fds {
			got[key] = append(got[key], inodeOf(t, fd))
			flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
			assert.True(t, errno == 0 && flags&syscall.FD_CLOEXEC != 0, "received fd must be CLOEXEC")
		}
		CloseFDs(fds)
	}))
	return got
}

// openFDs 返回本进程打开的 fd 数, 用于检查泄漏.
func openFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	assert.Nil(t, err)
	return len(entries)
}

// TestHoldAcrossSessions 验证提交后交付的整组 fd 按原样交给下一个会话, 未重新交付的在 trim 时释放, 且不泄漏 fd.
func TestHoldAcrossSessions(t *testing.T) {
	h := New(t.Logf)
	// 先空跑一次, 使运行时创建常驻的 epoll fd, 不计为泄漏.
	s, c := attach(t, h)
	c.Close()
	s.Close()
	before := openFDs(t)
	s, c = attach(t, h)
	a, aIno := pipeFD(t)
	b, bIno := pipeFD(t)
	assert.Nil(t, c.Call(Message{Op: OpHold, Key: "a"}, []int{a, b}, nil))
	assert.Nil(t, c.Call(Message{Op: OpHold, Key: "b"}, []int{b}, nil))
	assert.Nil(t, c.Call(Message{Op: OpCommit}, nil, nil))
	CloseFDs([]int{a, b})
	c.Close()
	s.Close()

	s, c = attach(t, h)
	assert.Equal(t, map[string][]uint64{"a": {aIno, bIno}, "b": {bIno}}, claim(t, c))
	// 只重新交付 a 并替换为另一个 fd, b 在 trim 时释放.
	n, nIno := pipeFD(t)
	assert.Nil(t, c.Call(Message{Op: OpHold, Key: "a"}, []int{n}, nil))
	CloseFDs([]int{n})
	assert.Nil(t, c.Call(Message{Op: OpTrim}, nil, nil))
	assert.Equal(t, map[string][]uint64{"a": {nIno}}, claim(t, c))
	assert.Nil(t, c.Call(Message{Op: OpDrop, Key: "a"}, nil, nil))
	assert.Equal(t, map[string][]uint64{}, claim(t, c))
	c.Close()
	s.Close()
	assert.Equal(t, before, openFDs(t))
}

// TestUncommittedSessionReleases 验证 worker 未声明启动成功就退出时释放全部监听, 包括上一个 worker 留下的; 声明后全部保留.
func TestUncommittedSessionReleases(t *testing.T) {
	h := New(t.Logf)
	s, c := attach(t, h)
	fd, _ := pipeFD(t)
	assert.Nil(t, c.Call(Message{Op: OpHold, Key: "a"}, []int{fd}, nil))
	CloseFDs([]int{fd})
	assert.Nil(t, c.Call(Message{Op: OpCommit}, nil, nil))
	c.Close()
	s.Close()
	assert.Equal(t, 1, len(h.held))

	// 提交不释放尚未重新交付的监听: 启动后很快又重启时, 应原样留给下一个 worker.
	s, c = attach(t, h)
	assert.Nil(t, c.Call(Message{Op: OpCommit}, nil, nil))
	c.Close()
	assert.True(t, s.Close())
	assert.Equal(t, 1, len(h.held))

	s, c = attach(t, h)
	assert.Equal(t, 1, len(claim(t, c)))
	c.Close()
	assert.False(t, s.Close())
	assert.Equal(t, 0, len(h.held))
}

// TestTrimKeepsOwn 验证 trim 只保留本会话交付的监听, 且不视为启动完成.
func TestTrimKeepsOwn(t *testing.T) {
	h := New(t.Logf)
	old, _ := pipeFD(t)
	h.held["old"] = []int{old}
	s, c := attach(t, h)
	fd, _ := pipeFD(t)
	assert.Nil(t, c.Call(Message{Op: OpHold, Key: "new"}, []int{fd}, nil))
	CloseFDs([]int{fd})
	assert.Nil(t, c.Call(Message{Op: OpTrim}, nil, nil))
	assert.Equal(t, 1, len(claim(t, c)))
	c.Close()
	s.Close()
	assert.Equal(t, 0, len(h.held))
}

// TestMaxFDs 验证单组上限可以一次传递, 超出上限在发送前被拒绝.
func TestMaxFDs(t *testing.T) {
	h := New(t.Logf)
	s, c := attach(t, h)
	fd, ino := pipeFD(t)
	defer CloseFDs([]int{fd})
	fds := slices.Repeat([]int{fd}, MaxFDs)
	assert.Nil(t, c.Call(Message{Op: OpHold, Key: "a"}, fds, nil))
	assert.Equal(t, map[string][]uint64{"a": slices.Repeat([]uint64{ino}, MaxFDs)}, claim(t, c))
	assert.NotNil(t, c.Call(Message{Op: OpHold, Key: "a"}, append(fds, fd), nil))
	c.Close()
	s.Close()
}

// TestInvalidMessageEndsSession 验证非法报文结束会话并关闭携带的 fd, 已保管的监听不受影响; 未知操作可忽略.
func TestInvalidMessageEndsSession(t *testing.T) {
	h := New(t.Logf)
	s, c := attach(t, h)
	fd, _ := pipeFD(t)
	defer CloseFDs([]int{fd})
	assert.Nil(t, c.Call(Message{Op: "future"}, []int{fd}, nil))
	assert.Nil(t, c.Call(Message{Op: OpHold, Key: "a"}, []int{fd}, nil))
	assert.Nil(t, c.Call(Message{Op: OpCommit}, nil, nil))
	before := openFDs(t)
	_, _, err := c.uc.WriteMsgUnix([]byte("not json"), syscall.UnixRights(fd), nil)
	assert.Nil(t, err)
	<-s.done
	// 守护进程端的控制通道已关闭, 携带的 fd 也已关闭.
	assert.Equal(t, before-1, openFDs(t))
	assert.NotNil(t, c.Call(Message{Op: OpClaim}, nil, nil))
	s.Close()
	assert.Equal(t, 1, len(h.held))
	h.keep(nil)
}

// TestOpenRejectsNonUnix 验证非 unix socket 的 fd 被拒绝.
func TestOpenRejectsNonUnix(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	assert.Nil(t, err)
	defer ln.Close()
	f, err := ln.(*net.TCPListener).File()
	assert.Nil(t, err)
	defer f.Close()
	fd, err := syscall.Dup(int(f.Fd()))
	assert.Nil(t, err)
	_, err = Open(fd)
	assert.NotNil(t, err)
}
