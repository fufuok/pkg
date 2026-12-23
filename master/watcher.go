package master

import (
	"log"
	"strings"
	"time"

	"github.com/fufuok/cache/xsync"
	"github.com/fufuok/pkg/utils"
	"github.com/fufuok/pkg/xhash"

	"github.com/fufuok/pkg/common"
	"github.com/fufuok/pkg/config"
	"github.com/fufuok/pkg/json"
	"github.com/fufuok/pkg/logger"
)

var (
	// ConfigModTime 公共配置文件集最后修改时间
	ConfigModTime time.Time

	// ConfigLoadTime 配置文件最后加载时间
	ConfigLoadTime time.Time

	// watchers 自助添加的文件变化监控器
	watchers = xsync.NewMap[string, Watcher]()

	// 存放监控器标识和对应的 MD5
	watcherMD5 = xsync.NewMap[string, string]()

	isRuntime bool
	mainFile  string

	// MainWatcherKey 主程序二进制和配置文件监控器标识
	MainWatcherKey     = "__PKG_MAIN_BIN_WATCHER__"
	MainWatcherConfKey = "__PKG_MAIN_CONFIG_WATCHER__"

	// 待监控内容变化的额外文件列表
	extraWatcherFiles []string
	// 加载失败后即使文件恢复旧内容, 仍需重新加载以恢复安装授权.
	watcherConfigDirty bool
)

// Watcher 文件变化监控器
type Watcher struct {
	// 监控器标识
	Key string

	// 待监控的文件列表
	Files []string

	// 文件列表中文件内容变化时执行
	Func func()

	// 始终执行, 不关注文件内容是否变化
	Always bool

	// 基于文件内容是否变化的标记生成函数, 默认为: MD5Files
	HashGenerator func(...string) string
}

func (w Watcher) Start() {
	if w.Key == "" || w.Func == nil {
		return
	}

	if w.HashGenerator == nil {
		w.HashGenerator = MD5Files
	}

	md5 := w.HashGenerator(w.Files...)
	watcherMD5.Store(w.Key, md5)
	watchers.Store(w.Key, w)
	if isRuntime {
		logger.Warn().Str("key", w.Key).Strs("files", w.Files).Msg("Watcher started")
	}
}

func (w Watcher) Stop() {
	if w.Key == "" {
		return
	}
	watchers.Delete(w.Key)
	watcherMD5.Delete(w.Key)
	if isRuntime {
		logger.Warn().Str("key", w.Key).Strs("files", w.Files).Msg("Watcher stopped")
	}
}

// initWatcher 建立主程序和配置文件的监控基线, 并启动受 g 约束的 watcher.
func initWatcher(g *reloadGate) {
	mainFile = utils.Executable(true)
	if mainFile == "" {
		log.Fatalln("Failed to initialize Watcher: missing executable", "\nbye.")
	}

	isRuntime = true
	md5Main := MD5Files(mainFile)
	md5Conf, confFiles := MD5ConfigFiles()
	ConfigModTime = common.GTimeNow()
	watcherMD5.Store(MainWatcherKey, md5Main)
	watcherMD5.Store(MainWatcherConfKey, md5Conf)

	logger.Warn().Str("main", mainFile).Str(config.DebName, config.DebVersion).Msg("Watching")
	logger.Warn().Strs("configs", confFiles).Msg("Watching")
	logger.Warn().RawJSON("data", json.MustJSON(config.Config().NodeConf.NodeInfo)).Msg("Node info updated")

	var keys []string
	watchers.Range(func(key string, _ Watcher) bool {
		keys = append(keys, key)
		return true
	})
	if len(keys) > 0 {
		logger.Warn().Strs("keys", keys).Msg("Watching")
	}

	go startWatcher(g)
}

// startWatcher 监听程序二进制变化(重启)和配置文件(热加载), 直到 g 停机.
// 每个检查周期都在 g 的 begin/end 之间执行, Stop 据此等待在途的 LoadConfig 和 Runtime 结束后再关闭业务.
func startWatcher(g *reloadGate) {
	cfg := config.Config().SYSConf
	interval := cfg.WatcherIntervalDuration
	logger.Warn().Int("count", watchers.Size()+2).Str("interval", interval.String()).Msg("Watching")

	ConfigLoadTime = common.GTimeNow()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// watcher 始终在本 goroutine 执行周期, ID 只取一次, 供 Stop 识别 Runtime 内的重入调用.
	owner, _ := utils.GoroutineID()
	for {
		select {
		case <-g.quit:
			return
		case <-ticker.C:
		}
		// 停机后不再开始新周期.
		if !g.begin(owner) {
			return
		}
		func() {
			defer g.end()
			watchOnce(g, ticker, &interval)
		}()
	}
}

