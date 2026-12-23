package engine

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fufuok/pkg/config"
)

// resetServers 隔离包级服务登记表, 测试前后恢复为未停机状态.
func resetServers(t *testing.T) {
	t.Helper()
	servers.Reset()
	t.Cleanup(servers.Reset)
}

// startSlowServers 在后台运行 runOne (两个 HTTP 地址), 返回实际地址、进入与放行慢请求的通道及 runOne 结束信号.
func startSlowServers(t *testing.T) (addrs []string, entered, release chan struct{}, done chan struct{}) {
	t.Helper()
	entered, release, done = make(chan struct{}, 4), make(chan struct{}), make(chan struct{})
	setup := func(app *fiber.App) *fiber.App {
		app.Get("/slow", func(c fiber.Ctx) error {
			entered <- struct{}{}
			<-release
			return c.SendString("done")
		})
		return app
	}
	go func() {
		defer close(done)
		runOne(setup, config.WebConf{Name: "shutdown-test", BodyLimit: config.WebBodyLimit, ServerAddr: "127.0.0.1:0,127.0.0.1:0"})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if lns := servers.Listeners(); len(lns) == 2 {
			for _, ln := range lns {
				addrs = append(addrs, ln.Addr().String())
			}
			return addrs, entered, release, done
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("servers did not start")
	return nil, nil, nil, nil
}

// get 发起请求并返回响应体; 监听在登记前已绑定, 连接在 accept 前进入内核队列.
func get(addr string) (string, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + addr + "/slow")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

// TestShutdownWaitsInFlight 验证 Shutdown 等在途请求完成后返回, 全部监听关闭, runOne 正常返回而不退出进程.
func TestShutdownWaitsInFlight(t *testing.T) {
	resetServers(t)
	addrs, entered, release, done := startSlowServers(t)
	results := make(chan string, 2)
	for _, addr := range addrs {
		go func() {
			body, err := get(addr)
			if err != nil {
				body = err.Error()
			}
			results <- body
		}()
		<-entered
	}

	shut := make(chan error, 1)
	go func() { shut <- Shutdown(context.Background()) }()
	select {
	case err := <-shut:
		t.Fatalf("Shutdown returned before in-flight requests finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	for range addrs {
		if body := <-results; body != "done" {
			t.Fatalf("in-flight request: %q", body)
		}
	}
	if err := <-shut; err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runOne did not return after Shutdown")
	}
	for _, addr := range addrs {
		if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			_ = c.Close()
			t.Fatalf("listener %s still accepting", addr)
		}
	}
}

// TestShutdownContextTimeout 验证在途请求超过 ctx 期限时返回 ctx.Err().
func TestShutdownContextTimeout(t *testing.T) {
	resetServers(t)
	addrs, entered, release, done := startSlowServers(t)
	go func() { _, _ = get(addrs[0]) }()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want deadline exceeded", err)
	}
	close(release)
	<-done
}

// TestShutdownBeforeStart 验证 Shutdown 之后启动的服务不再监听, runOne 直接返回.
func TestShutdownBeforeStart(t *testing.T) {
	resetServers(t)
	if err := Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runOne(func(app *fiber.App) *fiber.App { return app }, config.WebConf{Name: "late", BodyLimit: config.WebBodyLimit, ServerAddr: "127.0.0.1:0"})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runOne must return after Shutdown")
	}
}

// TestShutdownInFlightConnectionClose 验证停机期间完成的在途请求带 Connection: close (客户端不再复用该连接),
// 且并发的第二次 Shutdown 在自己的 ctx 到期时返回, 不被第一次调用持有的 fasthttp 锁阻塞到排空结束.
func TestShutdownInFlightConnectionClose(t *testing.T) {
	resetServers(t)
	addrs, entered, release, done := startSlowServers(t)
	closeHeader := make(chan bool, 1)
	go func() {
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Get("http://" + addrs[0] + "/slow")
		if err != nil {
			t.Error(err)
			closeHeader <- false
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		closeHeader <- resp.Close
	}()
	<-entered

	first := make(chan error, 1)
	go func() { first <- Shutdown(context.Background()) }()
	// 等第一次 Shutdown 进入排空 (持有 fasthttp 锁等待在途请求).
	time.Sleep(100 * time.Millisecond)
	second := make(chan error, 1)
	begin := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		second <- Shutdown(ctx)
	}()
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("second Shutdown = %v, want deadline exceeded", err)
		}
		if elapsed := time.Since(begin); elapsed > time.Second {
			t.Fatalf("second Shutdown returned after %v", elapsed)
		}
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("second Shutdown blocked beyond its ctx")
	}

	close(release)
	if !<-closeHeader {
		t.Fatal("in-flight response during shutdown must carry Connection: close")
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	<-done
}

// TestShutdownServesAcceptedConnection 验证停机开始时已接入但尚未发出首个请求的连接仍得到完整响应, 并提示关闭.
func TestShutdownServesAcceptedConnection(t *testing.T) {
	resetServers(t)
	addrs, entered, release, done := startSlowServers(t)
	close(release)
	c, err := net.DialTimeout("tcp", addrs[0], time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// 等服务端接入该连接; 否则它留在内核队列中, 随监听关闭而重置.
	time.Sleep(50 * time.Millisecond)
	shut := make(chan error, 1)
	go func() { shut <- Shutdown(context.Background()) }()
	time.Sleep(25 * time.Millisecond)
	if _, err = io.WriteString(c, "GET /slow HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("accepted connection dropped during shutdown: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "done" || !resp.Close {
		t.Fatalf("body=%q close=%v", body, resp.Close)
	}
	<-entered
	if err := <-shut; err != nil {
		t.Fatal(err)
	}
	<-done
}

// TestShutdownServesIdleConnection 验证停机开始时空闲的 keep-alive 连接在宽限期内发出的请求仍得到完整响应, 并提示关闭.
// 立即关闭空闲连接会让正要复用它的客户端收到 EOF, 非幂等请求不会自动重试.
func TestShutdownServesIdleConnection(t *testing.T) {
	resetServers(t)
	addrs, entered, release, done := startSlowServers(t)
	close(release)
	c, err := net.DialTimeout("tcp", addrs[0], time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(c)
	request := func() *http.Response {
		if _, err := io.WriteString(c, "GET /slow HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("connection dropped: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(body) != "done" {
			t.Fatalf("body=%q", body)
		}
		<-entered
		return resp
	}
	if resp := request(); resp.Close {
		t.Fatal("connection must stay open before shutdown")
	}
	shut := make(chan error, 1)
	go func() { shut <- Shutdown(context.Background()) }()
	time.Sleep(25 * time.Millisecond)
	if resp := request(); !resp.Close {
		t.Fatal("response during shutdown must carry Connection: close")
	}
	if err := <-shut; err != nil {
		t.Fatal(err)
	}
	<-done
}
