package config

import (
	"cmp"
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/fufuok/pkg/conv"
	"github.com/fufuok/pkg/xcrypto"
	"github.com/fufuok/pkg/xfile"

	"github.com/fufuok/pkg/json"
)

var (
	// AlarmOn 全局报警开关 (区别是否被排除报警, 如测试节点)
	AlarmOn atomic.Bool

	// Whitelist 接口 IP 白名单配置 (兼容旧直接访问; 并发热路径请优先使用 WhitelistSnapshot)
	Whitelist map[*net.IPNet]int64

	// Blacklist 接口 IP 黑名单配置 (兼容旧直接访问; 并发热路径请优先使用 BlacklistSnapshot)
	Blacklist map[*net.IPNet]int64

	whitelistSnap atomic.Pointer[map[*net.IPNet]int64]
	blacklistSnap atomic.Pointer[map[*net.IPNet]int64]
	testerMode    atomic.Bool

	// 全局配置项
	mainConf atomic.Pointer[MainConf]
)

// WhitelistSnapshot 并发安全地获取最新 IP 白名单快照.
// 生产运行期通过原子指针无锁读取, 消除与 LoadConfig 热重载之间的并发读写竞争;
// 未加载主配置或处于 InitTester 测试环境时回退读取 Whitelist 变量, 兼容单测直接赋值.
// 返回的 map 为所有调用方共享的只读快照, 不得原地增删改; 需要调整时应复制后自行使用, 否则与并发读者产生数据竞争.
func WhitelistSnapshot() map[*net.IPNet]int64 {
	if p := whitelistSnap.Load(); p != nil && !testerMode.Load() {
		return *p
	}
	return Whitelist
}

// BlacklistSnapshot 并发安全地获取最新 IP 黑名单快照.
// 生产运行期通过原子指针无锁读取, 消除与 LoadConfig 热重载之间的并发读写竞争;
// 未加载主配置或处于 InitTester 测试环境时回退读取 Blacklist 变量, 兼容单测直接赋值.
// 返回的 map 为所有调用方共享的只读快照, 不得原地增删改; 需要调整时应复制后自行使用, 否则与并发读者产生数据竞争.
func BlacklistSnapshot() map[*net.IPNet]int64 {
	if p := blacklistSnap.Load(); p != nil && !testerMode.Load() {
		return *p
	}
	return Blacklist
}

// MainConf 接口配置
type MainConf struct {
	SYSConf       SYSConf   `json:"sys_conf"`
	MainConf      FilesConf `json:"main_conf"`
	LogConf       LogConf   `json:"log_conf"`
	NodeConf      NodeConf  `json:"node_conf"`
	WebConf       WebConf   `json:"web_conf"`
	Whitelist     []string  `json:"whitelist"`
	Blacklist     []string  `json:"blacklist"`
	WhitelistConf FilesConf `json:"whitelist_conf"`
	BlacklistConf FilesConf `json:"blacklist_conf"`
}

// SYSConf 主配置, 变量意义见配置文件中的描述及 default.go 中的默认值
type SYSConf struct {
	RestartMain             bool     `json:"restart_main"`
	TimeSyncType            string   `json:"time_sync_type"`
	WatcherInterval         string   `json:"watcher_interval"`
	ReqDebug                bool     `json:"req_debug"`
	ReqTimeout              string   `json:"req_timeout"`
	ReqMaxRetries           int      `json:"req_max_retries"`
	DebVersion              string   `json:"deb_version"`
	CanaryDeployment        uint64   `json:"canary_deployment"`
	SkipRemoteConfig        string   `json:"skip_remote_config"`
	EnvFiles                []string `json:"env_files"`
	BaseSecretValue         string   `json:"-"`
	WatcherIntervalDuration time.Duration
	ReqTimeoutDuration      time.Duration
}

