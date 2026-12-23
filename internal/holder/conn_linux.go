//go:build linux

// Package holder 实现 xdaemon 守护进程对监听 socket 的保管: worker 把监听 fd 的副本交给守护进程,
// worker 退出后内核 socket 仍存活 (新连接与 UDP 报文留在内核队列), 由守护进程交给下一个 worker.
//
// 控制通道是一对 SOCK_SEQPACKET unix socket, 请求只由 worker 发起, 守护进程逐条应答, 不主动发送.
// 本包只依赖标准库. 守护进程不随应用升级替换, 不兼容的协议变更必须换用新的环境变量名 (EnvFD).
package holder

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"time"
)

const (
	// EnvFD 是控制通道在 worker 中的 fd 号, 由守护进程设置, worker 读取后立即清除.
	EnvFD = "PKG_LISTENER_HOLDER_V1_FD"
	// ControlFD 是控制通道在 worker 中的固定 fd (exec.Cmd.ExtraFiles[0]).
	ControlFD = 3
	// MaxFDs 是单个 key 可保管的 fd 上限, 即内核单条报文的 SCM_MAX_FD.
	MaxFDs = 253

	// maxMessage 是单条报文上限; key 为 network 与监听地址, 远小于此值.
	maxMessage = 4096
	// callTimeout 是 worker 单次请求 (含全部应答) 的期限.
	callTimeout = 2 * time.Second
)

// 请求 (worker 发出) 与应答 (守护进程发出) 的操作名.
const (
	// OpClaim 索取全部保管中的监听, 应答为若干 opHeld 后跟 opOK.
	OpClaim = "claim"
	// OpHold 交付 key 的整组 fd, 替换守护进程中同名的旧副本.
	OpHold = "hold"
	// OpDrop 关闭守护进程中 key 的副本.
	OpDrop = "drop"
	// OpTrim 关闭本 worker 未交付过的全部副本.
	OpTrim = "trim"
	// OpCommit 声明本 worker 启动成功: 此后它退出时, 守护进程保管的全部监听留给下一个 worker.
	OpCommit = "commit"

	opHeld = "held"
	opOK   = "ok"
)

// Message 是控制通道上的一条报文, 携带的 fd 经 SCM_RIGHTS 传递.
type Message struct {
	Op  string `json:"op"`
	Key string `json:"key,omitempty"`
}

// Conn 是控制通道的一端. 非并发安全.
type Conn struct {
	uc  *net.UnixConn
	buf []byte
	oob []byte
}

// Open 接管 fd 并包装为控制通道; 无论成败原始 fd 都已关闭.
func Open(fd int) (*Conn, error) {
	f := os.NewFile(uintptr(fd), "listener-holder")
	if f == nil {
		return nil, fmt.Errorf("open listener holder channel: invalid fd %d", fd)
	}
	c, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("open listener holder channel: %w", err)
	}
	uc, ok := c.(*net.UnixConn)
	if !ok {
		_ = c.Close()
		return nil, fmt.Errorf("open listener holder channel: unexpected type %T", c)
	}
	return &Conn{uc: uc, buf: make([]byte, maxMessage), oob: make([]byte, syscall.CmsgSpace(MaxFDs*4))}, nil
}

// pair 创建控制通道, 返回守护进程端与交给子进程的文件 (调用方在子进程启动后关闭).
func pair() (*Conn, *os.File, error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("create listener holder channel: %w", err)
	}
	c, err := Open(fds[0])
	if err != nil {
		_ = syscall.Close(fds[1])
		return nil, nil, err
	}
	return c, os.NewFile(uintptr(fds[1]), "listener-holder-child"), nil
}

// Close 关闭控制通道.
func (c *Conn) Close() { _ = c.uc.Close() }

// send 发送一条报文; fds 由内核复制, 调用方仍负责关闭自己的副本.
func (c *Conn) send(m Message, fds []int) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(b) > maxMessage || len(fds) > MaxFDs {
		return fmt.Errorf("listener holder message %q too large: %d bytes, %d fds", m.Op, len(b), len(fds))
	}
	var oob []byte
	if len(fds) > 0 {
		oob = syscall.UnixRights(fds...)
	}
	if _, _, err = c.uc.WriteMsgUnix(b, oob, nil); err != nil {
		return fmt.Errorf("send listener holder message %q: %w", m.Op, err)
	}
	return nil
}

// recv 读取一条报文, 返回的 fd (已带 CLOEXEC) 由调用方负责关闭; 报文截断或非法时关闭携带的 fd 并返回错误.
func (c *Conn) recv() (m Message, fds []int, err error) {
	n, oobn, flags, _, err := c.uc.ReadMsgUnix(c.buf, c.oob)
	if err != nil {
		return m, nil, err
	}
	fds, err = parseRights(c.oob[:oobn])
	switch {
	case err != nil:
	case flags&(syscall.MSG_TRUNC|syscall.MSG_CTRUNC) != 0:
		// fd 超限或进程 fd 耗尽时内核截断控制消息, 不能使用不完整的一组.
		err = errors.New("truncated listener holder message")
	case n == 0:
		// SEQPACKET 读到 0 字节即对端关闭, 协议从不发送空报文.
		err = io.EOF
	default:
		err = json.Unmarshal(c.buf[:n], &m)
	}
	if err != nil {
		CloseFDs(fds)
		return Message{}, nil, err
	}
	return m, fds, nil
}

// Call 发送请求并等待应答完成, 每条保管中的监听交给 onHeld (由其接管 fds).
// 返回错误后通道状态不可知, 调用方必须关闭它.
func (c *Conn) Call(m Message, fds []int, onHeld func(key string, fds []int)) error {
	if err := c.uc.SetDeadline(time.Now().Add(callTimeout)); err != nil {
		return err
	}
	if err := c.send(m, fds); err != nil {
		return err
	}
	for {
		r, got, err := c.recv()
		if err != nil {
			return fmt.Errorf("listener holder %q: %w", m.Op, err)
		}
		switch {
		case r.Op == opOK:
			CloseFDs(got)
			return nil
		case r.Op == opHeld && onHeld != nil:
			onHeld(r.Key, got)
		default:
			CloseFDs(got)
			return fmt.Errorf("listener holder %q: unexpected reply %q", m.Op, r.Op)
		}
	}
}

// parseRights 解析 SCM_RIGHTS 携带的 fd; 出错时返回已解析部分, 由调用方关闭.
func parseRights(oob []byte) (fds []int, err error) {
	if len(oob) == 0 {
		return nil, nil
	}
	msgs, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, err
	}
	for i := range msgs {
		rights, err := syscall.ParseUnixRights(&msgs[i])
		if err != nil {
			return fds, err
		}
		fds = append(fds, rights...)
	}
	return fds, nil
}

// CloseFDs 关闭一组原始 fd.
func CloseFDs(fds []int) {
	for _, fd := range fds {
		_ = syscall.Close(fd)
	}
}
