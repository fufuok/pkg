package crontab

import (
	"bytes"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fufuok/cron"
	"github.com/rs/zerolog"

	"github.com/fufuok/pkg/assert"
	"github.com/fufuok/pkg/common"
	"github.com/fufuok/pkg/json"
)

// levelRunner 按当前值返回日志级别并记录读取次数. 每次执行在独立的 goroutine 中, 字段须用原子变量.
type levelRunner struct {
	MockRunner
	level atomic.Int32
	reads atomic.Int32
}

func newLevelRunner(level zerolog.Level) *levelRunner {
	r := new(levelRunner)
	r.level.Store(int32(level))
	return r
}

func (r *levelRunner) LogLevel() zerolog.Level {
	r.reads.Add(1)
	return zerolog.Level(r.level.Load())
}

// runLogLevels 返回指定任务的"开始"和"完成"日志级别, 按输出顺序排列.
func runLogLevels(t *testing.T, logs, job string) (levels []string) {
	t.Helper()
	for line := range strings.Lines(logs) {
		var got map[string]any
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatalf("log is not JSON: %v: %s", err, line)
		}
		msg := got[zerolog.MessageFieldName]
		if got["job"] == job && (msg == "starting job" || msg == "job completed") {
			level, _ := got[zerolog.LevelFieldName].(string)
			levels = append(levels, level)
		}
	}
	return levels
}

// TestLogLeveler 验证执行日志的级别: 未实现接口时为 Info, 实现后按返回值输出并受日志级别过滤.
func TestLogLeveler(t *testing.T) {
	for _, tt := range []struct {
		name     string
		runner   Runner
		logLevel zerolog.Level
		want     []string
	}{
		{"default", &MockRunner{}, zerolog.InfoLevel, []string{"info", "info"}},
		{"debug hidden at info", newLevelRunner(zerolog.DebugLevel), zerolog.InfoLevel, nil},
		{"debug shown at debug", newLevelRunner(zerolog.DebugLevel), zerolog.DebugLevel, []string{"debug", "debug"}},
		{"disabled", newLevelRunner(zerolog.Disabled), zerolog.TraceLevel, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testWithSchedulerBubble(t, func(t *testing.T) {
				var logs bytes.Buffer
				useJobTestLogger(t, zerolog.SyncWriter(&logs))
				*common.Log() = common.Log().Level(tt.logLevel)
				job, err := AddJob(t.Context(), "level", "@every 24h", tt.runner, cron.WithRunImmediately())
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				job.Stop()
				assert.Equal(t, tt.want, runLogLevels(t, logs.String(), "level"))
				// 隐藏执行日志不影响任务登记和停止日志.
				assert.True(t, strings.Contains(logs.String(), "Job added"))
				assert.True(t, strings.Contains(logs.String(), "Job stopped"))
			})
		})
	}
}

// TestLogLevelerPerRun 验证级别每次执行读取一次: 执行中改变不影响本次的"完成"日志, 下次执行生效.
func TestLogLevelerPerRun(t *testing.T) {
	testWithSchedulerBubble(t, func(t *testing.T) {
		var logs bytes.Buffer
		useJobTestLogger(t, zerolog.SyncWriter(&logs))
		runner := newLevelRunner(zerolog.InfoLevel)
		runner.runFunc = func() { runner.level.Store(int32(zerolog.DebugLevel)) }
		job, err := AddJob(t.Context(), "dynamic", "@every 1h", runner, cron.WithRunImmediately())
		if err != nil {
			t.Fatal(err)
		}
		synctest.Sleep(time.Hour + time.Minute)
		job.Stop()
		assert.Equal(t, 2, runner.RunCount())
		assert.Equal(t, int32(2), runner.reads.Load())
		assert.Equal(t, []string{"info", "info", "debug", "debug"}, runLogLevels(t, logs.String(), "dynamic"))
	})
}

// TestLogLevelerKeepsFailureAlarm 验证隐藏执行日志时, 执行失败仍按 Error 记录.
func TestLogLevelerKeepsFailureAlarm(t *testing.T) {
	testWithSchedulerBubble(t, func(t *testing.T) {
		var logs bytes.Buffer
		useJobTestLogger(t, zerolog.SyncWriter(&logs))
		previousAlarm := *common.LogAlarm()
		*common.LogAlarm() = *common.Log()
		defer func() { *common.LogAlarm() = previousAlarm }()

		runner := newLevelRunner(zerolog.Disabled)
		runner.runError = errors.New("synthetic failure")
		job, err := AddJob(t.Context(), "failing", "@every 24h", runner, cron.WithRunImmediately())
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		job.Stop()
		assert.True(t, strings.Contains(logs.String(), "Job execution failed"), logs.String())
		assert.True(t, strings.Contains(logs.String(), "synthetic failure"))
	})
}