type LogConf struct {
	NoColor              bool   `json:"no_color"`
	NoPretty             bool   `json:"no_pretty"`
	Level                int    `json:"level"`
	File                 string `json:"file"`
	Period               uint32 `json:"period"`
	Burst                uint32 `json:"burst"`
	MaxSize              int64  `json:"max_size"`
	MaxBackups           int    `json:"max_backups"`
	MaxAge               int    `json:"max_age"`
	PostAPI              string `json:"post_api"`
	PostAPIEnv           string `json:"post_api_env"`
	PostAlarmAPI         string `json:"post_alarm_api"`
	PostAlarmAPIEnv      string `json:"post_alarm_api_env"`
	AlarmCode            string `json:"alarm_code"`
	AlarmCodeEnv         string `json:"alarm_code_env"`
	PostInterval         int    `json:"post_interval"`
	PostBatchNum         int    `json:"post_batch_num"`
	PostBatchMB          int    `json:"post_batch_mb"`
	PeriodDuration       time.Duration
	PostIntervalDuration time.Duration
	PostBatchBytes       int
}

type WebConf struct {
	// Name 可选服务标识, 多实例时用于日志区分, 如 "api" / "admin"
	Name            string `json:"name"`
	PProfAddr       string `json:"pprof_addr"`
	ServerAddr      string `json:"server_addr"`
	ServerHttpsAddr string `json:"server_https_addr"`
	// Groups 是同一进程内多组 Web 服务监听配置. 每组会复用 WebConf 中的通用默认项,
	// 但可拥有独立 name/server_addr/server_https_addr 和路由注册函数.
	Groups    map[string]WebConf `json:"groups"`
	StatsPath string             `json:"stats_path"`
	// TrustedProxies 是 Gin/Fiber 共用的可信代理 IP/CIDR 列表, 用于来源信任和代理链解析.
	TrustedProxies []string `json:"trusted_proxies"`

	// Gin
	// TrustedPlatform 指定优先读取的客户端 IP 头, 该头应由受控入口保证可靠.
	TrustedPlatform string `json:"trusted_platform"`

	// Fiber
	// EnableTrustedProxyCheck 按 TrustedProxies 检查连接来源, 决定是否采用 IP/Host/协议转发头.
	EnableTrustedProxyCheck bool `json:"enable_trusted_proxy_check"`
	// ProxyHeader 指定客户端 IP 转发头, 仅在连接来源可信时读取, 如 X-Forwarded-For.
	ProxyHeader string `json:"proxy_header"`
	// EnableIPValidation 验证代理 IP 并从可信代理链中选取客户端, 默认关闭以保持兼容.
	// 使用 X-Forwarded-For 参与单 IP 名单匹配时应开启, 同时配置可信代理检查和地址范围.
	EnableIPValidation bool `json:"enable_ip_validation"`

	// Fiber 默认不减少内存占用, 这里改为默认减少内存占用(可能增加 CPU 占用)
	DisableReduceMemoryUsage bool `json:"disable_reduce_memory_usage"`

	// Fiber 短连接模式
	DisableKeepalive bool `json:"disable_keepalive"`

	// Fiber 请求体字节上限, 包含上传和 multipart; 主配置非正数回退 WebBodyLimit(默认 8MiB).
	// 分组零值继承主配置上限, 负值回退默认; 配置加载或显式归一化后传入引擎.
	// 不限制下载响应; Gin 封装不使用此项, 不支持 -1 无限约定.
	BodyLimit int `json:"body_limit"`

	// 黑白名单中间件缓存容量配置, 键生命周期秒数
	WhitelistLRUCapacity uint32 `json:"whitelist_lru_capacity"`
	WhitelistLRULifetime uint32 `json:"whitelist_lru_lifetime"`
	BlacklistLRUCapacity uint32 `json:"blacklist_lru_capacity"`
	BlacklistLRULifetime uint32 `json:"blacklist_lru_lifetime"`

	// 同时处理的请求数限制, 调用该中间件时有效 (以 处理中 的请求为依据, -1 表示不限制)
	RequestsLimit int32 `json:"requests_limit"`

	// 接口签名密钥生命周期和签名密钥值
	SignTTL int64  `json:"sign_ttl"`
	SignKey string `json:"-"`

	// CertFileEnv/KeyFileEnv 为分组级独立 TLS 证书的环境变量名(可选).
	// 二者都为空时该分组继承主配置(WEB_CERT_FILE/WEB_KEY_FILE)的证书;
	// 指定任意一个即使用独立证书, 不完整或不可用时不换用主证书. 单服务 Run 不使用这两项.
	CertFileEnv string `json:"cert_file_env"`
	KeyFileEnv  string `json:"key_file_env"`

	CertFile string `json:"-"`
	KeyFile  string `json:"-"`

	// 以下由归一化维护, 供引擎启动前按最终使用的证书判断是否提供 HTTPS, 见 ResolveWebHTTPS.
	// closedHTTPSAddr 是解析配置时因证书不可用而关闭的 HTTPS 地址.
	closedHTTPSAddr string
	// envCert/envKey 是环境变量给出的证书和私钥, 不可用时也保留. CertFile/KeyFile 与其路径不同, 说明由代码给出.
	envCert envFile
	envKey  envFile
}

