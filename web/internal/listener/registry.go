// Package listener 为 Gin/Fiber 引擎提供共用的停机登记表和 HTTPS 启动检查, 保证两个引擎行为一致.
package listener

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// drainGrace 是停止接入到关闭服务之间的等待. net/http 与 fasthttp 开始关闭时立即断开空闲连接, net/http 还会丢弃
	// 刚接入连接的首个请求, 正要在这些连接上发请求的客户端会收到 EOF. 宽限期内的响应带 Connection: close (见 Draining),
	// 活跃客户端随之换新连接; 间隔更长的 keep-alive 客户端仍可能恰好撞上关闭, 这是 HTTP/1.1 的固有竞态.
	drainGrace = 100 * time.Millisecond

	// stopGrace 是 ctx 到期后继续等待关闭结果的上限. 遵守 ctx 的关闭函数 (net/http、无争用的 fasthttp) 在没有在途
	// 连接时会立即成功返回, 但其协程可能尚未被调度; 不等待时, 传入已到期的 ctx 几乎总会误报超时.
	stopGrace = 50 * time.Millisecond
)

// StopFunc 优雅关闭一个服务, 调用时其登记的监听都已关闭. 返回的 net.ErrClosed 视为成功.
type StopFunc func(ctx context.Context) error

// Registry 记录引擎已启动的服务及其监听, 供 Shutdown 统一关闭. 零值可用, 并发安全.
// Shutdown 之后不再接受登记 (进程级停机语义), 也覆盖与 Shutdown 并发启动的服务.
type Registry struct {
	mu     sync.Mutex
	closed atomic.Bool // 只在持有 mu 时写入
	order  []any
	stops  map[any]StopFunc
	lns    []net.Listener
}

// Track 登记属于服务 key 的监听 ln; 同一 key 的 stop 只记录首次传入的. 已 Shutdown 时返回 false, 调用方不得再启动服务.
func (r *Registry) Track(key any, ln net.Listener, stop StopFunc) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed.Load() {
		return false
	}
	if r.stops == nil {
		r.stops = make(map[any]StopFunc)
	}
	if _, ok := r.stops[key]; !ok {
		r.order = append(r.order, key)
		r.stops[key] = stop
	}
	r.lns = append(r.lns, ln)
	return true
}

// Draining 报告是否已开始停机. 引擎据此为响应加 Connection: close, 使客户端不再复用即将关闭的连接.
func (r *Registry) Draining() bool { return r.closed.Load() }

// Listeners 返回已登记的全部监听 (登记顺序), 用于诊断与测试.
func (r *Registry) Listeners() []net.Listener {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.lns)
}

// Shutdown 标记停机, 关闭全部监听, 等待 drainGrace 后并发关闭全部服务, 等在途请求完成或 ctx 到期.
// 全部服务关闭后返回各服务错误的合并 (无错误为 nil, 不因随后 ctx 到期误报); ctx 到期且再过 stopGrace 仍未关闭完时
// 返回 ctx.Err(). 可重复及并发调用. 每次调用最迟在自己的 ctx 到期后 stopGrace 返回: 底层关闭可能不遵守后来者的 ctx
// (fasthttp 的 Shutdown 持锁贯穿整个排空, 并发的第二次调用会阻塞到第一次结束), 因此关闭在独立协程中执行,
// 本调用只等待其结果或期限; 到期后关闭协程继续执行直至底层返回.
func (r *Registry) Shutdown(ctx context.Context) error {
	r.mu.Lock()
	r.closed.Store(true)
	stops := make([]StopFunc, len(r.order))
	for i, key := range r.order {
		stops[i] = r.stops[key]
	}
	lns := slices.Clone(r.lns)
	r.mu.Unlock()
	if len(stops) == 0 {
		return nil
	}

	errs := make([]error, len(stops))
	done := make(chan struct{})
	go func() {
		defer close(done)
		// 先行关闭监听也覆盖已登记但服务尚未开始 Serve 的窗口.
		for _, ln := range lns {
			_ = ln.Close()
		}
		select {
		case <-ctx.Done():
		case <-time.After(drainGrace):
		}
		var wg sync.WaitGroup
		for i, stop := range stops {
			wg.Go(func() {
				if err := stop(ctx); err != nil && !errors.Is(err, net.ErrClosed) {
					errs[i] = err
				}
			})
		}
		wg.Wait()
	}()
	select {
	case <-done:
		// done 关闭后 errs 不再被写入.
		return errors.Join(errs...)
	case <-ctx.Done():
		// 宽限期内完成的以完成为准: 遵守 ctx 的关闭函数在 ctx 到期后很快返回其真实结果.
		grace := time.NewTimer(stopGrace)
		defer grace.Stop()
		select {
		case <-done:
			return errors.Join(errs...)
		case <-grace.C:
			return ctx.Err()
		}
	}
}

// Reset 清空登记并恢复为未停机状态, 仅供测试隔离使用.
func (r *Registry) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed.Store(false)
	r.order, r.stops, r.lns = nil, nil, nil
}
