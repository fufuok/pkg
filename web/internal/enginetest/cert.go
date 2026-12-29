// Package enginetest 提供 Gin/Fiber 引擎共用的启动测试, 保证两个引擎对证书问题的处理一致. 仅供测试引用.
package enginetest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/fufuok/pkg/common"
	"github.com/fufuok/pkg/config"
)

const (
	envCase = "PKG_ENGINETEST_CASE"
	envRoot = "PKG_ENGINETEST_ROOT"

	// 每个监听使用不同的回环地址和随机端口, 按地址即可识别是哪个服务在监听.
	dingHTTP, dingHTTPS = "127.0.0.1", "127.0.0.2"
	smsHTTP, smsHTTPS   = "127.0.0.3", "127.0.0.4"

	mainTLS, smsTLS = dingHTTPS + "=main", smsHTTPS + "=sms"

	smsEnv  = `"cert_file_env":"PKG_TEST_SMS_CERT","key_file_env":"PKG_TEST_SMS_KEY"`
	warnMsg = "HTTPS disabled, certificate unavailable"
)

// closedHTTPS 是各服务被关闭 HTTPS 时告警应带的地址. 单服务用例的 api 使用 ding 的地址.
var closedHTTPS = map[string]string{"ding": dingHTTPS, "sms": smsHTTPS, "api": dingHTTPS}

// Engine 是被测引擎的入口. Groups 以固定的 ding/sms 两组启动, sms 使用传入的代码参数; Run 启动单个服务.
type Engine struct {
	Groups    func(sms config.WebConf)
	Run       func(conf ...config.WebConf)
	Listeners func() []net.Listener
}

// certCase 是一种证书环境. 文件名相对测试目录, 空表示不设置对应环境变量.
type certCase struct {
	name              string
	mainCert, mainKey string
	smsCert, smsKey   string
	// ding/sms/main 是对应的 JSON 配置片段, sms 为空表示配置文件中没有该分组.
	ding, sms, main string
	single          bool           // 使用 Run 而不是 RunGroups
	override        config.WebConf // 代码传入的配置, CertFile/KeyFile 为相对文件名
	// prepare 在加载配置之后, 启动引擎之前执行, 模拟应用在运行时修改配置或生成证书.
	prepare func(c *certCase, root string)

	want   []string // 期望的监听, HTTPS 为 "地址=证书CN"; nil 表示期望退出码 1
	warn   string   // 期望被告警关闭 HTTPS 的服务名, 多个按字母序以逗号分隔; 空表示不得出现该告警
	output []string // 输出必须包含
}

func addr(ip string) string { return ip + ":0" }

func web(httpIP, httpsIP, extra string) string {
	conf := ""
	if httpIP != "" {
		conf += fmt.Sprintf(`"server_addr":%q,`, addr(httpIP))
	}
	if httpsIP != "" {
		conf += fmt.Sprintf(`"server_https_addr":%q,`, addr(httpsIP))
	}
	return strings.TrimSuffix(conf+extra, ",")
}

// with 以两组证书全部有效为基准修改, 每个用例只写与基准不同的部分.
func with(name string, change func(c *certCase)) certCase {
	c := certCase{
		name:     name,
		mainCert: "main.crt", mainKey: "main.key", smsCert: "sms.crt", smsKey: "sms.key",
		ding: web(dingHTTP, dingHTTPS, ""), sms: web(smsHTTP, smsHTTPS, smsEnv),
	}
	change(&c)
	return c
}