// envFile 是环境变量 name 给出的文件路径.
type envFile struct{ name, path string }

// read 读取环境变量 name. 仍是同一变量但已被清除时沿用上次的路径, 应用可以在加载配置后清除环境变量.
func (f envFile) read(name string) envFile {
	path := os.Getenv(name)
	if path == "" && name == f.name {
		path = f.path
	}
	return envFile{name, path}
}

// certFiles 返回实际使用的证书和私钥路径: 代码给出的优先, 缺少的一半取自环境变量.
func (c *WebConf) certFiles() (certFile, keyFile string) {
	return cmp.Or(c.CertFile, c.envCert.path), cmp.Or(c.KeyFile, c.envKey.path)
}

// codeCertFiles 返回由代码给出的证书和私钥路径, 来自环境变量的为空.
func (c *WebConf) codeCertFiles() (certFile, keyFile string) {
	if c.CertFile != c.envCert.path {
		certFile = c.CertFile
	}
	if c.KeyFile != c.envKey.path {
		keyFile = c.KeyFile
	}
	return certFile, keyFile
}

// certProblem 返回实际使用的证书或私钥不可用的原因, 都可用时返回空.
// 只判断路径能否访问且不是目录; 无读取权限, 内容损坏和私钥不匹配由引擎启动 HTTPS 时加载失败退出.
func (c *WebConf) certProblem() string {
	certFile, keyFile := c.certFiles()
	var problems []string
	for _, v := range [...]struct {
		file, field string
		env         envFile
	}{{certFile, "cert_file_env", c.envCert}, {keyFile, "key_file_env", c.envKey}} {
		problem := ""
		if v.file == "" {
			problem = cmp.Or(v.env.name, v.field) + " is not set"
		} else if info, err := os.Stat(v.file); err != nil { //nolint:gosec // 路径来自本机环境变量或应用代码, 只检查是否存在.
			problem = err.Error() // 自带路径和原因, 可区分文件不存在与目录无权限
		} else if info.IsDir() {
			problem = v.file + " is a directory"
		}
		if problem != "" && v.file != "" && v.file == v.env.path {
			problem = v.env.name + ": " + problem
		}
		if problem != "" {
			problems = append(problems, problem)
		}
	}
	return strings.Join(problems, "; ")
}

// closeHTTPSWithoutCert 在证书不可用时清空 HTTPS 地址, 原地址留给 ResolveWebHTTPS.
func (c *WebConf) closeHTTPSWithoutCert() {
	if c.certProblem() == "" {
		return
	}
	if hasListenAddr(c.ServerHttpsAddr) {
		c.closedHTTPSAddr = c.ServerHttpsAddr
	}
	c.ServerHttpsAddr = ""
}

// hasListenAddr 报告逗号分隔的监听地址中是否有非空项, 与引擎跳过空白地址的规则一致.
func hasListenAddr(addrs string) bool {
	return strings.ContainsFunc(addrs, func(r rune) bool { return r != ',' && !unicode.IsSpace(r) })
}

