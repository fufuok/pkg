package master

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fufuok/pkg/assert"
)

// funcPipeline 在 Stop 中执行回调, 用于观察停机时刻的状态或模拟卡住的 Stop.
type funcPipeline struct {
	onStop func()
}

func (p *funcPipeline) Start() error   { return nil }
func (p *funcPipeline) Runtime() error { return nil }
func (p *funcPipeline) Stop() error {
	if p.onStop != nil {
		p.onStop()
	}
	return nil
}

// stubExit 替换进程退出入口, 返回接收退出码的通道.
func stubExit(t *testing.T) <-chan int {
	t.Helper()
	codes := make(chan int, 1)
	exitProcess = func(code int) { codes <- code }
	return codes
}

// waitCleanupDone 等待 g 上的业务清理完成, 防止后台 Stop 在测试恢复全局状态后继续运行.
func waitCleanupDone(t *testing.T, g *reloadGate) {
	t.Helper()
	waitCondition(t, func() bool {
		g.mu.Lock()
		cleaned := g.cleaned
		g.mu.Unlock()
		if cleaned == nil {
			return false
		}
		select {
		case <-cleaned:
			return true
		default:
			return false
		}
	}, "pipeline cleanup")
}

// TestRestartProcessStopsBeforeExit 验证 restart 动作先逆序执行 Pipeline.Stop, 再以退出码 0 退出.
func TestRestartProcessStopsBeforeExit(t *testing.T) {
	preserveMasterPackageState(t)
	var events []string
	mainPipelines = []Pipeline{
		&recordingPipeline{name: "a", events: &events},
		&recordingPipeline{name: "b", events: &events},
	}
	currentGate.Store(newReloadGate())
	codes := stubExit(t)
	restartProcess()
	assert.Equal(t, 0, <-codes)
	assert.Equal(t, []string{"stop:b", "stop:a"}, events)
}

// TestRestartProcessStopTimeout 验证 Stop 卡住时在 restartStopTimeout 后仍退出.
func TestRestartProcessStopTimeout(t *testing.T) {
	preserveMasterPackageState(t)
	release := make(chan struct{})
	mainPipelines = []Pipeline{&funcPipeline{onStop: func() { <-release }}}
	g := newReloadGate()
	currentGate.Store(g)
	restartStopTimeout = 50 * time.Millisecond
	codes := stubExit(t)
	start := time.Now()
	restartProcess()
	assert.Equal(t, 0, <-codes)
	assert.True(t, time.Since(start) >= restartStopTimeout)
	close(release)
	waitCleanupDone(t, g)
}

// TestSchedulerRestartCancelsRemoteBeforeStop 以真实 scheduler 接线验证 restart 先取消远端拉取, 再 Stop, 最后退出.
func TestSchedulerRestartCancelsRemoteBeforeStop(t *testing.T) {
	cfg := prepareMasterConfig(t)
	cfg.SYSConf.WatcherIntervalDuration = 5 * time.Millisecond
	pinStopWait(t, time.Minute)
	reloadChan, restartChan = make(chan bool), make(chan bool)
	// 先等 watcher 跑过一个真实周期 (其启动阶段的全局写入已完成), 避免与测试收尾的状态恢复竞争.
	cycled := make(chan struct{})
	var once sync.Once
	Watcher{Key: "restart-probe", Always: true, Func: func() { once.Do(func() { close(cycled) }) }}.Start()
	firstCtx := make(chan context.Context, 1)
	remotePipelines = []ContextFunc{func(ctx context.Context) {
		select {
		case firstCtx <- ctx:
		default:
		}
		<-ctx.Done()
		runtime.Goexit() // 跳过 startRemotePipelines 末尾的日志, 避免与后续替换全局 logger 的用例竞争.
	}}
	var canceledAtStop atomic.Bool
	var remote context.Context
	mainPipelines = []Pipeline{&funcPipeline{onStop: func() { canceledAtStop.Store(remote.Err() != nil) }}}
	codes := stubExit(t)
	g := newReloadGate()
	currentGate.Store(g)
	done := make(chan struct{})
	go func() {
		defer close(done)
		mainScheduler(g)
	}()
	remote = <-firstCtx
	waitClosed(t, cycled, "first watcher cycle")
	restartChan <- true
	assert.Equal(t, 0, <-codes)
	assert.True(t, canceledAtStop.Load(), "remote fetch must be canceled before Stop")
	waitClosed(t, done, "scheduler exit")
}

// prepareBinary 建立主程序文件与基线, 返回写入新内容的函数.
func prepareBinary(t *testing.T) func(string) {
	t.Helper()
	mainFile = filepath.Join(t.TempDir(), "app")
	assert.Nil(t, os.WriteFile(mainFile, []byte("v1"), 0o600))
	watcherMD5.Store(MainWatcherKey, MD5Files(mainFile))
	return func(content string) {
		assert.Nil(t, os.WriteFile(mainFile, []byte(content), 0o600))
	}
}

// TestMainWatcherDefersDuringInstall 验证安装轮次进行中不推进基线、不执行动作, 每轮只记录一次; 轮次结束后再处理.
func TestMainWatcherDefersDuringInstall(t *testing.T) {
	preserveMasterPackageState(t)
	write := prepareBinary(t)
	debInstall = newDebInstaller("test-pkg", func() debTarget { return debTarget{} })
	debInstall.mu.Lock()
	debInstall.active, debInstall.activeRound = true, 7
	debInstall.mu.Unlock()
	baseline, _ := watcherMD5.Load(MainWatcherKey)

	write("v2")
	for range 2 {
		assert.False(t, mainWatcher())
		assertMasterNoSignal(t, restartChan, "deferred binary change")
		got, _ := watcherMD5.Load(MainWatcherKey)
		assert.Equal(t, baseline, got)
	}
	assert.Equal(t, uint64(7), binaryDeferRound)

	debInstall.mu.Lock()
	debInstall.active = false
	debInstall.mu.Unlock()
	assert.True(t, mainWatcher())
	waitMasterSignal(t, restartChan, "binary change after install round")
	got, _ := watcherMD5.Load(MainWatcherKey)
	assert.Equal(t, MD5Files(mainFile), got)
}

// TestDebInstallerBusy 验证 busy 覆盖补试等待; pause 让等待提前结束后不再 busy.
func TestDebInstallerBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u, f := newDebFixture(t)
		_, busy := u.busy()
		assert.False(t, busy)
		f.installFailures = 2
		u.publish()
		synctest.Wait()
		round, busy := u.busy()
		assert.True(t, busy, "retry wait must be busy")
		assert.Equal(t, uint64(1), round)
		u.pause()
		synctest.Wait()
		_, busy = u.busy()
		assert.False(t, busy)
	})
}

// TestDebInstallerBusyWhileCommandRuns 验证 stop 不取消运行中的命令, 命令结束前仍 busy.
func TestDebInstallerBusyWhileCommandRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u, f := newDebFixture(t)
		release := make(chan struct{})
		f.hook = func(stage string) {
			if stage == "update" {
				<-release
			}
		}
		u.publish()
		synctest.Wait()
		_, busy := u.busy()
		assert.True(t, busy)
		u.stop()
		synctest.Wait()
		_, busy = u.busy()
		assert.True(t, busy, "running command must keep the round busy")
		close(release)
		synctest.Wait()
		_, busy = u.busy()
		assert.False(t, busy)
	})
}
