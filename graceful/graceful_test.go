package graceful

import (
	"net"
	"testing"

	"github.com/fufuok/pkg/assert"
)

// TestHoldKey 验证只有固定端口的同族地址参与保管, 标识区分 network.
func TestHoldKey(t *testing.T) {
	for _, tc := range []struct{ family, network, addr, want string }{
		{"tcp", "tcp", ":8080", "tcp::8080"},
		{"tcp", "tcp4", "0.0.0.0:http", "tcp4:0.0.0.0:http"},
		{"udp", "udp", "[::1]:53", "udp:[::1]:53"},
		{"tcp", "tcp", "127.0.0.1:0", ""},
		{"tcp", "tcp", ":", ""},
		{"tcp", "tcp", "8080", ""},
		{"tcp", "udp", ":53", ""},
		{"tcp", "unix", "/tmp/a.sock", ""},
		{"udp", "tcp", ":8080", ""},
	} {
		assert.Equal(t, tc.want, holdKey(tc.family, tc.network, tc.addr), tc.network, tc.addr)
	}
}

// TestPlainListen 验证没有守护进程时等同普通监听, 全部辅助函数为空操作.
func TestPlainListen(t *testing.T) {
	Setup(true)
	defer Setup(false)
	ln, err := Listen("tcp", "127.0.0.1:0")
	assert.Nil(t, err)
	addr := ln.Addr().String()
	_, ok := ln.(*net.TCPListener)
	assert.True(t, ok)
	_, err = Listen("tcp", addr)
	assert.NotNil(t, err, "address in use must be reported")
	assert.Nil(t, ln.Close())
	ln, err = Listen("tcp", addr)
	assert.Nil(t, err)
	assert.Nil(t, ln.Close())
	Release("tcp", addr)
	Settle()

	conns, err := ListenPacketGroup("udp", "127.0.0.1:0", 1, nil)
	assert.Nil(t, err)
	assert.Equal(t, 1, len(conns))
	assert.Nil(t, conns[0].Close())
	_, err = ListenPacketGroup("udp", "127.0.0.1:0", 0, nil)
	assert.NotNil(t, err)
	_, err = ListenPacketGroup("tcp", "127.0.0.1:0", 1, nil)
	assert.NotNil(t, err)
}