// watchOnce 执行一次检查周期: 二进制变化, 应用监控器, 配置变化及重载后的 Runtime.
// 二进制变化需重启, 配置未变化或加载失败, 配置要求重启, 以及周期内已请求停机时提前结束本周期.
// interval 随新配置的监控周期更新并重置 ticker.
func watchOnce(g *reloadGate, ticker *time.Ticker, interval *time.Duration) {
	if c := mainWatcher(); c {
		return
	}

	appWatcher()

	if c := configWatcher(); c {
		return
	}

	// 第一时间加载新配置
	runtimeConfigPipeline()
	if g.stopping() {
		// Runtime 内重入 Stop 或外部 Stop 正在等待: 不再重启或继续重载.
		return
	}
	cfg := config.Config().SYSConf

	if c := checkUpgradeOrRestart(cfg); c {
		return
	}

	runtimePipeline()
	if g.stopping() {
		return
	}
	ConfigLoadTime = common.GTimeNow()

	// 更新配置文件监控周期
	if *interval != cfg.WatcherIntervalDuration {
		*interval = cfg.WatcherIntervalDuration
		ticker.Reset(*interval)
		logger.Warn().Str("interval", interval.String()).Msg("Main watcher interval updated")
	}

	// 最终的配置列表和 MD5
	_, confFiles := MD5ConfigFiles()
	logger.Warn().Str("deb_version", config.DebVersion).Msg(">>>>>>> Reload config <<<<<<<")
	logger.Warn().Strs("configs", confFiles).Msg("Watching")
	logger.Warn().RawJSON("data", json.MustJSON(config.Config().NodeConf.NodeInfo)).Msg("Node info updated")
	logger.Warn().Int("count", watchers.Size()+2).Str("interval", interval.String()).Msg("Watching")
	// 最后一次停机检查之后仍有文件 MD5 与日志 I/O; 期间 Stop 等待超时会使 scheduler 先退出, 发送须可随 quit 放弃.
	notifyScheduler(reloadChan)
}

// mainWatcher 检查主程序二进制变化并执行已固定的动作.
// 安装轮次进行中时不推进基线也不执行动作 (同周期配置处理照常), 轮次结束后的首个周期再处理.
// 执行动作前先推进hash基线, 确保ignore或信号发送失败不会在每个周期重复处理同一变化.
func mainWatcher() (needContinue bool) {
	md5New := MD5Files(mainFile)
	md5Main, _ := watcherMD5.Load(MainWatcherKey)
	if md5New == md5Main || deferBinaryChange() {
		return
	}
	watcherMD5.Store(MainWatcherKey, md5New)
	return handleBinaryChange(binaryChangeActionValue)
}

// 运行应用自助添加的监控器
func appWatcher() {
	watchers.Range(func(k string, w Watcher) bool {
		md5New := w.HashGenerator(w.Files...)
		md5Old, _ := watcherMD5.LoadAndStore(k, md5New)
		if w.Always || md5New != md5Old {
			utils.SafeGo(w.Func)
		}
		return true
	})
}

// configWatcher 仅在加载成功后消费本次检查的基线, 并在业务Runtime前发布最新目标.
func configWatcher() (needContinue bool) {
	// 系统配置检查和重载
	md5New, _ := MD5ConfigFiles()
	md5Conf, _ := watcherMD5.Load(MainWatcherConfKey)
	if md5New == md5Conf && !watcherConfigDirty {
		return true
	}
	ConfigModTime = common.GTimeNow()

	// 任意配置文件变化, 热加载所有配置
	if err := config.LoadConfig(); err != nil {
		watcherConfigDirty = true
		debInstall.pause()
		logger.Error().Err(err).Msg("Failed to reload config")
		return true
	}
	watcherConfigDirty = false
	watcherMD5.Store(MainWatcherConfKey, md5New)
	debInstall.publish()
	return false
}

// checkUpgradeOrRestart 保留既有显式重启行为; 安装由configWatcher发布, 不参与重启决策.
func checkUpgradeOrRestart(cfg config.SYSConf) (needContinue bool) {
	// 重启程序指令
	if cfg.RestartMain {
		logger.Warn().Str("deb_version", config.DebVersion).Msg(">>>>>>> Restart main(config) <<<<<<<")
		notifyScheduler(restartChan)
		return true
	}
	return
}

// SetExtraWatcherFiles 设置额外的文件到内容变化监控列表
func SetExtraWatcherFiles(confFile ...string) {
	extraWatcherFiles = confFile
}

// MD5ConfigFiles 配置文件 MD5, 有变化时重载系统配置项
func MD5ConfigFiles() (md5 string, confFiles []string) {
	confFiles = append(confFiles, config.ConfigFile, config.WhitelistConfigFile, config.BlacklistConfigFile)
	confFiles = append(confFiles, config.GetEnvFiles()...)
	confFiles = append(confFiles, extraWatcherFiles...)
	if config.NodeInfoFile != "" {
		confFiles = append(confFiles, config.NodeInfoFile)
	}
	md5 = MD5Files(confFiles...)
	return
}

// MD5Files 文件 MD5
func MD5Files(files ...string) (md5 string) {
	var builder strings.Builder
	for _, f := range files {
		builder.WriteString(xhash.MustMD5Sum(f))
	}
	md5 = xhash.MD5Hex(builder.String())
	return
}
