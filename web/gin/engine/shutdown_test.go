package engine

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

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
	setup := func(app *gin.Engine) *gin.Engine {
		app.GET("/slow", func(c *gin.Context) {
			entered <- struct{}{}
			<-release
			c.String(http.StatusOK, "done")
		})
		return app
	}
	go func() {
		defer close(done)
		if err := runOne(setup, config.WebConf{Name: "shutdown-test", ServerAddr: "127.0.0.1:0,127.0.0.1:0"}, "grp"); err != nil {
			t.Error(err)
		}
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

// get 发起请求并返回响应体.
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

// TestShutdownWaitsInFlight 验证 Shutdown 等在途请求完成后返回, 全部服务器停止, runOne 正常返回而不退出进程.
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
		_ = runOne(func(app *gin.Engine) *gin.Engine { return app }, config.WebConf{Name: "late", ServerAddr: "127.0.0.1:0"})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runOne must return after Shutdown")
	}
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

// TestShutdownHTTPS 验证 HTTPS 监听停机后 runOne 正常返回; 误把监听关闭当作服务错误会直接退出测试进程.
func TestShutdownHTTPS(t *testing.T) {
	resetServers(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	cert, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile := filepath.Join(t.TempDir(), "cert.pem"), filepath.Join(t.TempDir(), "key.pem")
	for file, block := range map[string]*pem.Block{certFile: {Type: "CERTIFICATE", Bytes: cert}, keyFile: {Type: "PRIVATE KEY", Bytes: keyDER}} {
		if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = runOne(func(app *gin.Engine) *gin.Engine {
			app.GET("/", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
			return app
		}, config.WebConf{Name: "https", ServerHttpsAddr: "127.0.0.1:0", CertFile: certFile, KeyFile: keyFile})
	}()
	for len(servers.Listeners()) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	pool := x509.NewCertPool()
	parsed, err := x509.ParseCertificate(cert)
	if err != nil {
		t.Fatal(err)
	}
	pool.AddCert(parsed)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	resp, err := client.Get("https://" + servers.Listeners()[0].Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if err := Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runOne did not return after Shutdown")
	}
}
