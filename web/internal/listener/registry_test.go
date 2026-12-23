package listener

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// TestRegistryShutdown 验证同一服务的关闭函数只执行一次, 且此时全部监听已关闭, net.ErrClosed 视为成功,
// Shutdown 后拒绝登记, 全部服务按期关闭时不因 ctx 随后到期误报.
func TestRegistryShutdown(t *testing.T) {
	var r Registry
	ln1, _ := net.Listen("tcp", "127.0.0.1:0")
	ln2, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln1.Close()
	defer ln2.Close()
	var calls atomic.Int32
	stop := func(context.Context) error {
		calls.Add(1)
		for _, ln := range []net.Listener{ln1, ln2} {
			if c, err := net.Dial("tcp", ln.Addr().String()); err == nil {
				_ = c.Close()
				t.Errorf("listener %s must be closed before stop", ln.Addr())
			}
		}
		return net.ErrClosed
	}
	if !r.Track("app", ln1, stop) || !r.Track("app", ln2, stop) || len(r.Listeners()) != 2 {
		t.Fatal("track failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if r.Draining() {
		t.Fatal("Draining before Shutdown")
	}
	if err := r.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown = %v, want nil", err)
	}
	if calls.Load() != 1 || !r.Draining() {
		t.Fatalf("stop calls=%d draining=%v", calls.Load(), r.Draining())
	}
	if r.Track("late", ln1, stop) {
		t.Fatal("Track after Shutdown must be rejected")
	}
	r.Reset()
	if !r.Track("again", ln1, func(context.Context) error { return context.DeadlineExceeded }) {
		t.Fatal("Track after Reset must succeed")
	}
	if err := r.Shutdown(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want joined service error", err)
	}
}

// TestRegistryShutdownHonorsEachContext 验证关闭函数不遵守 ctx (如 fasthttp 并发 Shutdown 阻塞在内部锁) 时,
// 每次 Shutdown 仍在自己的 ctx 到期时返回 ctx.Err(); 关闭完成后再次调用返回其结果.
func TestRegistryShutdownHonorsEachContext(t *testing.T) {
	var r Registry
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	release := make(chan struct{})
	r.Track("app", ln, func(context.Context) error {
		<-release
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	begin := time.Now()
	if err := r.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want deadline exceeded", err)
	}
	if elapsed := time.Since(begin); elapsed > time.Second {
		t.Fatalf("Shutdown returned after %v, must follow its own ctx", elapsed)
	}
	close(release)
	if err := r.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown after release = %v, want nil", err)
	}
}

// TestRegistryShutdownExpiredContext 验证传入已到期的 ctx 且各服务立即成功关闭时返回 nil, 不误报超时.
func TestRegistryShutdownExpiredContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 50 {
		var r Registry
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		r.Track("app", ln, func(context.Context) error { return ln.Close() })
		if err := r.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown with expired ctx = %v, want nil", err)
		}
	}
}
