package engine

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// TestShutdownClosesInFlightConnection 验证停机前已进入、停机宽限期内才返回的请求也提示关闭连接.
// 否则客户端会把连接放回空闲池, 随后复用时恰好遇到关闭.
func TestShutdownClosesInFlightConnection(t *testing.T) {
	resetServers(t)
	addrs, entered, release, done := startSlowServers(t)
	closed := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + addrs[0] + "/slow")
		if err == nil {
			_ = resp.Body.Close()
			if !resp.Close {
				err = fmt.Errorf("in-flight response must carry Connection: close")
			}
		}
		closed <- err
	}()
	<-entered
	shut := make(chan error, 1)
	go func() { shut <- Shutdown(context.Background()) }()
	time.Sleep(25 * time.Millisecond)
	close(release)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if err := <-shut; err != nil {
		t.Fatal(err)
	}
	<-done
}

// TestDrainWriterKeepsCapabilities 以真实 HTTP/1 与 HTTP/2 连接验证包装后 gin 的可选能力不变: 流式写出, 写期限,
// 接管连接, 以及只在 HTTP/2 下可用的推送.
func TestDrainWriterKeepsCapabilities(t *testing.T) {
	resetServers(t)
	gin.SetMode(gin.ReleaseMode)
	app := gin.New()
	app.GET("/stream", func(c *gin.Context) {
		if err := http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
			t.Error(err)
		}
		_ = c.Writer.CloseNotify()
		_, _ = c.Writer.WriteString(fmt.Sprintf("push=%v;", c.Writer.Pusher() != nil))
		c.Writer.Flush()
		<-c.Request.Context().Done()
	})
	app.GET("/hijack", func(c *gin.Context) {
		conn, _, err := c.Writer.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\nraw")
		_ = conn.Close()
	})
	srv := httptest.NewUnstartedServer(drainHandler(app))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	for proto, h2 := range map[string]bool{"HTTP/1.1": false, "HTTP/2.0": true} {
		tr := srv.Client().Transport.(*http.Transport).Clone()
		if !h2 {
			tr.ForceAttemptHTTP2, tr.TLSClientConfig.NextProtos = false, []string{"http/1.1"}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/stream", nil)
		resp, err := (&http.Client{Transport: tr}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		// 处理函数此时仍未返回, 能读到内容说明 Flush 生效.
		got, err := bufio.NewReader(resp.Body).ReadString(';')
		if want := fmt.Sprintf("push=%v;", h2); err != nil || got != want || resp.Proto != proto {
			t.Errorf("%s: body=%q proto=%s err=%v, want %q", proto, got, resp.Proto, err, want)
		}
		cancel()
		_ = resp.Body.Close()
		tr.CloseIdleConnections()
	}

	conn, err := tls.Dial("tcp", strings.TrimPrefix(srv.URL, "https://"), &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // 本机测试证书.
	if err != nil {
		t.Fatal(err)
	}
	defer func(c net.Conn) { _ = c.Close() }(conn)
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, "GET /hijack HTTP/1.1\r\nHost: x\r\n\r\n")
	if got, _ := io.ReadAll(conn); !strings.HasSuffix(string(got), "\r\n\r\nraw") {
		t.Fatalf("hijacked response = %q", got)
	}
}
