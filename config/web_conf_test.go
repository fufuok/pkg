package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fufuok/pkg/assert"
	"github.com/fufuok/pkg/json"
	"github.com/fufuok/pkg/xcrypto"
)

// TestWebConfIPValidation 验证可选开关的 JSON 入口、显式开启与分组继承语义.
// 布尔 false 沿用现有零值继承规则, 不用于关闭主配置已经开启的选项.
func TestWebConfIPValidation(t *testing.T) {
	var cfg WebConf
	if err := json.Unmarshal([]byte(`{"enable_ip_validation":true}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if !NormalizeWebConf(WebConf{}, cfg).EnableIPValidation {
		t.Fatal("explicit IP validation was not preserved")
	}
	if NormalizeWebConf(WebConf{}, WebConf{}).EnableIPValidation {
		t.Fatal("IP validation must remain disabled by default")
	}
	if !NormalizeWebGroupConf(cfg, "api", WebConf{}).EnableIPValidation {
		t.Fatal("group must inherit enabled IP validation")
	}
}

// TestWebConfBodyLimit 验证加载、覆盖和分组入口统一使用正数或 pkg 默认上限.
// 负数不再保留不存在的无限语义; 分组零值仍可继承主配置的明确上限.
func TestWebConfBodyLimit(t *testing.T) {
	prepareConfigBehaviorTest(t)
	for _, limit := range []int{-2, -1, 0, 1024} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			want := limit
			if want <= 0 {
				want = WebBodyLimit
			}
			cfg := &MainConf{WebConf: WebConf{BodyLimit: limit}}
			parseWebConfig(cfg)
			if cfg.WebConf.BodyLimit != want {
				t.Fatalf("loaded BodyLimit = %d, want %d", cfg.WebConf.BodyLimit, want)
			}
			if got := NormalizeWebConf(WebConf{}, WebConf{BodyLimit: limit}); got.BodyLimit != want {
				t.Fatalf("normalized BodyLimit = %d, want %d", got.BodyLimit, want)
			}
			if got := NormalizeWebGroupConf(WebConf{}, "api", WebConf{BodyLimit: limit}); got.BodyLimit != want {
				t.Fatalf("group BodyLimit = %d, want %d", got.BodyLimit, want)
			}
		})
	}
	base := WebConf{BodyLimit: 16 << 20}
	if got := NormalizeWebGroupConf(base, "api", WebConf{}); got.BodyLimit != base.BodyLimit {
		t.Fatal("group zero value must inherit the base limit")
	}
}

// TestWebGroupConfCertFile 覆盖分组独立 TLS 证书解析的三种边界:
// 未指定证书环境变量(继承主配置), 指定且文件有效(使用独立证书), 指定但文件无效(清空, 不回退主证书).
func TestWebGroupConfCertFile(t *testing.T) {
	dir := t.TempDir()
	certFile := filepath.Join(dir, "group.crt")
	keyFile := filepath.Join(dir, "group.key")
	assert.Nil(t, os.WriteFile(certFile, []byte("cert"), 0o600))
	assert.Nil(t, os.WriteFile(keyFile, []byte("key"), 0o600))
	base := WebConf{CertFile: "main.crt", KeyFile: "main.key"}
	group := WebConf{CertFileEnv: "TEST_GROUP_CERT", KeyFileEnv: "TEST_GROUP_KEY"}
	check := func(group WebConf, wantCert, wantKey string) {
		t.Helper()
		got := NormalizeWebGroupConf(base, "api", group)
		assert.Equal(t, wantCert+","+wantKey, got.CertFile+","+got.KeyFile)
	}

	// 用例 1: 未指定证书环境变量, 继承主配置证书
	check(WebConf{}, "main.crt", "main.key")

	// 用例 2: 指定证书环境变量且文件有效, 使用分组独立证书覆盖主配置; 代码只给出一半时, 另一半取自环境变量
	t.Setenv("TEST_GROUP_CERT", certFile)
	t.Setenv("TEST_GROUP_KEY", keyFile)
	check(group, certFile, keyFile)
	group.CertFile = keyFile
	check(group, keyFile, keyFile)
	group.CertFile, group.KeyFile = "", certFile
	check(group, certFile, certFile)
	group.KeyFile = ""

	// 代码同时给出文件和变量名时使用文件, 即使文件与原来继承的主证书相同
	parsed := WebConf{CertFile: "main.crt", KeyFile: "main.key", envCert: envFile{path: "main.crt"}, envKey: envFile{path: "main.key"}}
	check(NormalizeWebConf(parsed, WebConf{
		CertFile: "main.crt", KeyFile: "main.key", CertFileEnv: group.CertFileEnv, KeyFileEnv: group.KeyFileEnv,
	}), "main.crt", "main.key")

	// 用例 3: 指定证书环境变量但文件无效, 清空证书(不回退主配置), 由调用方据此关闭 HTTPS
	t.Setenv("TEST_GROUP_CERT", filepath.Join(dir, "missing.crt"))
	check(group, "", "")
}

// TestNormalizeWebGroupConf 验证分组配置归一化: 继承主配置通用项, 但监听地址不继承主端口.
func TestNormalizeWebGroupConf(t *testing.T) {
	base := WebConf{
		ServerAddr:      ":80",
		ServerHttpsAddr: ":443",
		TrustedProxies:  []string{"10.0.0.0/8"},
		BodyLimit:       1024,
	}
	// 分组仅配置自身端口, 通用项应继承主配置, 端口不应继承主端口
	group := WebConf{ServerAddr: ":8080"}
	got := NormalizeWebGroupConf(base, "api", group)

	assert.Equal(t, ":8080", got.ServerAddr)
	assert.Equal(t, "", got.ServerHttpsAddr) // 未显式配置则为空, 不继承主 :443
	assert.Equal(t, "api", got.Name)         // Name 为空时取分组名
	assert.Equal(t, 1024, got.BodyLimit)     // 通用项继承
	assert.True(t, got.Groups == nil)        // 分组配置不再嵌套 Groups
	assert.Equal(t, 1, len(got.TrustedProxies))
}

// TestParseWebConfigGroups 验证主配置默认值、主证书和分组独立证书的完整派生规则.
func TestParseWebConfigGroups(t *testing.T) {
	prepareConfigBehaviorTest(t)
	dir := t.TempDir()
	mainCert := filepath.Join(dir, "main.crt")
	mainKey := filepath.Join(dir, "main.key")
	groupCert := filepath.Join(dir, "group.crt")
	groupKey := filepath.Join(dir, "group.key")
	for _, file := range []string{mainCert, mainKey, groupCert, groupKey} {
		assert.Nil(t, os.WriteFile(file, []byte("test"), 0o600))
	}
	t.Setenv(WebCertFileEnvName, mainCert)
	t.Setenv(WebKeyFileEnvName, mainKey)
	t.Setenv("PKG_GROUP_CERT", groupCert)
	t.Setenv("PKG_GROUP_KEY", groupKey)
	if _, err := xcrypto.SetenvEncrypt(WebSignKeyEnvName, "sign-key", "unit-test-secret"); err != nil {
		t.Fatalf("encrypt web sign key: %v", err)
	}

	cfg := &MainConf{
		SYSConf: SYSConf{BaseSecretValue: "unit-test-secret"},
		WebConf: WebConf{Groups: map[string]WebConf{
			"api":   {ServerAddr: ":18080"},
			"admin": {ServerHttpsAddr: ":18443", CertFileEnv: "PKG_GROUP_CERT", KeyFileEnv: "PKG_GROUP_KEY"},
		}},
	}
	parseWebConfig(cfg)

	assert.Equal(t, WebServerAddr, cfg.WebConf.ServerAddr)
	assert.Equal(t, WebServerHttpsAddr, cfg.WebConf.ServerHttpsAddr)
	assert.Equal(t, WebBodyLimit, cfg.WebConf.BodyLimit)
	assert.Equal(t, int64(WebSignTTLDefault), cfg.WebConf.SignTTL)
	assert.Equal(t, "sign-key", cfg.WebConf.SignKey)
	assert.Equal(t, ":18080", cfg.WebConf.Groups["api"].ServerAddr)
	assert.Equal(t, "", cfg.WebConf.Groups["api"].ServerHttpsAddr)
	assert.Equal(t, mainCert, cfg.WebConf.Groups["api"].CertFile)
	assert.Equal(t, ":18443", cfg.WebConf.Groups["admin"].ServerHttpsAddr)
	assert.Equal(t, groupCert, cfg.WebConf.Groups["admin"].CertFile)
	assert.Equal(t, groupKey, cfg.WebConf.Groups["admin"].KeyFile)
}

// TestParseWebConfigCertUnavailable 验证证书不可用时按服务关闭 HTTPS 并能说明原因:
// 继承主证书的分组随主证书关闭, 独立证书的分组不受影响; 没有配置 HTTPS 的服务没有原因.
func TestParseWebConfigCertUnavailable(t *testing.T) {
	prepareConfigBehaviorTest(t)
	dir := t.TempDir()
	valid, missing := filepath.Join(dir, "valid.pem"), filepath.Join(dir, "missing.pem")
	assert.Nil(t, os.WriteFile(valid, []byte("test"), 0o600))
	t.Setenv("PKG_VALID", valid)
	t.Setenv("PKG_MISSING", missing)

	parse := func(cert, key, addr string) WebConf {
		t.Setenv(WebCertFileEnvName, cert)
		t.Setenv(WebKeyFileEnvName, key)
		// 主配置不支持独立证书变量名, 设置后也不影响主服务和分组
		cfg := &MainConf{WebConf: WebConf{ServerHttpsAddr: addr, CertFileEnv: "PKG_UNSET", KeyFileEnv: "PKG_UNSET", Groups: map[string]WebConf{
			"inherit": {ServerHttpsAddr: ":1"},
			"http":    {ServerAddr: ":2"},
			"own":     {ServerHttpsAddr: ":3", CertFileEnv: "PKG_VALID", KeyFileEnv: "PKG_VALID"},
			"bad":     {ServerHttpsAddr: ":4", CertFileEnv: "PKG_VALID", KeyFileEnv: "PKG_MISSING"},
			"half":    {ServerHttpsAddr: ":5", KeyFileEnv: "PKG_VALID"},
			"blank":   {ServerHttpsAddr: " , "},
		}}}
		parseWebConfig(cfg)
		return cfg.WebConf
	}
	problem := func(cfg WebConf) string {
		_, _, problem, _ := ResolveWebHTTPS(cfg, false)
		return problem
	}
	disabled := func(cfg WebConf, reason string) {
		t.Helper()
		assert.Equal(t, "", cfg.ServerHttpsAddr)
		assert.True(t, strings.Contains(problem(cfg), reason), problem(cfg))
	}

	cfg := parse(missing, valid, "")
	disabled(cfg, WebCertFileEnvName+": ")
	assert.Equal(t, missing, cfg.CertFile) // 保留路径供引擎启动时重新检查
	disabled(cfg.Groups["inherit"], WebCertFileEnvName+": ")
	disabled(cfg.Groups["bad"], "PKG_MISSING: ")
	assert.Equal(t, "", cfg.Groups["bad"].CertFile+cfg.Groups["bad"].KeyFile)
	disabled(cfg.Groups["half"], "cert_file_env is not set")
	assert.Equal(t, "", cfg.Groups["half"].CertFile+cfg.Groups["half"].KeyFile)
	assert.Equal(t, ":2", cfg.Groups["http"].ServerAddr)
	assert.Equal(t, "", problem(cfg.Groups["http"])+problem(cfg.Groups["blank"]))
	assert.Equal(t, ":3", cfg.Groups["own"].ServerHttpsAddr)
	assert.Equal(t, "", problem(cfg.Groups["own"]))

	// 证书和地址都没有配置, 或地址写为空白时是纯 HTTP 服务; 只配置了地址或证书的一半则需要提示.
	assert.Equal(t, "", problem(parse("", "", "")))
	assert.Equal(t, "", problem(parse(missing, valid, " ")))
	disabled(parse("", valid, ""), WebCertFileEnvName+" is not set")
	disabled(parse(valid, "", ""), WebKeyFileEnvName+" is not set")
	cfg = parse("", "", ":443")
	disabled(cfg, WebCertFileEnvName+" is not set; "+WebKeyFileEnvName+" is not set")
	disabled(cfg.Groups["inherit"], WebCertFileEnvName+" is not set")

	// 主证书有效时, 独立证书的问题不影响主服务和继承分组.
	cfg = parse(valid, valid, "")
	assert.Equal(t, WebServerHttpsAddr, cfg.ServerHttpsAddr)
	assert.Equal(t, ":1", cfg.Groups["inherit"].ServerHttpsAddr)
	assert.Equal(t, "", problem(cfg)+problem(cfg.Groups["inherit"]))
	disabled(cfg.Groups["bad"], "missing.pem")
}

// TestResolveWebHTTPS 验证引擎启动前按最终证书作出的决定: 可用时恢复解析时关闭的地址, 不可用时关闭并返回地址和原因,
// 地址由代码指定或关闭后没有监听时返回错误.
func TestResolveWebHTTPS(t *testing.T) {
	prepareConfigBehaviorTest(t)
	valid, missing := os.Args[0], filepath.Join(t.TempDir(), "missing.pem")
	t.Setenv(WebCertFileEnvName, missing)
	t.Setenv(WebKeyFileEnvName, valid)
	t.Setenv("PKG_VALID", valid)
	t.Setenv("PKG_MISSING", missing)
	cfg := &MainConf{WebConf: WebConf{Groups: map[string]WebConf{
		"inherit": {ServerAddr: ":1", ServerHttpsAddr: ":2"},
		"own":     {ServerAddr: ":3", ServerHttpsAddr: ":4", CertFileEnv: "PKG_MISSING", KeyFileEnv: "PKG_VALID"},
		"http":    {ServerAddr: ":5"},
		"https":   {ServerHttpsAddr: ":6"},
		"valid":   {ServerAddr: ":8", ServerHttpsAddr: ":9", CertFileEnv: "PKG_VALID", KeyFileEnv: "PKG_VALID"},
	}}}
	parseWebConfig(cfg)
	base := cfg.WebConf
	// group 与 RunGroups 相同: 先合并同名分组, 再归一化
	group := func(name string, override WebConf) WebConf {
		return NormalizeWebGroupConf(base, name, NormalizeWebConf(base.Groups[name], override))
	}
	// edited 模拟应用复制已解析的配置, 修改后再传入
	edited := func(c WebConf, edit func(c *WebConf)) WebConf {
		edit(&c)
		return c
	}
	useValid := func(c *WebConf) { c.CertFile, c.KeyFile = valid, valid }
	dropEnv := func(c *WebConf) { c.CertFileEnv, c.KeyFileEnv = "", "" }
	// 应用改写已解析的主配置, 换成可用证书
	newMain := edited(base, useValid)
	otherEnv := WebConf{CertFileEnv: "PKG_VALID", KeyFileEnv: "PKG_VALID"}

	for _, tt := range []struct {
		name     string
		cfg      WebConf
		required bool
		wantAddr string
		problem  string // 期望原因包含的内容, 空表示证书可用或没有 HTTPS
		wantErr  bool
	}{
		{"main", base, false, "", "missing.pem", false},
		{"main, code cert file", NormalizeWebConf(base, WebConf{CertFile: valid}), false, WebServerHttpsAddr, "", false},
		{"main, code key file only", NormalizeWebConf(base, WebConf{KeyFile: valid}), false, "", "missing.pem", false},
		{"main, code cert files missing", NormalizeWebConf(base, WebConf{CertFile: missing, KeyFile: missing}), false, "", "missing.pem", false},
		{"main, code address", NormalizeWebConf(base, WebConf{ServerHttpsAddr: ":7"}), true, ":7", "missing.pem", true},
		{"main, code address and cert file", NormalizeWebConf(base, WebConf{ServerHttpsAddr: ":7", CertFile: valid}), true, ":7", "", false},
		{"main, code disables https", NormalizeWebConf(base, WebConf{ServerHttpsAddr: " ", CertFile: valid}), true, " ", "", false},
		{"main, copied", NormalizeWebConf(base, base), false, "", "missing.pem", false},
		{"main, copied group with other cert", NormalizeWebConf(base, edited(base.Groups["inherit"], useValid)), false, ":2", "", false},
		{"main rewritten, group inherits", NormalizeWebGroupConf(newMain, "inherit", newMain.Groups["inherit"]), false, ":2", "", false},
		{"main rewritten, own dropped", NormalizeWebGroupConf(newMain, "own", edited(base.Groups["own"], dropEnv)), false, ":4", "", false},
		{"inherit, copied main with other cert", group("inherit", edited(base, useValid)), false, ":2", "", false},
		{"http, copied group", group("http", base.Groups["inherit"]), false, "", "WEB_CERT_FILE: ", false},
		{"inherit", group("inherit", WebConf{}), false, "", "WEB_CERT_FILE: ", false},
		// 不经同名分组合并, 直接传入新写的配置: 没有 HTTPS, 与证书可用时一致, 不带出同名分组被关闭的地址
		{"inherit, new conf without merging", NormalizeWebGroupConf(base, "inherit", WebConf{ServerAddr: ":1"}), false, "", "", false},
		{"inherit, code cert file", group("inherit", WebConf{CertFile: valid}), false, ":2", "", false},
		{"inherit, code env", group("inherit", otherEnv), false, ":2", "", false},
		{"inherit, copied with other env", group("inherit", edited(base.Groups["inherit"], func(c *WebConf) {
			c.CertFileEnv, c.KeyFileEnv = "PKG_VALID", "PKG_VALID"
		})), false, ":2", "", false},
		{"own", group("own", WebConf{}), false, "", "PKG_MISSING: ", false},
		{"own, copied", group("own", base.Groups["own"]), false, "", "PKG_MISSING: ", false},
		{"own, code cert file", group("own", WebConf{CertFile: valid}), false, ":4", "", false},
		{"own, code cert file and address", group("own", WebConf{CertFile: valid, ServerHttpsAddr: ":7"}), true, ":7", "", false},
		{"own, code env", group("own", otherEnv), false, ":4", "", false},
		{"own, copied with other cert", group("own", edited(base.Groups["own"], func(c *WebConf) { c.CertFile = valid })), false, ":4", "", false},
		{"valid", group("valid", WebConf{}), false, ":9", "", false},
		{"valid, code env not set", group("valid", WebConf{KeyFileEnv: "PKG_UNSET"}), false, "", "PKG_UNSET is not set", false},
		{"valid, env dropped", NormalizeWebGroupConf(base, "valid", edited(base.Groups["valid"], dropEnv)), false, "", "WEB_CERT_FILE: ", false},
		{"http, code cert files", group("http", WebConf{CertFile: valid, KeyFile: valid}), false, "", "", false},
		{"https", group("https", WebConf{}), false, "", "missing.pem", true},
	} {
		got, closed, problem, err := ResolveWebHTTPS(tt.cfg, tt.required)
		if (err != nil) != tt.wantErr {
			t.Errorf("%s: error = %v, want error: %v", tt.name, err, tt.wantErr)
		}
		// 只有关闭 HTTPS 并继续启动时才返回被关闭的地址, 供告警使用
		if (closed != "") != (err == nil && problem != "") {
			t.Errorf("%s: closed address = %q, problem = %q, error = %v", tt.name, closed, problem, err)
		}
		if err == nil && got.ServerHttpsAddr != tt.wantAddr {
			t.Errorf("%s: address = %q, want %q", tt.name, got.ServerHttpsAddr, tt.wantAddr)
		}
		if (problem == "") != (tt.problem == "") || !strings.Contains(problem, tt.problem) {
			t.Errorf("%s: problem = %q, want %q", tt.name, problem, tt.problem)
		}
	}

	_, closed, _, _ := ResolveWebHTTPS(base.Groups["own"], false)
	assert.Equal(t, ":4", closed) // 解析时已清空的地址也能在告警中给出
	_, closed, _, _ = ResolveWebHTTPS(NormalizeWebConf(base, WebConf{ServerAddr: ":1", ServerHttpsAddr: ":7,:8"}), false)
	assert.Equal(t, ":7,:8", closed)

	// 独立证书在解析配置之后生成时, 返回的配置带有可供加载的路径
	assert.Nil(t, os.WriteFile(missing, nil, 0o600))
	got, _, _, err := ResolveWebHTTPS(base.Groups["own"], false)
	assert.Nil(t, err)
	assert.Equal(t, ":4,"+missing+","+valid, got.ServerHttpsAddr+","+got.CertFile+","+got.KeyFile)
}