// configCases 是分组只由配置文件定义的用例.
func configCases() []certCase {
	return []certCase{
		with("valid", func(c *certCase) {
			c.want = []string{dingHTTP, mainTLS, smsHTTP, smsTLS}
		}),
		// 主证书不可用只关闭继承它的分组的 HTTPS, 不影响其他监听.
		with("main cert missing", func(c *certCase) {
			c.mainCert = "missing.crt"
			c.want, c.warn, c.output = []string{dingHTTP, smsHTTP, smsTLS}, "ding", []string{"WEB_CERT_FILE", "missing.crt"}
		}),
		with("main key missing", func(c *certCase) {
			c.mainKey = "missing.key"
			c.want, c.warn, c.output = []string{dingHTTP, smsHTTP, smsTLS}, "ding", []string{"WEB_KEY_FILE", "missing.key"}
		}),
		with("main cert is directory", func(c *certCase) {
			c.mainCert = "."
			c.want, c.warn, c.output = []string{dingHTTP, smsHTTP, smsTLS}, "ding", []string{"is a directory"}
		}),
		with("main cert not set", func(c *certCase) {
			c.mainCert, c.mainKey = "", ""
			c.want, c.warn, c.output = []string{dingHTTP, smsHTTP, smsTLS}, "ding", []string{"WEB_CERT_FILE is not set"}
		}),
		with("both certs missing", func(c *certCase) {
			c.mainCert, c.smsCert = "missing.crt", "missing.crt"
			c.want, c.warn, c.output = []string{dingHTTP, smsHTTP}, "ding,sms", []string{"WEB_CERT_FILE", "PKG_TEST_SMS_CERT"}
		}),
		// 独立证书不可用或只配置一半时关闭该组 HTTPS, 任何情况下都不换用主证书.
		with("own cert missing", func(c *certCase) {
			c.smsCert = "missing.crt"
			c.want, c.warn, c.output = []string{dingHTTP, mainTLS, smsHTTP}, "sms", []string{"PKG_TEST_SMS_CERT", "missing.crt"}
		}),
		with("own cert half configured", func(c *certCase) {
			c.sms = web(smsHTTP, smsHTTPS, `"cert_file_env":"PKG_TEST_SMS_CERT"`)
			c.want, c.warn, c.output = []string{dingHTTP, mainTLS, smsHTTP}, "sms", []string{"key_file_env is not set"}
		}),
		// 因证书不可用而没有任何监听的服务必须启动失败; 原本就没有配置地址的分组保持跳过.
		with("https only, main cert missing", func(c *certCase) {
			c.mainCert, c.ding = "missing.crt", web("", dingHTTPS, "")
			c.output = []string{"[ding]", "no listening address", "missing.crt"}
		}),
		with("https only, own cert missing", func(c *certCase) {
			c.smsCert, c.sms = "missing.crt", web("", smsHTTPS, smsEnv)
			c.output = []string{"[sms]", "no listening address", "missing.crt"}
		}),
		with("group without address", func(c *certCase) {
			c.mainCert, c.ding = "missing.crt", `"name":"ding"`
			c.want = []string{smsHTTP, smsTLS}
		}),
		with("group with blank address", func(c *certCase) {
			c.mainCert, c.ding = "missing.crt", `"server_https_addr":" , "`
			c.want = []string{smsHTTP, smsTLS}
		}),
		// 证书文件存在但不能加载属于操作错误, 仍然启动失败.
		with("main cert corrupt", func(c *certCase) {
			c.mainCert, c.output = "corrupt.crt", []string{"Failed to start HTTPS Server [ding]"}
		}),
		with("own key mismatch", func(c *certCase) {
			c.smsKey, c.output = "main.key", []string{"Failed to start HTTPS Server [sms]"}
		}),
		with("plain http groups", func(c *certCase) {
			c.mainCert, c.mainKey, c.smsCert, c.smsKey = "", "", "", ""
			c.ding, c.sms = web(dingHTTP, "", ""), web(smsHTTP, "", smsEnv)
			c.want = []string{dingHTTP, smsHTTP}
		}),
	}
}

