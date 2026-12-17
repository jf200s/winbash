package client

// 本文件钉的是**启动锁与 ensureDaemonExcept 的自愈循环**:
//   - acquireStartLock:抢锁 / 放锁 / alreadyUp / 陈旧锁接管;
//   - ensureDaemonExcept:残留端口文件指向死地址时,一次都不许把它交回来,
//     无论是「等锁期间别人交上来」还是「自己 spawn 之后等覆盖写」。
//
// 这些路径在生产里的失败形态是「连不上之后再连还是连不上」「8 个 client 起出
// 8 个 daemon」—— 没有崩溃、没有日志,只有原地打转和资源泄漏,回归了极难发现。
//
// 构造手法沿用 oneshot_test.go 的假 daemon 与端口文件。走到启动路径的用例注入
// 假启动器；真正的 --serve 自动启动和失败诊断由 CLI 端到端测试覆盖。

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"winbash/internal/ipc"
)

// liveDaemon 起一个正常应答的假 daemon,给「新 daemon 已就绪」的构造用。
func liveDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	return startFakeDaemon(t, func(conn net.Conn, seq int) {
		defer conn.Close()
		readRequest(t, conn)
		reply(t, conn, ipc.Response{OK: true})
	})
}

// acquireStartLock 的三个返回值各有各的契约,拆开各钉一个。
func TestAcquireStartLock(t *testing.T) {
	t.Run("抢到锁,release 删掉锁文件", func(t *testing.T) {
		ep := filepath.Join(t.TempDir(), "wb.port")
		release, alreadyUp, err := acquireStartLock(ep)
		if err != nil {
			t.Fatalf("空地上抢锁不该失败: %v", err)
		}
		if release == nil || alreadyUp {
			t.Fatalf("应当抢到锁: release==nil:%v alreadyUp=%v", release == nil, alreadyUp)
		}
		if _, serr := os.Stat(startLockPath(ep)); serr != nil {
			t.Fatalf("持锁期间锁文件应当存在: %v", serr)
		}
		release()
		if _, serr := os.Stat(startLockPath(ep)); !os.IsNotExist(serr) {
			t.Fatalf("release 应当删掉自己建的锁文件, stat err = %v", serr)
		}
	})

	t.Run("别人持锁且端口文件已出现 → alreadyUp,别人的锁原样保留", func(t *testing.T) {
		dir := t.TempDir()
		ep := filepath.Join(dir, "wb.port")
		lockPath := startLockPath(ep)
		// 「别人」的锁:mtime 是新的,不会被当陈旧锁接管。
		if err := os.WriteFile(lockPath, []byte("999\n0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		writePortFile(t, ep, "127.0.0.1:62615", "tok")

		release, alreadyUp, err := acquireStartLock(ep)
		if err != nil {
			t.Fatalf("alreadyUp 不算失败: %v", err)
		}
		if !alreadyUp || release != nil {
			t.Fatalf("应当报 alreadyUp 且无锁可放: alreadyUp=%v release!=nil:%v", alreadyUp, release != nil)
		}
		if _, serr := os.Stat(lockPath); serr != nil {
			t.Fatalf("别人的锁不该被我们动: %v", serr)
		}
	})

	t.Run("陈旧锁(超过 staleLockBudget)被接管", func(t *testing.T) {
		ep := filepath.Join(t.TempDir(), "wb.port")
		lockPath := startLockPath(ep)
		if err := os.WriteFile(lockPath, []byte("被强杀的进程\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 把 mtime 拨到陈旧线之前,不用真的等 30s。
		old := time.Now().Add(-staleLockBudget - time.Minute)
		if err := os.Chtimes(lockPath, old, old); err != nil {
			t.Fatal(err)
		}

		release, alreadyUp, err := acquireStartLock(ep)
		if err != nil {
			t.Fatalf("陈旧锁应当被立即接管,而不是傻等到超时: %v", err)
		}
		if release == nil || alreadyUp {
			t.Fatalf("接管后应当持有自己的锁: release==nil:%v alreadyUp=%v", release == nil, alreadyUp)
		}
		release()
		if _, serr := os.Stat(lockPath); !os.IsNotExist(serr) {
			t.Fatalf("接管者的 release 应当删掉锁文件: %v", serr)
		}
	})

	t.Run("锁被接管后,原持锁者的 release 不删接管者的锁", func(t *testing.T) {
		ep := filepath.Join(t.TempDir(), "wb.port")
		lockPath := startLockPath(ep)
		release1, alreadyUp, err := acquireStartLock(ep)
		if err != nil {
			t.Fatalf("第一次抢锁不该失败: %v", err)
		}
		if release1 == nil || alreadyUp {
			t.Fatalf("第一次应当抢到锁: release==nil:%v alreadyUp=%v", release1 == nil, alreadyUp)
		}
		// 两次 acquire 之间必须拉开超过 Windows 壁钟的计时粒度(粗可到 ~15.6ms):
		// 同一进程 pid 必然相同,而接管者重建锁时写的 stamp 来自 time.Now() ——
		// 两次调用若落进同一个计时 tick,UnixNano() 相等,重建的锁内容就与原锁
		// 逐字节相同,release1 的回读比对会误判「还是我写下的锁」而把它删掉。
		// CI runner 上实测撞过一次(本机恰好始终跨 tick,没暴露)。
		time.Sleep(30 * time.Millisecond)
		// 把锁的 mtime 拨过陈旧线:模拟原持锁者被暂停超过 staleLockBudget,
		// 不用真的等 30s(上面「陈旧锁被接管」子测试同款手法)。
		old := time.Now().Add(-staleLockBudget - time.Minute)
		if err := os.Chtimes(lockPath, old, old); err != nil {
			t.Fatal(err)
		}
		release2, alreadyUp, err := acquireStartLock(ep)
		if err != nil {
			t.Fatalf("陈旧锁应当被第二次 acquire 接管: %v", err)
		}
		if release2 == nil || alreadyUp {
			t.Fatalf("第二次应当接管成功: release==nil:%v alreadyUp=%v", release2 == nil, alreadyUp)
		}
		// 此刻锁文件已是接管者重建的那把。同一测试进程 pid 相同,release1 靠
		// 时间戳行认出"这不是我写下的锁" —— 绝不能删,否则第三个进程就能并发 spawn。
		release1()
		if _, serr := os.Stat(lockPath); serr != nil {
			t.Fatalf("被接管后,原持锁者的 release 不该删锁文件: %v", serr)
		}
		// 接管者自己的 release 语义不变:照删。
		release2()
		if _, serr := os.Stat(lockPath); !os.IsNotExist(serr) {
			t.Fatalf("接管者的 release 应当删掉自己的锁: %v", serr)
		}
	})
}

// alreadyUp 也不许信死地址:等锁期间持锁者交上来的端口文件若是 deadAddr 本尊,
// 必须退回去继续等,直到出现**新**地址才返回。
//
// 这正是「删不掉的残留文件」缺陷的另一半:文件**可读**(所以 acquireStartLock
// 报 alreadyUp),但内容就是刚才连不上的那个地址 —— 信任它就是原样回到故障里。
// 锁文件由「别人」一直持着,所以这条只能走 alreadyUp 分支,不会碰 spawn。
func TestEnsureDaemonExceptDoesNotTrustDeadAddrFromLockHolder(t *testing.T) {
	dir := t.TempDir()
	ep := filepath.Join(dir, "wb.port")
	lockPath := startLockPath(ep)
	dead := deadAddr(t)

	writePortFile(t, ep, dead, "stale-token")
	if err := os.WriteFile(lockPath, []byte("999\n0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	live := liveDaemon(t)
	// 「持锁者」100ms 后做它起好 daemon 后的第一件事:覆盖写端口文件。
	go func() {
		time.Sleep(100 * time.Millisecond)
		if werr := os.WriteFile(ep, []byte(live.addr+"\nfresh-token\n"), 0o600); werr != nil {
			t.Errorf("模拟持锁者写端口文件: %v", werr)
		}
	}()

	info, err := ensureDaemonExcept(ep, dead, 0)
	if err != nil {
		t.Fatalf("持锁者起好新 daemon 后应当拿到它: %v", err)
	}
	if info.addr != live.addr {
		t.Fatalf("返回的 addr = %q,期望新 daemon 的 %q(死地址 %q 一次都不该被交回来)",
			info.addr, live.addr, dead)
	}
	if info.token != "fresh-token" {
		t.Fatalf("返回的 token = %q,期望 fresh-token", info.token)
	}
	// alreadyUp 路径没有锁可放:别人的锁必须原样保留。
	if _, serr := os.Stat(lockPath); serr != nil {
		t.Fatalf("alreadyUp 时不该动别人的锁: %v", serr)
	}
}

// 下面三条钉的是启动等待的退避序列:2ms → 5ms → 10ms → 20ms,之后一直停在 20ms。
//
// 断言不靠墙钟时间(那样既慢又 flaky):把包级 pollSleep 换成**只记录时长、不真睡**
// 的假 sleep,让三个等待循环各自转满 6 轮,再由假 sleep 把「daemon 已经好了」的
// 现场补上,让循环以正常路径退出。三条各钉一处 —— 等别的进程放锁(acquireStartLock)、
// 等锁持有者把新地址写进端口文件(ensureDaemonExcept 的 alreadyUp 分支)、
// 等自己 spawn 出来的 daemon 覆盖写(同函数的 spawn 之后那一圈)。
func TestStartupWaitPollsWithExponentialBackoff(t *testing.T) {
	want := []time.Duration{
		2 * time.Millisecond, 5 * time.Millisecond, 10 * time.Millisecond,
		20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond,
	}
	assertSeq := func(t *testing.T, got []time.Duration) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("睡了几轮 = %d(%v),期望 %d 轮", len(got), got, len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("第 %d 轮睡了 %v,期望 %v(整条序列 = %v)", i+1, got[i], want[i], got)
			}
		}
	}

	t.Run("等别的进程放锁", func(t *testing.T) {
		ep := filepath.Join(t.TempDir(), "wb.port")
		// 「别人」的锁:mtime 是新的,不会被当陈旧锁接管,于是每一轮都走到 sleep。
		if err := os.WriteFile(startLockPath(ep), []byte("999\n0\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var slept []time.Duration
		orig := pollSleep
		pollSleep = func(d time.Duration) {
			slept = append(slept, d)
			if len(slept) == len(want) {
				writePortFile(t, ep, "127.0.0.1:62615", "tok")
			}
		}
		t.Cleanup(func() { pollSleep = orig })

		release, alreadyUp, err := acquireStartLock(ep)
		if err != nil {
			t.Fatalf("端口文件出现后应当报 alreadyUp: %v", err)
		}
		if release != nil || !alreadyUp {
			t.Fatalf("应当报 alreadyUp 且无锁可放: alreadyUp=%v release!=nil:%v", alreadyUp, release != nil)
		}
		assertSeq(t, slept)
	})

	t.Run("等锁持有者写新地址", func(t *testing.T) {
		dir := t.TempDir()
		ep := filepath.Join(dir, "wb.port")
		dead := deadAddr(t)
		writePortFile(t, ep, dead, "stale-token")
		if err := os.WriteFile(startLockPath(ep), []byte("999\n0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		live := liveDaemon(t)

		var slept []time.Duration
		orig := pollSleep
		pollSleep = func(d time.Duration) {
			slept = append(slept, d)
			if len(slept) == len(want) {
				if werr := os.WriteFile(ep, []byte(live.addr+"\nfresh-token\n"), 0o600); werr != nil {
					t.Errorf("模拟持锁者写端口文件: %v", werr)
				}
			}
		}
		t.Cleanup(func() { pollSleep = orig })

		info, err := ensureDaemonExcept(ep, dead, 0)
		if err != nil {
			t.Fatalf("持锁者起好新 daemon 后应当拿到它: %v", err)
		}
		if info.addr != live.addr {
			t.Fatalf("返回的 addr = %q,期望 %q", info.addr, live.addr)
		}
		assertSeq(t, slept)
	})

	t.Run("等自己 spawn 出来的 daemon", func(t *testing.T) {
		ep := filepath.Join(t.TempDir(), "wb.port")
		dead := deadAddr(t)
		writePortFile(t, ep, dead, "stale-token")
		live := liveDaemon(t)

		var slept []time.Duration
		orig := pollSleep
		pollSleep = func(d time.Duration) {
			slept = append(slept, d)
			if len(slept) == len(want) {
				if werr := os.WriteFile(ep, []byte(live.addr+"\nfresh-token\n"), 0o600); werr != nil {
					t.Errorf("模拟新 daemon 覆盖写端口文件: %v", werr)
				}
			}
		}
		t.Cleanup(func() { pollSleep = orig })

		info, err := ensureDaemonExceptWithStarter(ep, dead, 0, fakeRunningDaemon)
		if err != nil {
			t.Fatalf("新地址出现后应当返回它: %v", err)
		}
		if info.addr != live.addr {
			t.Fatalf("返回的 addr = %q,期望 %q", info.addr, live.addr)
		}
		assertSeq(t, slept)
	})
}

// holderWait 跨外层迭代累积、spawnWait 每轮重置 —— 把这两个方向一起钉住。
//
// 构造:先让 alreadyUp 分支转满 5 轮(holderWait 已经走到封顶的 20ms),第 5 轮睡完
// 把「别人」的锁删掉 —— 于是下一次外层迭代抢到锁、走进 spawn 之后那一圈。那一圈必须
// **从头**退避:第 6 次 sleep 是 2ms。若它复用了 holderWait,量到的会是 20ms(已封顶),
// 也就是三处共用一个退避器 —— 那正是这条要挡的退化。
func TestEnsureDaemonExceptResetsBackoffBetweenItsTwoWaits(t *testing.T) {
	dir := t.TempDir()
	ep := filepath.Join(dir, "wb.port")
	dead := deadAddr(t)
	writePortFile(t, ep, dead, "stale-token")
	lockPath := startLockPath(ep)
	if err := os.WriteFile(lockPath, []byte("999\n0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	live := liveDaemon(t)

	const holderRounds = 5
	want := []time.Duration{
		2 * time.Millisecond, 5 * time.Millisecond, 10 * time.Millisecond,
		20 * time.Millisecond, 20 * time.Millisecond, // holderWait:跨外层迭代累积到封顶
		2 * time.Millisecond, 5 * time.Millisecond, 10 * time.Millisecond, // spawnWait:从头再来
	}

	var slept []time.Duration
	orig := pollSleep
	pollSleep = func(d time.Duration) {
		slept = append(slept, d)
		switch len(slept) {
		case holderRounds:
			// 「别人」放锁:下一轮外层迭代就能抢到锁,走进 spawn 之后那一圈。
			if rerr := os.Remove(lockPath); rerr != nil {
				t.Errorf("删掉别人的锁: %v", rerr)
			}
		case len(want):
			if werr := os.WriteFile(ep, []byte(live.addr+"\nfresh-token\n"), 0o600); werr != nil {
				t.Errorf("模拟新 daemon 覆盖写端口文件: %v", werr)
			}
		}
	}
	t.Cleanup(func() { pollSleep = orig })

	info, err := ensureDaemonExceptWithStarter(ep, dead, 0, fakeRunningDaemon)
	if err != nil {
		t.Fatalf("新地址出现后应当返回它: %v", err)
	}
	if info.addr != live.addr {
		t.Fatalf("返回的 addr = %q,期望 %q", info.addr, live.addr)
	}
	if len(slept) != len(want) {
		t.Fatalf("睡了几轮 = %d(%v),期望 %d 轮", len(slept), slept, len(want))
	}
	for i := range want {
		if slept[i] != want[i] {
			t.Fatalf("第 %d 轮睡了 %v,期望 %v(整条序列 = %v)", i+1, slept[i], want[i], slept)
		}
	}
}

// pollSleep 是三处等待循环唯一的「别忙等」保证:默认绑定必须真的睡。
//
// 上面几条测试都把 pollSleep 换成了假实现,恰好把默认绑定本身漏掉 —— 一旦有人把
// client.go:37 改成空转(或把它接到别的东西上),三处循环就退化成 ensureDaemonExcept
// 注释里明写要防的纯忙等,而没有一条测试会红。
//
// 只断言下界:机器负载只会让 sleep 更久,不会让这条假红。
func TestPollSleepDefaultActuallySleeps(t *testing.T) {
	const d = 50 * time.Millisecond
	start := time.Now()
	pollSleep(d)
	if elapsed := time.Since(start); elapsed < d {
		t.Fatalf("pollSleep(%v) 只花了 %v —— 默认绑定不是 time.Sleep,"+
			"三处启动等待会退化成纯忙等", d, elapsed)
	}
}

// 抢到锁、重读仍不信(还是死地址)→ 真的去 spawn,然后等的是「端口文件里出现
// 非 deadAddr 的地址」,等到了就放锁返回。
//
// 若这里的判据退化成「文件存在就信」,它会立刻把死地址交回来；若不等待,
// 它也拿不到假 daemon 发布的新地址。
func TestEnsureDaemonExceptSpawnsAndWaitsForFreshAddr(t *testing.T) {
	dir := t.TempDir()
	ep := filepath.Join(dir, "wb.port")
	dead := deadAddr(t)
	writePortFile(t, ep, dead, "stale-token")

	live := liveDaemon(t)
	go func() {
		time.Sleep(300 * time.Millisecond)
		if werr := os.WriteFile(ep, []byte(live.addr+"\nfresh-token\n"), 0o600); werr != nil {
			t.Errorf("模拟新 daemon 覆盖写端口文件: %v", werr)
		}
	}()

	info, err := ensureDaemonExceptWithStarter(ep, dead, 0, fakeRunningDaemon)
	if err != nil {
		t.Fatalf("新地址出现后应当返回它: %v", err)
	}
	if info.addr != live.addr || info.token != "fresh-token" {
		t.Fatalf("addr=%q token=%q,期望 %q / fresh-token", info.addr, info.token, live.addr)
	}
	// 这条路径的锁是我们自己抢的:返回前必须已经放掉。
	if _, serr := os.Stat(startLockPath(ep)); !os.IsNotExist(serr) {
		t.Fatalf("自己抢的锁应当在返回前放掉, stat err = %v", serr)
	}
}

func fakeRunningDaemon(string, time.Duration) (*daemonStartup, error) {
	return &daemonStartup{checkExit: func() (bool, error) { return false, nil }}, nil
}

func TestDaemonStartupEarlyExitReturnsBoundedStderr(t *testing.T) {
	ep := filepath.Join(t.TempDir(), "wb.port")
	started := &daemonStartup{}
	_, _ = started.Write([]byte("discard first"))
	chunk := strings.Repeat("x", startupStderrMax)
	_, _ = started.Write([]byte(chunk[:len(chunk)/2]))
	_, _ = started.Write([]byte(chunk[len(chunk)/2:]))
	_, _ = started.Write([]byte("\nUSERNAME 为空\x1b"))
	sentinel := errors.New("exit status 1")
	started.checkExit = func() (bool, error) { return true, sentinel }

	_, err := ensureDaemonExceptWithStarter(ep, "", 0, func(string, time.Duration) (*daemonStartup, error) {
		return started, nil
	})
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "USERNAME 为空") ||
		!strings.Contains(err.Error(), "stderr 尾部") || strings.Contains(err.Error(), "discard first") ||
		strings.Contains(err.Error(), "\x1b") || len(started.stderr) > startupStderrMax {
		t.Fatalf("未返回受限且已转义的启动诊断: %v (stderr bytes = %d)", err, len(started.stderr))
	}
	if _, err := os.Stat(startLockPath(ep)); !os.IsNotExist(err) {
		t.Fatalf("失败后未释放启动锁: %v", err)
	}
}
