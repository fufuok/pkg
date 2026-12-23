package engine

import (
	"bufio"
	"io"
	"net"
	"net/http"
)

// drainHandler 让停机期间写出的响应带 Connection: close, 客户端用完即关, 不再复用即将关闭的连接; HTTP/2 由标准库
// 据此发送 GOAWAY. 在写响应头时才判断, 因此也覆盖停机前进入、停机期间才返回的请求.
func drainHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dw := &drainWriter{w}
		if p, ok := w.(http.Pusher); ok {
			// 仅 HTTP/2 支持推送. 单独包装, 使 gin 在 HTTP/1 下仍得到 nil 的 Pusher.
			next.ServeHTTP(drainPusher{dw, p}, r)
			return
		}
		next.ServeHTTP(dw, r)
	})
}

// drainWriter 包装 net/http 的响应. gin 写正文前总会先调用 WriteHeader, 因此只需拦截这一处,
// 其余方法转发 gin.ResponseWriter 会断言的可选接口.
type drainWriter struct {
	http.ResponseWriter
}

// drainPusher 在 drainWriter 之外转发 http.Pusher.
type drainPusher struct {
	*drainWriter
	http.Pusher
}

// WriteHeader 在停机期间加 Connection: close. 1xx 不是最终响应, 不处理.
func (w *drainWriter) WriteHeader(code int) {
	if code >= http.StatusOK && servers.Draining() {
		w.Header().Set("Connection", "close")
	}
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap 供 http.ResponseController 取得底层实现.
func (w *drainWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// WriteString 转发 io.StringWriter, 避免字符串正文多一次复制.
func (w *drainWriter) WriteString(s string) (int, error) { return io.WriteString(w.ResponseWriter, s) }

// Flush 转发 http.Flusher.
func (w *drainWriter) Flush() { w.ResponseWriter.(http.Flusher).Flush() }

// Hijack 转发 http.Hijacker. HTTP/2 不支持, 与直接使用 gin 一样 panic.
func (w *drainWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.ResponseWriter.(http.Hijacker).Hijack()
}

// CloseNotify 转发 http.CloseNotifier, 该接口已废弃, 但 gin.ResponseWriter 仍要求实现.
func (w *drainWriter) CloseNotify() <-chan bool {
	return w.ResponseWriter.(http.CloseNotifier).CloseNotify() //nolint:staticcheck // 见上.
}
