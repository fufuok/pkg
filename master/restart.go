package master

import (
	"os"
	"time"

	"github.com/fufuok/pkg/config"
	"github.com/fufuok/pkg/logger"
)

var (
	// restartStopTimeout 是 restart 动作 (二进制变化或 RestartMain) 退出前等待 Stop 的上限. 包内测试可缩短.
	restartStopTimeout = 25 * time.Second

	// exitProcess 是 restart 动作的进程退出入口, 包内测试替换为记录函数.
	exitProcess = os.Exit

	// binaryDeferRound 是最近一次记录"安装期间延后二进制动作"日志的安装轮次, 保证每轮只记录一次; 仅 watcher 协程读写.
	binaryDeferRound uint64
)

// restartProcess 执行 restart 动作: 执行 Stop 排空业务, 最多等待 restartStopTimeout, 然后以退出码 0 退出, 由守护进程重拉.
// 调用方 (scheduler) 须已取消远端拉取任务. Stop 等待的 watcher 周期在发出重启信号后即结束, 不会互相等待.
func restartProcess() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		Stop()
	}()
	timer := time.NewTimer(restartStopTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		logger.Error().Dur("timeout", restartStopTimeout).Msg("Stop timed out before restart")
	}
	exitProcess(0)
}

// deferBinaryChange 报告进程内安装轮次是否进行中 (含随机等待、命令执行与补试等待). 此时应延后二进制变化动作:
// 新进程不续装, 在 dpkg 配置阶段或补试前重启会让软件包停留在半配置状态. 每轮只记录一次日志.
func deferBinaryChange() bool {
	round, busy := debInstall.busy()
	if busy && round != binaryDeferRound {
		binaryDeferRound = round
		logger.Warn().Uint64("round", round).Str("deb_version", config.DebVersion).
			Msg("Binary change deferred during package installation")
	}
	return busy
}