// NormalizeWebConf 将传入的 WebConf 补齐为可启动配置.
// base 提供框架全局默认值和运行期派生字段; override 非零值覆盖 base.
// 该函数用于同一进程内多组 Web 服务, 既保持旧 web_conf 单实例兼容,
// 又允许应用按业务边界派生独立监听端口和服务名.
func NormalizeWebConf(base, override WebConf) WebConf {
	cfg := base
	if override.Name != "" {
		cfg.Name = override.Name
	}
	if override.PProfAddr != "" {
		cfg.PProfAddr = override.PProfAddr
	}
	if override.ServerAddr != "" {
		cfg.ServerAddr = override.ServerAddr
	}
	if override.ServerHttpsAddr != "" {
		cfg.ServerHttpsAddr = override.ServerHttpsAddr
	}
	cfg.closedHTTPSAddr = cmp.Or(override.closedHTTPSAddr, cfg.closedHTTPSAddr)
	if override.Groups != nil {
		cfg.Groups = override.Groups
	}
	if override.StatsPath != "" {
		cfg.StatsPath = override.StatsPath
	}
	if override.TrustedProxies != nil {
		cfg.TrustedProxies = override.TrustedProxies
	}
	if override.TrustedPlatform != "" {
		cfg.TrustedPlatform = override.TrustedPlatform
	}
	if override.EnableTrustedProxyCheck {
		cfg.EnableTrustedProxyCheck = true
	}
	if override.ProxyHeader != "" {
		cfg.ProxyHeader = override.ProxyHeader
	}
	if override.EnableIPValidation {
		cfg.EnableIPValidation = true
	}
	if override.DisableReduceMemoryUsage {
		cfg.DisableReduceMemoryUsage = true
	}
	if override.DisableKeepalive {
		cfg.DisableKeepalive = true
	}
	if override.BodyLimit != 0 {
		cfg.BodyLimit = override.BodyLimit
	}
	if override.WhitelistLRUCapacity != 0 {
		cfg.WhitelistLRUCapacity = override.WhitelistLRUCapacity
	}
	if override.WhitelistLRULifetime != 0 {
		cfg.WhitelistLRULifetime = override.WhitelistLRULifetime
	}
	if override.BlacklistLRUCapacity != 0 {
		cfg.BlacklistLRUCapacity = override.BlacklistLRUCapacity
	}
	if override.BlacklistLRULifetime != 0 {
		cfg.BlacklistLRULifetime = override.BlacklistLRULifetime
	}
	if override.RequestsLimit != 0 {
		cfg.RequestsLimit = override.RequestsLimit
	}
	if override.SignTTL != 0 {
		cfg.SignTTL = override.SignTTL
	}
	if override.SignKey != "" {
		cfg.SignKey = override.SignKey
	}
	if override.CertFileEnv != "" {
		cfg.CertFileEnv = override.CertFileEnv
	}
	if override.KeyFileEnv != "" {
		cfg.KeyFileEnv = override.KeyFileEnv
	}
	if override.CertFile != "" {
		cfg.CertFile, cfg.envCert = override.CertFile, override.envCert
	}
	if override.KeyFile != "" {
		cfg.KeyFile, cfg.envKey = override.KeyFile, override.envKey
	}
	// 统一显式覆盖和分组继承的请求体上限, 避免无效值被 Fiber 回退为不同的 4MiB.
	if cfg.BodyLimit <= 0 {
		cfg.BodyLimit = WebBodyLimit
	}
	return cfg
}

// NormalizeWebGroupConf 将 web_conf.groups.<name> 归一为一组独立 Web 服务配置.
// 与 NormalizeWebConf 不同, 分组配置不会从 base 继承 server_addr/server_https_addr,
// 避免多个业务组在未显式配置端口时重复监听主服务端口; 其他通用项仍继承 base.
// 证书优先使用代码给出的 CertFile/KeyFile, 其次是分组变量名指定的独立证书; 没有变量名时才继承 base 的证书.
func NormalizeWebGroupConf(base WebConf, name string, group WebConf) WebConf {
	cfg := NormalizeWebConf(base, group)
	cfg.Groups = nil
	cfg.ServerAddr = group.ServerAddr
	cfg.ServerHttpsAddr = group.ServerHttpsAddr
	// 被关闭的地址只随 group 传入; group 可能复制自其他服务, 此时改用该组自己的.
	// group 不带被关闭的地址时不取同名分组的, 否则同一份新写的配置会因主证书是否可用得到不同的 HTTPS 地址.
	cfg.closedHTTPSAddr = group.closedHTTPSAddr
	if own := base.Groups[name].closedHTTPSAddr; own != "" && group.closedHTTPSAddr != "" {
		cfg.closedHTTPSAddr = own
	}
	cfg.CertFileEnv = group.CertFileEnv
	cfg.KeyFileEnv = group.KeyFileEnv
	if cfg.Name == "" {
		cfg.Name = name
	}
	cfg.useGroupCert(base, group)
	return cfg
}

