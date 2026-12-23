package master

import (
	"flag"
	"fmt"
	"log"
	"runtime"

	"github.com/fufuok/pkg/graceful"
	"github.com/fufuok/pkg/utils"
	"github.com/fufuok/pkg/xdaemon"

	"github.com/fufuok/pkg/common"
	"github.com/fufuok/pkg/config"
	"github.com/fufuok/pkg/logger"
)

var (
	// FlagParser 可由 App 指定自定义的 flag
	FlagParser = flagParse

	Daemon  bool
	Version bool
)

func flagParse() {
	flag.StringVar(&config.RootPath, "p", config.DefaultRootPath, "程序启动目录(可选)")
	flag.StringVar(&config.ConfigFile, "c", config.ConfigFile, "主配置文件绝对路径(可选)")
	flag.BoolVar(&config.Debug, "debug", config.Debug, "开发者调试模式, 控制台 Debug 日志")
	flag.BoolVar(&Daemon, "d", Daemon, "启动后台守护进程")
	flag.BoolVar(&Version, "v", Version, "版本信息")
	flag.Parse()
}

// Main 带默认命令行参数启动
func Main() {
	FlagParser()

	if Version {
		fmt.Println(">>>", config.AppName, config.Version, config.GoVersion)
		fmt.Println(">>>", config.GitCommit)
		return
	}

	Run()
}

// Run 在启动 daemon 和业务前固定应用时区, 再运行完整程序生命周期.
func Run() {
	if err := common.InitTimeLocation(); err != nil {
		log.Fatalln("Failed to initialize application time location:", err)
	}
	if Daemon && !config.Debug {
		xdaemon.NewDaemon(config.LogDaemon).Run()
	}

	// 配置与当前值相同时不调用设置, 保留运行时可能启用的自动更新.
	applyGOMAXPROCS(config.DefaultGOMAXPROCS)

	Start()
	defer Stop()

	utils.WaitSignal()
}

// applyGOMAXPROCS 在正数配置不同于当前值时设置运行时, 返回是否执行设置.
//
// Go 1.25 起任何 runtime.GOMAXPROCS(n>0) 调用, 即使值不变, 都会关闭运行时随 cgroup CPU 限额
// 变化的自动更新, 因此与当前值相同时跳过. 非正数不覆盖; 真正设置后不再自动跟随配额变化.
func applyGOMAXPROCS(n int) bool {
	if n <= 0 || n == runtime.GOMAXPROCS(0) {
		return false
	}
	runtime.GOMAXPROCS(n)
	return true
}

// Start 在任何 Pipeline 创建后台任务前固定时区, 也支持不经 Main/Run 的直接启动.
func Start() {
	if err := common.InitTimeLocation(); err != nil {
		log.Fatalln("Failed to initialize application time location:", err)
	}
	registerCommonFuncs()
	registerPipeline()
	startConfigPipeline()
	loadBinaryChangeAction()
	// 必须在业务创建监听之前: 取回或释放上一个 worker 留在守护进程中的监听.
	graceful.Setup(binaryChangeActionValue == binaryChangeGraceful)
	startPipeline()
	go graceful.Settle()
}

// Stop 取消安装器的本地等待后退出业务, 不等待或强杀已运行的包管理命令.
// 关闭业务前先停止 watcher 的后续周期并等待在途的配置重载与 Runtime 结束 (上限 stopWaitTimeout, 超时告警后继续),
// 避免 Runtime 使用已关闭的资源; 在 Pipeline.Runtime 内同步调用 Stop 时不等待自身所在周期, 该周期其余 Runtime 跳过.
// 启动后多次或并发调用时, 业务清理只执行一次, 其余调用等待清理完成后返回. 之后 scheduler 退出并取消远端拉取任务.
// 未经 Start 启动 scheduler 时保持原行为: 每次调用都逆序执行 Pipeline.Stop.
// 端口保持启用时, 停止业务之前先声明计划内退出, 使启动后不久的重启也保留监听.
func Stop() {
	graceful.Handover()
	debInstall.stop()
	g := currentGate.Load()
	if g == nil {
		stopPipeline()
		return
	}
	self, _ := utils.GoroutineID()
	if !g.requestStop(self, stopWaitTimeout) {
		logger.Warn().Dur("timeout", stopWaitTimeout).Msg("Stop timed out waiting for runtime pipeline")
	}
	first, wait := g.claimCleanup(self)
	if !first {
		// 已有 Stop 负责清理: 等它完成后返回 (清理内部重入时 wait 为 nil, 直接返回).
		if wait != nil {
			<-wait
		}
		return
	}
	defer g.finishCleanup()
	stopPipeline()
}
