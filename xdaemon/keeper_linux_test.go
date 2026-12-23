//go:build linux

package xdaemon

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fufuok/pkg/assert"
	"github.com/fufuok/pkg/graceful"
)

const (
	keeperAddrEnv = "PKG_XDAEMON_KEEPER_ADDR"
	keeperLogEnv  = "PKG_XDAEMON_KEEPER_LOG"
	keeperFailEnv = "PKG_XDAEMON_KEEPER_FAIL"
)

// TestKeeperHelper 是守护进程与 worker 的入口, 只在辅助进程中执行. worker 对每个连接应答 "自身pid 守护进程pid".
func TestKeeperHelper(t *testing.T) {
	addr := os.Getenv(keeperAddrEnv)
	if addr == "" {
		t.Skip("helper process only")
	}
	NewDaemon(os.Getenv(keeperLogEnv)).Run()
	graceful.Setup(true)
	if fail := os.Getenv(keeperFailEnv); fail != "" && os.Remove(fail) == nil {
		// 模拟新版本改用普通方式绑定保管中的端口而启动失败.
		if _, err := net.Listen("tcp", addr); err != nil {
			fmt.Println("raw listen failed:", err)
			os.Exit(1)
		}
	}
	ln, err := graceful.Listen("tcp", addr)
	if err != nil {
		fmt.Println("listen failed:", err)
		os.Exit(1)
	}
	graceful.Handover() // 立即声明启动成功, 省去 Settle 的观察期.
	for {
		c, err := ln.Accept()
		if err != nil {
			os.Exit(1)
		}
		_, _ = fmt.Fprintf(c, "%d %d\n", os.Getpid(), os.Getppid())
		_ = c.Close()
	}
}

// ask 连接 worker 并返回其 pid 与守护进程 pid; 连接被拒绝时返回错误.
func ask(addr string) (worker, daemon int, err error) {
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return 0, 0, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	line, err := bufio.NewReader(c).ReadString('\n')
	if err == nil {
		_, err = fmt.Sscan(line, &worker, &daemon)
	}
	return worker, daemon, err
}

// TestDaemonKeepsPortAcrossRestart 用真实守护进程验证: worker 被 SIGKILL 后端口不拒绝连接, 期间的连接由新 worker 应答;
// 新 worker 因绑定保管中的端口而启动失败时, 守护进程释放监听, 下一次重拉恢复服务.
func TestDaemonKeepsPortAcrossRestart(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	assert.Nil(t, err)
	addr := probe.Addr().String()
	assert.Nil(t, probe.Close())
	dir := t.TempDir()
	logFile, fail := filepath.Join(dir, "daemon.log"), filepath.Join(dir, "fail")
	cmd := exec.Command(os.Args[0], "-test.run=^TestKeeperHelper$")
	cmd.Env = append(os.Environ(), keeperAddrEnv+"="+addr, keeperLogEnv+"="+logFile, keeperFailEnv+"="+fail)
	assert.Nil(t, cmd.Run())

	var worker, daemon int
	deadline := time.Now().Add(10 * time.Second)
	for {
		if worker, daemon, err = ask(addr); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker not started: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer func() {
		// 先结束守护进程, 避免其重拉 worker.
		_ = syscall.Kill(daemon, syscall.SIGKILL)
		if w, _, err := ask(addr); err == nil {
			_ = syscall.Kill(w, syscall.SIGKILL)
		}
	}()

	assert.Nil(t, syscall.Kill(worker, syscall.SIGKILL))
	for next := worker; next == worker; {
		// 被杀进程可能尚在接入: 已接入的连接会中断, 但任何时刻都不应被拒绝.
		w, d, err := ask(addr)
		if err != nil && strings.Contains(err.Error(), "refused") {
			t.Fatalf("port closed during restart: %v", err)
		}
		if err == nil {
			next = w
			assert.Equal(t, daemon, d)
		}
	}
	worker, _, err = ask(addr)
	assert.Nil(t, err)

	assert.Nil(t, os.WriteFile(fail, nil, 0o600))
	assert.Nil(t, syscall.Kill(worker, syscall.SIGKILL))
	deadline = time.Now().Add(10 * time.Second)
	for next := worker; next == worker || err != nil; {
		if time.Now().After(deadline) {
			t.Fatal("service not recovered after a failed start")
		}
		next, _, err = ask(addr)
		time.Sleep(10 * time.Millisecond)
	}
	output, err := os.ReadFile(logFile)
	assert.Nil(t, err)
	assert.True(t, strings.Contains(string(output), "raw listen failed"), string(output))
	assert.True(t, strings.Contains(string(output), "worker exited before startup completed"), string(output))
}