// codeCases 是代码为分组传入地址或证书的用例.
func codeCases() []certCase {
	codeCert := config.WebConf{CertFileEnv: "PKG_TEST_SMS_CERT", KeyFileEnv: "PKG_TEST_SMS_KEY"}
	codeSMS := codeCert
	codeSMS.ServerAddr, codeSMS.ServerHttpsAddr = addr(smsHTTP), addr(smsHTTPS)
	return []certCase{
		// 按最终使用的证书判断: 可用时使用配置的 HTTPS 地址, 不可用时关闭; 地址由代码指定时启动失败.
		with("own cert missing with code address", func(c *certCase) {
			c.smsCert, c.override = "missing.crt", config.WebConf{ServerHttpsAddr: addr(smsHTTPS)}
			c.output = []string{"[sms]", "PKG_TEST_SMS_CERT", "missing.crt"}
		}),
		with("own cert missing, address only in code", func(c *certCase) {
			c.smsCert, c.sms, c.override = "missing.crt", web(smsHTTP, "", smsEnv), config.WebConf{ServerHttpsAddr: addr(smsHTTPS)}
			c.output = []string{"[sms]", "PKG_TEST_SMS_CERT", "missing.crt"}
		}),
		with("code group with own cert", func(c *certCase) {
			c.sms, c.override = "", codeSMS
			c.want = []string{dingHTTP, mainTLS, smsHTTP, smsTLS}
		}),
		with("code group with own cert missing", func(c *certCase) {
			c.smsCert, c.sms, c.override = "missing.crt", "", codeSMS
			c.output = []string{"[sms]", "PKG_TEST_SMS_CERT", "missing.crt"}
		}),
		with("code cert for configured group", func(c *certCase) {
			c.sms, c.override = web(smsHTTP, smsHTTPS, ""), codeSMS
			c.want = []string{dingHTTP, mainTLS, smsHTTP, smsTLS}
		}),
		with("code cert missing for configured group", func(c *certCase) {
			c.smsCert, c.sms, c.override = "missing.crt", web(smsHTTP, smsHTTPS, ""), codeCert
			c.want, c.warn, c.output = []string{dingHTTP, mainTLS, smsHTTP}, "sms", []string{"PKG_TEST_SMS_CERT", "missing.crt"}
		}),
		with("code cert replaces configured own cert", func(c *certCase) {
			c.override = config.WebConf{CertFileEnv: "WEB_CERT_FILE", KeyFileEnv: "WEB_KEY_FILE"}
			c.want = []string{dingHTTP, mainTLS, smsHTTP, smsHTTPS + "=main"}
		}),
		with("code cert for https only group, main cert missing", func(c *certCase) {
			c.mainCert, c.sms, c.override = "missing.crt", web("", smsHTTPS, ""), codeCert
			c.want, c.warn = []string{dingHTTP, smsTLS}, "ding"
		}),
		with("code cert files replace own cert", func(c *certCase) {
			c.smsCert, c.override = "missing.crt", config.WebConf{ServerHttpsAddr: addr(smsHTTPS), CertFile: "sms.crt", KeyFile: "sms.key"}
			c.want = []string{dingHTTP, mainTLS, smsHTTP, smsTLS}
		}),
		// 代码给出的文件恰好是主证书时, 同样优先于独立证书, 无论后者是否可用.
		with("code main cert files replace own cert", func(c *certCase) {
			c.override = config.WebConf{CertFile: "main.crt", KeyFile: "main.key"}
			c.want = []string{dingHTTP, mainTLS, smsHTTP, smsHTTPS + "=main"}
		}),
		with("code main cert files replace missing own cert", func(c *certCase) {
			c.smsCert, c.override = "missing.crt", config.WebConf{CertFile: "main.crt", KeyFile: "main.key"}
			c.want = []string{dingHTTP, mainTLS, smsHTTP, smsHTTPS + "=main"}
		}),
		with("code cert file replaces missing half", func(c *certCase) {
			c.smsCert, c.override = "missing.crt", config.WebConf{CertFile: "sms.crt"}
			c.want = []string{dingHTTP, mainTLS, smsHTTP, smsTLS}
		}),
		with("code cert files missing", func(c *certCase) {
			c.override = config.WebConf{CertFile: "missing.crt", KeyFile: "sms.key"}
			c.want, c.warn, c.output = []string{dingHTTP, mainTLS, smsHTTP}, "sms", []string{"missing.crt"}
		}),
	}
}

