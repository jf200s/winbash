package client

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// 假启动器只控制子进程状态；虚拟时钟让真实启动循环照常轮询，不依赖墙钟或子进程调度。
func TestDaemonStartupSuccessfulExitBeforeEndpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ep := filepath.Join(t.TempDir(), "wb.port")
		before := time.Now()
		var polls, closed int
		start := func(string, time.Duration) (*daemonStartup, error) {
			return &daemonStartup{
				checkExit: func() (bool, error) {
					polls++
					return true, nil // 子进程退出码为 0,但从未发布端点。
				},
				release: func() { closed++ },
			}, nil
		}

		info, err := ensureDaemonExceptWithStarter(ep, "", 0, start)
		if info != (endpointInfo{}) || err == nil || !strings.Contains(err.Error(), "进程正常退出，但未就绪") {
			t.Fatalf("正常退出不代表启动成功: info=%+v err=%v", info, err)
		}
		if elapsed := time.Since(before); elapsed != 0 || polls != 1 {
			t.Fatalf("应在首轮立即报告退出: elapsed=%v polls=%d", elapsed, polls)
		}
		if closed != 1 {
			t.Fatalf("应当关闭一次子进程启动诊断: closed=%d", closed)
		}
		if _, err := os.Stat(startLockPath(ep)); !os.IsNotExist(err) {
			t.Fatalf("提前退出后应释放启动锁: stat err=%v", err)
		}
	})
}

func TestDaemonStartupBudgetReturnsStderr(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ep := filepath.Join(t.TempDir(), "wb.port")
		const wantBudget = 20 * time.Second
		const allowedPollOvershoot = 20 * time.Millisecond
		var spawnedAt time.Time
		var closed int
		start := func(string, time.Duration) (*daemonStartup, error) {
			spawnedAt = time.Now()
			started := &daemonStartup{
				checkExit: func() (bool, error) {
					if time.Since(spawnedAt) > wantBudget+allowedPollOvershoot {
						t.Fatal("超过了启动预算仍在轮询")
					}
					return false, nil // 子进程活着,但永远不发布端点。
				},
				release: func() { closed++ },
			}
			_, _ = started.Write([]byte("still preparing endpoint\n"))
			return started, nil
		}

		info, err := ensureDaemonExceptWithStarter(ep, "", 0, start)
		if info != (endpointInfo{}) || err == nil || !strings.Contains(err.Error(), "daemon 在 20s 内没有起来") ||
			!strings.Contains(err.Error(), "still preparing endpoint") {
			t.Fatalf("超时应返回实际等待预算和启动 stderr: info=%+v err=%v", info, err)
		}
		if elapsed := time.Since(spawnedAt); elapsed < wantBudget || elapsed > wantBudget+allowedPollOvershoot {
			t.Fatalf("超时应等待完整预算,只允许最后一轮退避越界: elapsed=%v", elapsed)
		}
		if closed != 1 {
			t.Fatalf("应当关闭一次子进程启动诊断: closed=%d", closed)
		}
		if _, err := os.Stat(startLockPath(ep)); !os.IsNotExist(err) {
			t.Fatalf("启动超时后应释放启动锁: stat err=%v", err)
		}
	})
}