// useGroupCert 确定分组使用的证书. 引擎启动时会再次归一化已解析的分组, 除代码给出的文件外都重新取值, 不沿用上次的结果.
// 独立证书不完整或不可用时只保留代码给出的文件, 不回退主证书, 避免证书与该组域名错配.
func (c *WebConf) useGroupCert(base, group WebConf) {
	c.CertFile, c.KeyFile = group.codeCertFiles()
	if c.CertFileEnv == "" && c.KeyFileEnv == "" {
		c.envCert, c.envKey = base.envCert, base.envKey
		c.CertFile, c.KeyFile = cmp.Or(c.CertFile, base.CertFile), cmp.Or(c.KeyFile, base.KeyFile)
		return
	}
	c.envCert, c.envKey = group.envCert.read(c.CertFileEnv), group.envKey.read(c.KeyFileEnv)
	if c.certProblem() == "" {
		c.CertFile, c.KeyFile = c.certFiles()
	}
}

// ResolveWebHTTPS 按 cfg 最终使用的证书决定是否提供 HTTPS, 由引擎在启动服务前调用. 解析配置后证书可能已被代码更换或刚刚生成, 因此重新检查.
// 证书可用时恢复解析配置时关闭的地址; 不可用时清空 HTTPS 地址, 返回被关闭的地址 closed 和原因 problem, 由调用方告警.
// required 表示 HTTPS 地址由代码指定, 证书不可用时返回错误; 关闭 HTTPS 后没有任何监听地址时也返回错误. 返回错误时 closed 为空.
// 没有配置 HTTPS 地址的服务不受影响.
func ResolveWebHTTPS(cfg WebConf, required bool) (resolved WebConf, closed, problem string, err error) {
	if cfg.ServerHttpsAddr == "" {
		cfg.ServerHttpsAddr = cfg.closedHTTPSAddr
	}
	if !hasListenAddr(cfg.ServerHttpsAddr) {
		return cfg, "", "", nil
	}
	problem = cfg.certProblem()
	if problem == "" {
		cfg.CertFile, cfg.KeyFile = cfg.certFiles()
		return cfg, "", "", nil
	}
	if required {
		return cfg, "", problem, fmt.Errorf("HTTPS certificate unavailable for %s: %s", cfg.ServerHttpsAddr, problem)
	}
	if !hasListenAddr(cfg.ServerAddr) {
		return cfg, "", problem, fmt.Errorf("no listening address, HTTPS %s disabled: %s", cfg.ServerHttpsAddr, problem)
	}
	// 只关闭 HTTPS: 地址交给调用方写入告警, 便于按端口查到缺失的原因
	closed, cfg.ServerHttpsAddr = cfg.ServerHttpsAddr, ""
	return cfg, closed, problem, nil
}

type FilesConf struct {
	Path            string `json:"path"`
	Method          string `json:"method"`
	SecretName      string `json:"secret_name"`
	API             string `json:"api"`
	Interval        int    `json:"interval"`
	RandomWait      int    `json:"random_wait"`
	SecretValue     string `json:"-"`
	GetConfDuration time.Duration
}

// LoadConfig 加载配置
func LoadConfig() error {
	cfg, err := readConfig()
	if err != nil {
		return err
	}

	mainConf.Store(cfg)

	return nil
}

