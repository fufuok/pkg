//go:build linux

package holder

import (
	"errors"
	"io"
	"maps"
	"net"
	"os"
	"slices"
)

// Holder 是守护进程侧的监听保管者. 同一时刻最多一个 Session (守护进程串行拉起 worker),
// held 只在当前 Session 的服务协程中, 或两个 Session 之间访问, 因此不加锁.
type Holder struct {
	held map[string][]int
	logf func(format string, args ...any)
}

// Session 是守护进程与一个 worker 的控制会话.
type Session struct {
	h         *Holder
	conn      *Conn
	mine      map[string]bool
	committed bool
	done      chan struct{}
}

// New 创建保管者, logf 记录异常与交接结果.
func New(logf func(format string, args ...any)) *Holder {
	return &Holder{held: make(map[string][]int), logf: logf}
}

// Attach 为下一个 worker 创建会话, 返回须作为其 fd 3 的文件 (启动后由调用方关闭).
// 调用前上一个 Session 必须已 Close.
func (h *Holder) Attach() (*Session, *os.File, error) {
	conn, child, err := pair()
	if err != nil {
		return nil, nil, err
	}
	s := &Session{h: h, conn: conn, mine: make(map[string]bool), done: make(chan struct{})}
	go s.serve()
	return s, child, nil
}

// Close 在 worker 退出后结束会话, 返回 worker 是否已声明启动成功. 未声明就退出时释放全部监听: 失败原因可能正是新版本
// 改用其他方式绑定了保管中的端口, 继续保管会让每次重拉都失败; 释放后下一次重拉等同没有保管的普通重启.
func (s *Session) Close() (committed bool) {
	s.conn.Close()
	<-s.done
	n := len(s.h.held)
	switch {
	case n == 0:
	case s.committed:
		s.h.logf("keep %d listeners open for the next worker", n)
	default:
		s.h.logf("release %d held listeners: worker exited before startup completed", n)
		s.h.keep(nil)
	}
	return s.committed
}

// serve 逐条处理 worker 请求, 通道断开或出错时结束; 已保管的监听不受影响, 由 Close 决定去留.
func (s *Session) serve() {
	defer close(s.done)
	defer s.conn.Close()
	for {
		m, fds, err := s.conn.recv()
		if err == nil {
			err = s.handle(m, fds)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				s.h.logf("listener holder session failed: %v", err)
			}
			return
		}
	}
}

// handle 处理一条请求并应答; fds 只由 OpHold 消费, 其他操作一律关闭.
func (s *Session) handle(m Message, fds []int) error {
	h := s.h
	switch m.Op {
	case OpHold:
		// 新副本已到手后再关闭旧副本: 二者可能是同一内核 socket, 始终至少有一个引用.
		CloseFDs(h.held[m.Key])
		h.held[m.Key] = fds
		s.mine[m.Key] = true
		return s.conn.send(Message{Op: opOK}, nil)
	case OpClaim:
		for _, key := range slices.Sorted(maps.Keys(h.held)) {
			if err := s.conn.send(Message{Op: opHeld, Key: key}, h.held[key]); err != nil {
				return err
			}
		}
	case OpDrop:
		CloseFDs(h.held[m.Key])
		delete(h.held, m.Key)
		delete(s.mine, m.Key)
	case OpTrim:
		h.keep(s.mine)
	case OpCommit:
		s.committed = true
	default:
		// 未知操作照常应答, 便于协议增加可忽略的操作.
		h.logf("unknown listener holder operation %q", m.Op)
	}
	CloseFDs(fds)
	return s.conn.send(Message{Op: opOK}, nil)
}

// keep 只保留 keys 中的监听, 关闭其余副本.
func (h *Holder) keep(keys map[string]bool) {
	for key, fds := range h.held {
		if !keys[key] {
			CloseFDs(fds)
			delete(h.held, key)
		}
	}
}
