package xdaemon

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"time"
)

const EnvName = "XW_DAEMON_IDX"

// 运行时调用background的次数
var runIdx = 0

// Daemon 守护进程
type Daemon struct {
	LogFile     string // 日志文件, 记录守护进程和子进程的标准输出和错误输出. 若为空则不记录
	MaxCount    int    // 循环重启最大次数, 若为0则无限重启
	MaxError    int    // 连续启动失败或异常退出的最大次数, 超过此数, 守护进程退出, 不再重启子进程
	MinExitTime int64  // 子进程正常退出的最小时间(秒). 小于此时间则认为是异常退出, 例外见 failed
}

// Background 把本身程序转化为后台运行(启动一个子进程, 然后自己退出)
// logFile 若不为空,子程序的标准输出和错误输出将记入此文件
// isExit  启动子加进程后是否直接退出主程序, 若为false, 主程序返回*os.Process, 子程序返回 nil. 需自行判断处理
func Background(logFile string, isExit bool) (*exec.Cmd, error) {
	cmd, _, err := background(logFile, isExit, nil)
	return cmd, err
}

// background 实现 Background. keeper 非 nil 时子进程附带监听保管的控制通道;
// 成功启动子进程时返回的 detach 非 nil, 调用方必须在子进程退出后调用.
func background(logFile string, isExit bool, keeper *listenerKeeper) (cmd *exec.Cmd, detach func() bool, err error) {
	// 判断子进程还是父进程
	runIdx++
	envIdx, err := strconv.Atoi(os.Getenv(EnvName))
	if err != nil {
		envIdx = 0
	}
	if runIdx <= envIdx { // 子进程, 退出
		return nil, nil, nil
	}

	// 设置子进程环境变量
	env := os.Environ()
	env = append(env, fmt.Sprintf("%s=%d", EnvName, runIdx))
	extraEnv, extra, detach := keeper.attach()
	env = append(env, extraEnv...)

	// 启动子进程
	cmd, err = startProc(os.Args, env, logFile, extra...)
	for _, f := range extra {
		_ = f.Close()
	}
	if err != nil {
		detach()
		log.Println(os.Getpid(), "启动子进程失败:", err)
		return nil, nil, err
	} else {
		// 执行成功
		log.Println(os.Getpid(), ":", "启动子进程成功:", "->", cmd.Process.Pid, "\n ")
	}

	if isExit {
		os.Exit(0)
	}

	return cmd, detach, nil
}

func NewDaemon(logFile string) *Daemon {
	return &Daemon{
		LogFile:     logFile,
		MaxCount:    0,
		MaxError:    3,
		MinExitTime: 10,
	}
}

// Run 启动后台守护进程
// Linux 上守护进程同时保管 worker 交付的监听 socket, 供下一个 worker 取回 (见 graceful 包); 重启循环本身不变.
func (d *Daemon) Run() {
	// 启动一个守护进程后退出
	if _, err := Background(d.LogFile, true); err != nil {
		log.Println("启动守护进程进程失败, 退出")
		os.Exit(1)
	}

	// 守护进程启动一个子进程, 并循环监视
	count := 1
	errNum := 0
	keeper := newListenerKeeper()
	for {
		// daemon 信息描述
		dInfo := fmt.Sprintf("守护进程(pid:%d; count:%d/%d; errNum:%d/%d):",
			os.Getpid(), count, d.MaxCount, errNum, d.MaxError)
		if errNum > d.MaxError {
			log.Println(dInfo, "启动子进程失败次数太多, 退出")
			os.Exit(1)
		}
		if d.MaxCount > 0 && count > d.MaxCount {
			log.Println(dInfo, "重启次数太多退出")
			os.Exit(0)
		}
		count++

		start := time.Now() // 单调时钟, 不受校时影响
		cmd, detach, err := background(d.LogFile, false, keeper)
		if err != nil { // 启动失败
			log.Println(dInfo, "子进程启动失败;", "err:", err)
			errNum++
			continue
		}

		// 子进程,
		if cmd == nil {
			log.Printf("子进程pid=%d: 开始运行...", os.Getpid())
			break
		}

		// 父进程: 等待子进程退出
		err = cmd.Wait()
		// 子进程结束后释放父进程持有的日志句柄, 避免重启循环泄漏 fd
		closeCmdLog(cmd)
		started := detach()
		dat := time.Since(start) // 子进程运行时长
		if d.failed(dat, err, started) {
			errNum++
		} else {
			errNum = 0
		}
		log.Printf("%s 监视到子进程(%d)退出, 共运行了%d秒: %v\n", dInfo, cmd.ProcessState.Pid(), int64(dat.Seconds()), err)
	}
}

// failed 判断子进程的退出是否计入连续失败. 运行不足 MinExitTime 即为失败, 例外是计划内重启: 子进程声明过启动成功
// (仅监听保管启用时) 且退出码为 0. 否则短时间内连续几次正常重启会使守护进程退出, 保管的监听随之关闭.
// 不足 1 秒的仍计为失败, 防止子进程一启动就正常退出时无限快速重拉.
func (d *Daemon) failed(ran time.Duration, err error, started bool) bool {
	if started && err == nil && ran >= time.Second {
		return false
	}
	return ran < time.Duration(d.MinExitTime)*time.Second
}

// startProc 启动子进程, 可选把 stdout/stderr 追加到同一日志文件.
// extra 依次成为子进程的 fd 3, 4, ... (exec.Cmd.ExtraFiles), 由调用方在启动后关闭自己的副本.
// 日志打开成功但 Start 失败时必须关闭该文件, 避免父进程泄漏 fd.
func startProc(args, env []string, logFile string, extra ...*os.File) (*exec.Cmd, error) {
	cmd := &exec.Cmd{
		Path:        args[0],
		Args:        args,
		Env:         env,
		SysProcAttr: NewSysProcAttr(),
		ExtraFiles:  extra,
	}

	if logFile != "" {
		stdout, err := os.OpenFile(logFile, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
		if err != nil {
			log.Println(os.Getpid(), ": 打开日志文件错误:", err)
			return nil, err
		}
		cmd.Stderr = stdout
		cmd.Stdout = stdout
	}

	err := cmd.Start()
	if err != nil {
		closeCmdLog(cmd)
		return nil, err
	}

	return cmd, nil
}

// closeCmdLog 关闭 startProc 为子进程打开的日志文件.
// 无日志、非 *os.File 或空指针时是 no-op, 可重复调用.
func closeCmdLog(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	file, ok := cmd.Stdout.(*os.File)
	if !ok || file == nil {
		return
	}
	_ = file.Close()
}