// 从主配置文件读取配置
func readConfig() (*MainConf, error) {
	body := AppConfigBody
	if len(body) == 0 {
		var err error
		body, err = os.ReadFile(ConfigFile)
		if err != nil {
			return nil, err
		}
	}

	cfg := new(MainConf)
	if err := json.Unmarshal(body, cfg); err != nil {
		return nil, err
	}

	if err := loadEnvFiles(cfg.SYSConf.EnvFiles...); err != nil {
		return nil, err
	}

	if err := parseSYSConfig(cfg); err != nil {
		return nil, err
	}

	parseLogConfig(cfg)
	parseAlarmOnConfig(cfg)

	if err := parseMainRemoteConfig(cfg); err != nil {
		return nil, err
	}

	parseNodeInfoConfig(cfg)
	parseWebConfig(cfg)

	whitelist, err := parseWhitelistConfig(cfg)
	if err != nil {
		return nil, err
	}

	blacklist, err := parseBlacklistConfig(cfg)
	if err != nil {
		return nil, err
	}

	WhitelistConfigFile = cfg.WhitelistConf.Path
	BlacklistConfigFile = cfg.BlacklistConf.Path
	Whitelist = whitelist
	Blacklist = blacklist
	whitelistSnap.Store(&whitelist)
	blacklistSnap.Store(&blacklist)

	if Debug {
		fmt.Printf("\n\n%s\n\n", json.MustJSONUnEscapeIndentString(cfg))
		fmt.Printf("\nWhitelist:\n%v\n\n", Whitelist)
		fmt.Printf("\nBlacklist:\n%v\n\n", Blacklist)
	}
	return cfg, nil
}

// parseSYSConfig 解析系统配置, Debian版本仅裁剪空白, 由安装器调用dpkg校验.
func parseSYSConfig(cfg *MainConf) error {
	if AppBaseSecretValue != "" {
		cfg.SYSConf.BaseSecretValue = AppBaseSecretValue
	} else {
		// 基础密钥: 由程序固化的密钥解密环境变量得到, 其他加密变量都使用基础密码加密
		cfg.SYSConf.BaseSecretValue = xcrypto.GetenvDecrypt(BaseSecretEnvName, BaseSecretKeyValue)
		if cfg.SYSConf.BaseSecretValue == "" {
			return fmt.Errorf("%s cannot be empty", BaseSecretEnvName)
		}
	}
	// 赋值到全局变量
	BaseSecretValue = cfg.SYSConf.BaseSecretValue
	WebTokenSalt = cfg.SYSConf.BaseSecretValue

	// 保留epoch, revision和tilde等Debian语义, 不把非法输入清洗成另一个版本.
	cfg.SYSConf.DebVersion = strings.TrimSpace(cfg.SYSConf.DebVersion)

	// 配置文件变化监控时间间隔, 空为默认值
	dur, err := ParseDuration(cfg.SYSConf.WatcherInterval, WatcherIntervalDuration, 30*time.Second)
	if err != nil {
		return fmt.Errorf("parse watcher_interval err: %w", err)
	}
	cfg.SYSConf.WatcherIntervalDuration = dur
	cfg.SYSConf.WatcherInterval = dur.String()

	// 作为客户端发起请求默认超时时间, 空为默认值
	dur, err = ParseDuration(cfg.SYSConf.ReqTimeout, ReqTimeoutDuration, 1*time.Second)
	if err != nil {
		return fmt.Errorf("parse req_timeout err: %w", err)
	}
	cfg.SYSConf.ReqTimeoutDuration = dur
	cfg.SYSConf.ReqTimeout = dur.String()
	return nil
}

// TODO: 对外使用日志配置解析器
//
//nolint:cyclop
func parseLogConfig(cfg *MainConf) {
	// 日志级别: -1Trace 0Debug 1Info 2Warn 3Error 4Fatal 5Panic 6NoLevel 7Off; 未指定时为 0Debug, 超出范围时回退 LogLevel.
	if cfg.LogConf.Level > 7 || cfg.LogConf.Level < -1 {
		cfg.LogConf.Level = LogLevel
	}

	// 调试模式 Debug 日志
	if Debug {
		cfg.LogConf.Level = 0
	}

	// 抽样日志设置 (x 秒 n 条)
	if cfg.LogConf.Period == 0 && cfg.LogConf.Burst == 0 {
		cfg.LogConf.PeriodDuration = LogSamplePeriodDur
		cfg.LogConf.Burst = uint32(LogSampleBurst)
	} else {
		cfg.LogConf.PeriodDuration = time.Duration(cfg.LogConf.Period) * time.Second
	}

	// 日志推送到接口时间间隔 (秒)
	if cfg.LogConf.PostInterval > 0 {
		cfg.LogConf.PostIntervalDuration = time.Duration(cfg.LogConf.PostInterval) * time.Second
	} else {
		cfg.LogConf.PostIntervalDuration = LogPostIntervalDuration
	}
	if cfg.LogConf.PostBatchNum < 1 {
		cfg.LogConf.PostBatchNum = LogPostBatchNum
	}
	if cfg.LogConf.PostBatchMB < 1 {
		cfg.LogConf.PostBatchBytes = LogPostBatchBytes
	} else {
		// 配置文件单位: MB
		cfg.LogConf.PostBatchBytes = cfg.LogConf.PostBatchMB << 20
	}

	// 日志文件
	if cfg.LogConf.File == "" {
		cfg.LogConf.File = LogFile
	}

	// 日志大小和保存设置
	if cfg.LogConf.MaxSize < 1 {
		cfg.LogConf.MaxSize = int64(LogFileMaxSize)
	}
	if cfg.LogConf.MaxBackups < 1 {
		cfg.LogConf.MaxBackups = LogFileMaxBackups
	}
	if cfg.LogConf.MaxAge < 1 {
		cfg.LogConf.MaxAge = LogFileMaxAge
	}
}

