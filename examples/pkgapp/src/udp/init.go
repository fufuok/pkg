// Package udp 演示自行监听端口的模块: 端口跨重启保持打开, 停机时先停止接入再排空内存队列.
// 默认处理只计数, 复制后把 handle 换成实际业务; 不需要 UDP 时删除本目录、main.go 的注册和 app_conf.udp_addr.
package udp

import (
	"github.com/fufuok/pkgapp/conf"
)

// M 是 UDP 接收模块. 注册在它写入的模块之后, 逆序停止时先于后者排空.
type M struct{}

var srv *server

// Start 同步绑定端口, 失败时拒绝启动; udp_addr 为空时不监听.
func (m *M) Start() error {
	addr := conf.App().AppConf.UDPAddr
	if addr == "" {
		return nil
	}
	s, err := newServer(addr)
	if err != nil {
		return err
	}
	srv = s
	return nil
}

// Runtime 为空操作, 监听地址修改后需要重启.
func (m *M) Runtime() error {
	return nil
}

// Stop 停止接入并排空队列. 超时返回错误, pkg 记录后继续停止其余模块.
func (m *M) Stop() error {
	if srv == nil {
		return nil
	}
	return srv.stop(stopTimeout)
}

// GetStats 返回本进程的接收统计, 未监听时全为 0.
func GetStats() Stats {
	if srv == nil {
		return Stats{}
	}
	return srv.stats()
}