// runtimeCases 是应用在加载配置之后, 启动引擎之前改变证书的用例.
func runtimeCases() []certCase {
	return []certCase{
		with("configured group rewritten", func(c *certCase) {
			c.mainCert, c.sms = "missing.crt", web("", smsHTTPS, "")
			c.prepare = func(_ *certCase, root string) {
				groups := config.Config().WebConf.Groups
				sms := groups["sms"]
				sms.CertFile, sms.KeyFile = filepath.Join(root, "sms.crt"), filepath.Join(root, "sms.key")
				groups["sms"] = sms
			}
			c.want, c.warn = []string{dingHTTP, smsTLS}, "ding"
		}),
		with("copied group with other cert", func(c *certCase) {
			c.mainCert, c.sms = "missing.crt", web(smsHTTP, smsHTTPS, "")
			c.prepare = func(c *certCase, _ string) {
				c.override = config.Config().WebConf.Groups["sms"]
				c.override.CertFileEnv, c.override.KeyFileEnv = "PKG_TEST_SMS_CERT", "PKG_TEST_SMS_KEY"
			}
			c.want, c.warn = []string{dingHTTP, smsHTTP, smsTLS}, "ding"
		}),
		with("certs created after loading config", func(c *certCase) {
			c.mainCert, c.smsKey = "late.crt", "late.key"
			c.prepare = func(_ *certCase, root string) {
				for from, to := range map[string]string{"main.crt": "late.crt", "sms.key": "late.key"} {
					if err := os.Link(filepath.Join(root, from), filepath.Join(root, to)); err != nil {
						panic(err)
					}
				}
			}
			c.want = []string{dingHTTP, mainTLS, smsHTTP, smsTLS}
		}),
		with("main cert rewritten", func(c *certCase) {
			c.mainCert, c.mainKey = "", ""
			c.prepare = func(_ *certCase, root string) {
				main := &config.Config().WebConf
				main.CertFile, main.KeyFile = filepath.Join(root, "main.crt"), filepath.Join(root, "main.key")
			}
			c.want = []string{dingHTTP, mainTLS, smsHTTP, smsTLS}
		}),
		with("group falls back to main cert", func(c *certCase) {
			c.prepare = func(_ *certCase, _ string) {
				groups := config.Config().WebConf.Groups
				sms := groups["sms"]
				sms.CertFileEnv, sms.KeyFileEnv = "", ""
				groups["sms"] = sms
			}
			c.want = []string{dingHTTP, mainTLS, smsHTTP, smsHTTPS + "=main"}
		}),
		with("env cleared after loading config", func(c *certCase) {
			c.prepare = func(_ *certCase, _ string) {
				for _, env := range []string{"WEB_CERT_FILE", "WEB_KEY_FILE", "PKG_TEST_SMS_CERT", "PKG_TEST_SMS_KEY"} {
					_ = os.Unsetenv(env)
				}
			}
			c.want = []string{dingHTTP, mainTLS, smsHTTP, smsTLS}
		}),
		with("copied main config", func(c *certCase) {
			// 副本带有主服务的地址和证书状态, 不得改变分组自己的地址和证书.
			c.mainCert, c.main = "missing.crt", web("", "127.0.0.9", "")
			c.prepare = func(c *certCase, _ string) {
				c.override = config.Config().WebConf
				c.override.ServerAddr, c.override.CertFile, c.override.KeyFile = "", "", ""
			}
			c.want, c.warn = []string{dingHTTP, smsHTTP, smsTLS}, "ding"
		}),
		{
			// 单服务不使用变量名, 分组的独立证书不可用时仍以主证书提供主服务的 HTTPS.
			name: "run, own cert group", single: true, mainCert: "main.crt", mainKey: "main.key", smsCert: "missing.crt", smsKey: "sms.key",
			main:    web("", dingHTTPS, `"groups":{"sms":{`+web(smsHTTP, smsHTTPS, smsEnv)+`}}`),
			prepare: func(c *certCase, _ string) { c.override = config.Config().WebConf.Groups["sms"] },
			want:    []string{mainTLS, smsHTTP},
		},
	}
}