func parseAlarmOnConfig(cfg *MainConf) {
	// 优先使用环境变量中设置的报警 API 和 Code
	cfg.LogConf.PostAPI = strings.TrimSpace(cfg.LogConf.PostAPI)
	cfg.LogConf.PostAlarmAPI = strings.TrimSpace(cfg.LogConf.PostAlarmAPI)
	cfg.LogConf.AlarmCode = strings.TrimSpace(cfg.LogConf.AlarmCode)
	if key := strings.TrimSpace(cfg.LogConf.PostAPIEnv); key != "" {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			_ = os.Setenv(key, "")
			cfg.LogConf.PostAPI = v
		}
	}
	if key := strings.TrimSpace(cfg.LogConf.PostAlarmAPIEnv); key != "" {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			_ = os.Setenv(key, "")
			cfg.LogConf.PostAlarmAPI = v
		}
	}
	if key := strings.TrimSpace(cfg.LogConf.AlarmCodeEnv); key != "" {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			_ = os.Setenv(key, "")
			cfg.LogConf.AlarmCode = v
		}
	}

	if cfg.LogConf.AlarmCode == AlarmDisabledValue {
		cfg.LogConf.AlarmCode = ""
	}

	AlarmOn.Store(cfg.LogConf.PostAlarmAPI != "" && cfg.LogConf.AlarmCode != "")
}

func parseMainRemoteConfig(cfg *MainConf) error {
	if err := ParseRemoteFileConfig(&cfg.MainConf, cfg.SYSConf.BaseSecretValue); err != nil {
		return err
	}
	// 忽略配置文件中指定的主配置文件路径, 由命令行参数或 BinName 确定, 或由应用端 init 指定
	cfg.MainConf.Path = ConfigFile
	// 优先使用环境变量中指定的主配置文件获取 API
	if api := os.Getenv(MainConfRemoteAPIEnvName); api != "" {
		_ = os.Setenv(MainConfRemoteAPIEnvName, "")
		cfg.MainConf.API = api
	}
	return nil
}

func parseWebConfig(cfg *MainConf) {
	// 优先使用配置中的绑定参数(HTTP), 英文逗号分隔多个端口
	if cfg.WebConf.ServerAddr == "" {
		cfg.WebConf.ServerAddr = WebServerAddr
	}

	// Fiber 只接受明确正数上限, 非正数统一回退 pkg 默认值.
	if cfg.WebConf.BodyLimit <= 0 {
		cfg.WebConf.BodyLimit = WebBodyLimit
	}

	// 接口签名密钥和生命周期
	cfg.WebConf.SignKey = xcrypto.GetenvDecrypt(WebSignKeyEnvName, cfg.SYSConf.BaseSecretValue)
	if cfg.WebConf.SignTTL < int64(WebSignTTLMin) {
		cfg.WebConf.SignTTL = int64(WebSignTTLDefault)
	}

	// 证书文件存在时开启 HTTPS, 不可用时只清空地址并保留路径, 引擎启动时据此重新检查
	cfg.WebConf.envCert = envFile{}.read(WebCertFileEnvName)
	cfg.WebConf.envKey = envFile{}.read(WebKeyFileEnvName)
	cfg.WebConf.CertFile, cfg.WebConf.KeyFile = cfg.WebConf.envCert.path, cfg.WebConf.envKey.path
	// 优先使用配置中的绑定参数(HTTPS), 英文逗号分隔多个端口; 只配置了证书时使用默认端口
	if cfg.WebConf.ServerHttpsAddr == "" && (cfg.WebConf.CertFile != "" || cfg.WebConf.KeyFile != "") {
		cfg.WebConf.ServerHttpsAddr = WebServerHttpsAddr
	}
	cfg.WebConf.closeHTTPSWithoutCert()

	// 多组 Web 服务复用 web_conf 通用项, 但监听地址必须在各 group 中显式配置,
	// 避免未配置端口的业务组继承主端口后导致重复监听或路由串线.
	if len(cfg.WebConf.Groups) > 0 {
		groups := make(map[string]WebConf, len(cfg.WebConf.Groups))
		for name, group := range cfg.WebConf.Groups {
			groupCfg := NormalizeWebGroupConf(cfg.WebConf, name, group)
			// 该组无可用证书时关闭其 HTTPS (按分组而非主配置判定, 以支持分组独立证书)
			groupCfg.closeHTTPSWithoutCert()
			groups[name] = groupCfg
		}
		cfg.WebConf.Groups = groups
	}
}

