//go:build !linux

package xdaemon

import "os"

// listenerKeeper 在非 Linux 平台不保管监听.
type listenerKeeper struct{}

// newListenerKeeper 在非 Linux 平台返回空的保管者.
func newListenerKeeper() *listenerKeeper { return nil }

// attach 在非 Linux 平台不附加任何内容.
func (*listenerKeeper) attach() (env []string, files []*os.File, detach func() (started bool)) {
	return nil, nil, func() bool { return false }
}
