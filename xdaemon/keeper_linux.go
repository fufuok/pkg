//go:build linux

package xdaemon

import (
	"fmt"
	"log"
	"os"

	"github.com/fufuok/pkg/internal/holder"
)

// listenerKeeper 在 worker 重启之间保管其监听 socket.
type listenerKeeper struct {
	h *holder.Holder
}

// newListenerKeeper 创建保管者, 每个守护进程一个.
func newListenerKeeper() *listenerKeeper {
	return &listenerKeeper{h: holder.New(func(format string, args ...any) {
		log.Printf("%d : %s", os.Getpid(), fmt.Sprintf(format, args...))
	})}
}

// attach 为即将启动的 worker 创建控制通道, 返回附加的环境变量与文件, 以及 worker 退出 (或启动失败) 后的收尾函数,
// 后者返回 worker 是否声明过启动成功. 创建失败只影响监听保管, worker 照常启动.
func (k *listenerKeeper) attach() (env []string, files []*os.File, detach func() (started bool)) {
	if k == nil {
		return nil, nil, func() bool { return false }
	}
	s, child, err := k.h.Attach()
	if err != nil {
		log.Println(os.Getpid(), "listener holding disabled for this worker:", err)
		return nil, nil, func() bool { return false }
	}
	return []string{fmt.Sprintf("%s=%d", holder.EnvFD, holder.ControlFD)}, []*os.File{child}, s.Close
}