func parseWhitelistConfig(cfg *MainConf) (map[*net.IPNet]int64, error) {
	if err := ParseRemoteFileConfig(&cfg.WhitelistConf, cfg.SYSConf.BaseSecretValue); err != nil {
		return nil, err
	}
	if cfg.WhitelistConf.Path == "" {
		cfg.WhitelistConf.Path = DefaultWhitelistConfigFile
	}

	// 读取白名单 IP 文件, 追加到 IP 列表
	// 读到一半出错时 ReadLines 返回已读行和错误; 沿用旧行为加载已读部分, 不因中途 I/O 错误整文件丢弃 (对白名单会变成放行全部).
	if ips, _ := xfile.ReadLines(cfg.WhitelistConf.Path); len(ips) > 0 {
		cfg.Whitelist = append(cfg.Whitelist, ips...)
	}

	// 接口 IP 白名单
	return getIPNetList(cfg.Whitelist)
}

func parseBlacklistConfig(cfg *MainConf) (map[*net.IPNet]int64, error) {
	if err := ParseRemoteFileConfig(&cfg.BlacklistConf, cfg.SYSConf.BaseSecretValue); err != nil {
		return nil, err
	}
	if cfg.BlacklistConf.Path == "" {
		cfg.BlacklistConf.Path = DefaultBlacklistConfigFile
	}

	// 读取黑名单 IP 文件, 追加到 IP 列表
	// 读到一半出错时 ReadLines 返回已读行和错误; 沿用旧行为加载已读部分, 不因中途 I/O 错误整文件丢弃 (对白名单会变成放行全部).
	if ips, _ := xfile.ReadLines(cfg.BlacklistConf.Path); len(ips) > 0 {
		cfg.Blacklist = append(cfg.Blacklist, ips...)
	}

	// 接口访问 IP 黑名单
	return getIPNetList(cfg.Blacklist)
}

// IP 配置转换
func getIPNetList(ips []string) (map[*net.IPNet]int64, error) {
	ipNets := make(map[*net.IPNet]int64)
	for _, ip := range ips {
		// 排除空白行, __ 或 # 开头的注释行
		ip = strings.TrimSpace(ip)
		if ip == "" || strings.HasPrefix(ip, "__") || strings.HasPrefix(ip, "#") {
			continue
		}

		// IP段,数值(一般用于限制器),可选的行内注释 如: 192.168.0.0/16,200,注释(可选)
		ss := strings.SplitN(ip, ",", 3)
		ip = strings.TrimSpace(ss[0])
		val := int64(0)
		if len(ss) >= 2 {
			n := strings.TrimSpace(ss[1])
			val = conv.Atoi(n)
		}

		// 补全掩码
		if !strings.Contains(ip, "/") {
			if strings.Contains(ip, ":") {
				ip = ip + "/128"
			} else {
				ip = ip + "/32"
			}
		}
		// 转为网段
		_, ipNet, err := net.ParseCIDR(ip)
		if err != nil {
			return nil, err
		}
		ipNets[ipNet] = val
	}
	return ipNets, nil
}
