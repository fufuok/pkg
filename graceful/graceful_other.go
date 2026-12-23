//go:build !linux

package graceful

import (
	"net"
	"syscall"

	"github.com/fufuok/pkg/logger"
)

// holding 在非 Linux 平台没有状态: 监听按普通方式创建, 不跨重启保持.
type holding struct{}

// setup 只在启用时提示当前平台不支持.
func (holding) setup(enable bool) {
	if enable {
		logger.Warn().Msg("Listener holding unavailable, ports will be closed during restart")
	}
}

func (holding) active() bool                        { return false }
func (holding) pending() int                        { return 0 }
func (holding) trim() bool                          { return false }
func (holding) commit()                             {}
func (holding) keepAll()                            {}
func (holding) hold(string, []syscall.Conn)         {}
func (holding) drop(string)                         {}
func (holding) takeListener(string) net.Listener    { return nil }
func (holding) takePackets(string) []net.PacketConn { return nil }