// runCases 是单服务入口的用例.
func runCases() []certCase {
	return []certCase{
		{
			name: "run, cert missing", single: true, mainCert: "missing.crt", mainKey: "main.key",
			main: web(dingHTTP, dingHTTPS, `"name":"api"`),
			want: []string{dingHTTP}, warn: "api", output: []string{"missing.crt"},
		},
		{
			name: "run, plain http", single: true, main: web(dingHTTP, "", ""),
			want: []string{dingHTTP},
		},
		{
			name: "run, code cert replaces missing cert", single: true, mainCert: "missing.crt", mainKey: "missing.key",
			main:     web(dingHTTP, dingHTTPS, ""),
			override: config.WebConf{ServerHttpsAddr: addr(dingHTTPS), CertFile: "sms.crt", KeyFile: "sms.key"},
			want:     []string{dingHTTP, dingHTTPS + "=sms"},
		},
		{
			name: "run, code cert with configured address", single: true, mainCert: "missing.crt", mainKey: "missing.key",
			main:     web(dingHTTP, dingHTTPS, ""),
			override: config.WebConf{CertFile: "sms.crt", KeyFile: "sms.key"},
			want:     []string{dingHTTP, dingHTTPS + "=sms"},
		},
		{
			name: "run, code address with missing cert", single: true, mainCert: "missing.crt", mainKey: "missing.key",
			main:     web(dingHTTP, "", ""),
			override: config.WebConf{ServerHttpsAddr: addr(dingHTTPS)},
			output:   []string{"HTTPS certificate unavailable", "missing.crt"},
		},
	}
}

// TestCert 在子进程中按各种证书环境真实启动引擎, 核对监听, 实际使用的证书, 退出码和日志. caller 是调用它的测试名.
func TestCert(t *testing.T, caller string, engine Engine) {
	cases := slices.Concat(configCases(), codeCases(), runtimeCases(), runCases())
	if name := os.Getenv(envCase); name != "" {
		i := slices.IndexFunc(cases, func(c certCase) bool { return c.name == name })
		serveCase(t, cases[i], engine)
		return
	}

	// 用例靠不同的回环地址区分监听. 有的系统默认只有 127.0.0.1 (如 macOS), 其余地址不能监听时跳过, 不报成证书处理的失败.
	for _, ip := range []string{dingHTTPS, smsHTTP, smsHTTPS} {
		ln, err := net.Listen("tcp", addr(ip))
		if err != nil {
			t.Skipf("loopback address %s is unavailable: %v", ip, err)
		}
		_ = ln.Close()
	}

	root := t.TempDir()
	writeCert(t, root, "main")
	writeCert(t, root, "sms")
	if err := os.WriteFile(filepath.Join(root, "corrupt.crt"), []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			checkCase(t, c, root, caller)
		})
	}
}

