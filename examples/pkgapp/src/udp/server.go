package udp

import (
	"errors"
	"fmt"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fufuok/pkg/graceful"
	"github.com/fufuok/pkg/logger"
	"github.com/fufuok/pkg/logger/sampler"
)

const (
	// stopTimeout 是排空队列的上限. 全部模块的 Stop 合计须小于 pkg 重启动作的 25 秒.
	stopTimeout = 5 * time.Second

	// queueSize 是已读取、待处理的报文上限, 写满后丢弃并计数, 不反压读协程.
	queueSize = 10000

	// readBufferSize 是每个 socket 申请的接收缓冲, 重启停顿期间的报文留在这里; 实际值受 net.core.rmem_max 限制.
	readBufferSize = 8 << 20

	// maxPacketSize 覆盖最大的 UDP 报文.
	maxPacketSize = 64 << 10

	// readErrorBackoff 防止持续性读错误让读协程空转.
	readErrorBackoff = 10 * time.Millisecond
)

// Stats 是本进程的接收统计. Received = Processed + Discarded + 队列中及处理中的报文.
type Stats struct {
	Received  uint64 `json:"received"`
	Processed uint64 `json:"processed"`
	Discarded uint64 `json:"discarded"`
}

type server struct {
	conns   []*net.UDPConn
	queue   chan []byte
	readers sync.WaitGroup
	workers sync.WaitGroup

	received  atomic.Uint64
	processed atomic.Uint64
	discarded atomic.Uint64
}

// newServer 监听 addr 并启动读协程和处理协程.
func newServer(addr string) (*server, error) {
	// 替代 net.ListenPacket: 重启时取回上一个进程的同一 socket, 停顿期间到达的报文仍在其接收缓冲中.
	// 单个 socket 不需要 SO_REUSEPORT; 多核分流时 n 取 CPU 数并传入设置 SO_REUSEPORT 的 control, 可以直接从 1 扩容.
	conns, err := graceful.ListenPacketGroup("udp", addr, 1, nil)
	if err != nil {
		return nil, err
	}
	s := &server{queue: make(chan []byte, queueSize)}
	for range runtime.GOMAXPROCS(0) {
		s.workers.Go(s.work)
	}
	// 必须读取返回的每个 socket: 缩小 n 后重启仍会取回旧的整组, 内核也会继续向它们分配报文.
	for _, pc := range conns {
		c := pc.(*net.UDPConn)
		if err := c.SetReadBuffer(readBufferSize); err != nil {
			logger.Warn().Err(err).Str("addr", addr).Msg("Failed to set UDP receive buffer")
		}
		s.conns = append(s.conns, c)
		s.readers.Go(func() { s.read(c) })
	}
	logger.Warn().Str("addr", addr).Int("sockets", len(conns)).Msg("UDP server started")
	return s, nil
}

// read 只读取并投递, 不做耗时处理, 停机时才能立即停止接入.
func (s *server) read(c *net.UDPConn) {
	buf := make([]byte, maxPacketSize)
	for {
		// 相比 ReadFrom, 返回来源地址时不产生堆分配.
		n, _, err := c.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			sampler.Warn().Err(err).Msg("UDP read failed")
			time.Sleep(readErrorBackoff)
			continue
		}
		s.received.Add(1)
		// 队列已满时先丢弃: 下面的 select 在判断能否投递之前就会复制报文, 过载时白白增加 GC 压力.
		if len(s.queue) == cap(s.queue) {
			s.discarded.Add(1)
			continue
		}
		select {
		case s.queue <- append([]byte(nil), buf[:n]...):
		default:
			s.discarded.Add(1)
		}
	}
}

// work 处理队列直至关闭且取空.
func (s *server) work() {
	for msg := range s.queue {
		handle(msg)
		s.processed.Add(1)
	}
}

// handle 是业务处理入口, 示例不解析内容.
func handle([]byte) {}

// stop 按"停止接入, 等读协程退出, 排空队列"的顺序停机, 整体受 timeout 约束.
// 关闭 socket 只停止本进程读取, 端口由守护进程保持, 未读取的报文留给下一个进程.
func (s *server) stop(timeout time.Duration) error {
	for _, c := range s.conns {
		_ = c.Close()
	}
	// 读协程全部退出后不再有投递者, 此时关闭队列才不会触发 panic. 投递不阻塞, 因此等待很短.
	s.readers.Wait()
	close(s.queue)

	drained := make(chan struct{})
	go func() {
		s.workers.Wait()
		close(drained)
	}()
	var err error
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-drained:
	case <-timer.C:
		err = fmt.Errorf("drain udp queue: %d packets left after %s", len(s.queue), timeout)
	}
	st := s.stats()
	logger.Warn().Uint64("received", st.Received).Uint64("processed", st.Processed).Uint64("discarded", st.Discarded).
		Msg("UDP server stopped")
	return err
}

// stats 返回统计快照; 先读处理结果再读接收数, 避免出现处理数大于接收数.
func (s *server) stats() Stats {
	st := Stats{Processed: s.processed.Load(), Discarded: s.discarded.Load()}
	st.Received = s.received.Load()
	return st
}