// checkCase 以用例的证书环境启动子进程, 核对退出码, 监听和输出.
func checkCase(t *testing.T, c certCase, root, caller string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+caller+"$") //nolint:gosec // 重新执行当前测试程序.
	cmd.Env = append(os.Environ(), envCase+"="+c.name, envRoot+"="+root)
	for env, file := range map[string]string{
		"WEB_CERT_FILE": c.mainCert, "WEB_KEY_FILE": c.mainKey,
		"PKG_TEST_SMS_CERT": c.smsCert, "PKG_TEST_SMS_KEY": c.smsKey,
	} {
		if file != "" {
			file = filepath.Join(root, file)
		}
		cmd.Env = append(cmd.Env, env+"="+file)
	}
	raw, err := cmd.CombinedOutput()
	out := string(raw)
	if ctx.Err() != nil || cmd.ProcessState == nil {
		t.Fatalf("child did not finish: %v\n%s", err, out)
	}

	wantCode, output := 1, c.output
	if c.want != nil {
		wantCode, output = 0, append(output, "LISTEN "+strings.Join(c.want, " ")+"\n")
	}
	if code := cmd.ProcessState.ExitCode(); code != wantCode {
		t.Errorf("exit code = %d, want %d", code, wantCode)
	}
	for _, s := range output {
		if !strings.Contains(out, s) {
			t.Errorf("output does not contain %q", s)
		}
	}
	// 服务名也出现在启动日志中, 必须取自告警所在的行. 告警还要带被关闭的地址, 否则按端口查不到缺失的原因.
	var warned []string
	for line := range strings.Lines(out) {
		if strings.Contains(line, warnMsg) {
			_, after, _ := strings.Cut(line, `"service":"`)
			service, _, _ := strings.Cut(after, `"`)
			warned = append(warned, service)
			if ip := closedHTTPS[service]; !strings.Contains(line, `"addr":"`+addr(ip)+`"`) {
				t.Errorf("HTTPS disabled warning for %q does not contain address %q", service, addr(ip))
			}
		}
	}
	slices.Sort(warned) // 各分组并发启动, 日志顺序不固定
	if got := strings.Join(warned, ","); got != c.warn {
		t.Errorf("HTTPS disabled warning for %q, want %q", got, c.warn)
	}
	if t.Failed() {
		t.Logf("output:\n%s", out)
	}
}

// serveCase 在子进程中启动引擎并输出实际监听. 期望退出的用例由引擎结束进程, 走到输出即说明没有退出.
func serveCase(t *testing.T, c certCase, engine Engine) {
	root := os.Getenv(envRoot)
	config.RootPath = filepath.Join(root, "bin")
	config.AppBaseSecretValue = "Tester"
	main := c.main
	if !c.single {
		groups := fmt.Sprintf(`"ding":{%s}`, c.ding)
		if c.sms != "" {
			groups += fmt.Sprintf(`,"sms":{%s}`, c.sms)
		}
		main = strings.TrimPrefix(c.main+`,"groups":{`+groups+`}`, ",")
	}
	config.AppConfigBody = []byte(`{"web_conf":{` + main + `}}`)
	if err := new(config.M).Start(); err != nil {
		t.Fatal(err)
	}
	*common.Log() = zerolog.New(os.Stdout)

	start(c, root, engine)

	// 等到监听数量达到预期, 再留出时间暴露多余的监听或随后的退出. 期望退出的用例由引擎结束进程, 高负载下可能较慢.
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if c.want != nil && len(engine.Listeners()) >= len(c.want) {
			break
		}
	}
	time.Sleep(200 * time.Millisecond)

	got := make([]string, 0, 4)
	for _, ln := range engine.Listeners() {
		ip, _, _ := net.SplitHostPort(ln.Addr().String())
		if ip == dingHTTPS || ip == smsHTTPS {
			conn, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // 只读取证书 CN
			if err != nil {
				t.Fatal(err)
			}
			ip += "=" + conn.ConnectionState().PeerCertificates[0].Subject.CommonName
			_ = conn.Close()
		}
		got = append(got, ip)
	}
	slices.Sort(got)
	fmt.Println("LISTEN " + strings.Join(got, " "))
}

// start 按用例选择入口启动引擎, 代码传入的证书文件名转为 root 下的路径.
func start(c certCase, root string, engine Engine) {
	for _, file := range []*string{&c.override.CertFile, &c.override.KeyFile} {
		if *file != "" {
			*file = filepath.Join(root, *file)
		}
	}
	if c.prepare != nil {
		c.prepare(&c, root)
	}
	switch {
	case !c.single:
		go engine.Groups(c.override)
	case reflect.ValueOf(c.override).IsZero():
		go engine.Run()
	default:
		go engine.Run(c.override)
	}
}

// writeCert 生成 CN 为 name 的自签证书 name.crt 和私钥 name.key.
func writeCert(t *testing.T, dir, name string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for file, block := range map[string]*pem.Block{
		name + ".crt": {Type: "CERTIFICATE", Bytes: der},
		name + ".key": {Type: "PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(filepath.Join(dir, file), pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
