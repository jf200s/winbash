// `Serve` 与 `watchdog` 的入口边界。
//
// 这两处都是"参数不对时怎么办"的分支,平时不执行,但错了会静默降级:
//   - Serve 写不出端口文件却继续跑 → client 找不到 daemon,而错误只是"连不上";
//   - watchdog 在 idle<=0 时还去判空闲 → daemon 启动就自退(`--idle 0` 的语义是"不空闲退出")。

package daemon

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"winbash/internal/client"
)

// ★ 写不出端口文件时 Serve 必须**立刻报错返回**,不能继续跑。
//
// 实测(`winbash --serve --endpoint <不存在的目录>\x.port`,2026-12-08):
//
//	rc=1
//	stderr="winbash: serve: daemon: 创建端口文件失败: open <...>\no-such-subdir\deep\x.port:
//	  The system cannot find the path specified."
//
// 措辞是「创建端口文件失败」而不是「写端口文件失败」:实现先用 os.OpenFile 建空文件,
// 收紧 ACL 通过后才写地址与 token —— 路径不存在在这一步就失败,轮不到写 token。
//
// 为什么必须响亮失败:端口文件是 client 找到 daemon 的唯一途径。写不出来还继续跑,
// 就是一个谁都连不上、只能等空闲退出的孤儿进程 —— 而使用者看到的只是
// "connect 失败",根本不知道原因在这个目录上。
func TestServeFailsWhenEndpointUnwritable(t *testing.T) {
	// 一个不存在的目录 → os.OpenFile 建空文件必然失败。
	ep := filepath.Join(t.TempDir(), "no-such-subdir", "deep", "winbash.port")

	err := Serve(ep, time.Minute, DefaultReadTimeout)
	if err == nil {
		t.Fatal("端口文件写不出来,Serve 却返回了 nil(会留下一个连不上的孤儿进程)")
	}
	errText := err.Error()
	if !strings.Contains(errText, "端口文件") {
		t.Fatalf("错误信息没点明是端口文件的问题: %v", err)
	}
	// 要带上那个路径 —— 否则使用者不知道该修哪个目录。
	if !strings.Contains(errText, "no-such-subdir") {
		t.Fatalf("错误信息没带上失败的路径: %v", err)
	}
}

// ★ 收紧不了端口文件 ACL 时 Serve 必须**拒绝启动**,且磁盘上不留端口文件。
//
// 为什么必须拒绝:端口文件里是地址 + token,ACL 未收紧时同机低权限进程(沙箱组)
// 读得到 token,等于绕过整个鉴权。比起"带着暴露窗口继续服务",不如让 daemon 起不来 ——
// 这是本项目「不静默做错事」的底线。
//
// 用不存在的 USERNAME 让 icacls /grant:r 稳定失败(账户名解析不出来)。
func TestServeRefusesToStartWhenIcaclsFails(t *testing.T) {
	if _, err := exec.LookPath("icacls"); err != nil {
		t.Skip("本机没有 icacls: " + err.Error())
	}
	t.Setenv("USERNAME", "winbash-no-such-user-xyz")
	ep := filepath.Join(t.TempDir(), "wb.port")

	err := Serve(ep, time.Minute, DefaultReadTimeout)
	if err == nil {
		t.Fatal("收紧 ACL 失败,Serve 却返回了 nil(会带着未收紧 ACL 的端口文件服务)")
	}
	if !strings.Contains(err.Error(), "收紧端口文件权限") || !strings.Contains(err.Error(), "拒绝启动") {
		t.Fatalf("错误信息没说清问题与处置: %v", err)
	}
	// 判据的核心:不得留下端口文件 —— 剩下的空文件也可能被误当成"daemon 在跑",
	// 而含 token 的文件一旦留下,本次的修复就形同虚设。
	if _, statErr := os.Stat(ep); statErr == nil {
		b, _ := os.ReadFile(ep)
		t.Fatalf("收紧失败后端口文件仍然存在,内容=%q", b)
	} else if !os.IsNotExist(statErr) {
		t.Fatalf("检查端口文件是否存在时出错: %v", statErr)
	}
}

// ★ 拿不到 USERNAME(构造不出授权参数)同样视为「无法收紧」:拒绝启动、不写 token。
func TestServeRefusesToStartWithoutUsername(t *testing.T) {
	t.Setenv("USERNAME", "")
	ep := filepath.Join(t.TempDir(), "wb.port")

	err := Serve(ep, time.Minute, DefaultReadTimeout)
	if err == nil {
		t.Fatal("USERNAME 为空导致无从收紧 ACL,Serve 却返回了 nil")
	}
	if !strings.Contains(err.Error(), "USERNAME") || !strings.Contains(err.Error(), "拒绝启动") {
		t.Fatalf("错误信息没说清问题与处置: %v", err)
	}
	if _, statErr := os.Stat(ep); statErr == nil {
		b, _ := os.ReadFile(ep)
		t.Fatalf("拒绝启动后端口文件仍然存在,内容=%q", b)
	} else if !os.IsNotExist(statErr) {
		t.Fatalf("检查端口文件是否存在时出错: %v", statErr)
	}
}

// ★ 收紧 ACL 必须发生在**写 token 之前**:收紧时磁盘上的端口文件必须还是空文件。
//
// 这是本轮的头号安全主张,但「收紧失败拒绝启动」证不到它 —— 先写 token 再收紧、
// 收紧失败后照样删文件,同样能满足那几条断言。所以这里直接观察顺序:
//
//	PATH 最前放一个假 icacls(本测试二进制改名),它先把**此刻**端口文件的内容
//	记到 WINBASH_TEST_ICACLS_LOG,然后像失败的 icacls 一样 exit 1。
//
// Serve 若先写 token 再收紧,假 icacls 读到的就是「地址+token」;正确实现读到的是
// 刚建好的空文件(两次收紧里的**第一次**,此时 token 还没写)。
// 失败发生在第一次收紧,第二次收紧与写 token 都不会执行。
func TestServeRestrictsBeforeWritingToken(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fakeDir := t.TempDir()
	fake := filepath.Join(fakeDir, "icacls.exe")
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatalf("读测试二进制: %v", err)
	}
	if err := os.WriteFile(fake, data, 0o755); err != nil {
		t.Fatalf("部署假 icacls: %v", err)
	}

	logPath := filepath.Join(t.TempDir(), "seen-at-restrict.txt")
	t.Setenv("WINBASH_TEST_ICACLS_LOG", logPath)
	oldPath := os.Getenv("PATH")
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+oldPath)

	ep := filepath.Join(t.TempDir(), "wb.port")
	if err := Serve(ep, time.Minute, DefaultReadTimeout); err == nil {
		t.Fatal("假 icacls 必失败,Serve 却返回了 nil")
	}

	b, rerr := os.ReadFile(logPath)
	if rerr != nil {
		t.Fatalf("假 icacls 没有被调用(收紧步骤被跳过?): %v", rerr)
	}
	if got := strings.TrimSpace(string(b)); got != "" {
		t.Fatalf("收紧 ACL 时端口文件里已有内容(%q)—— token 在 ACL 收紧之前就落盘了;"+
			"这正是「先收紧再写 token」要消灭的暴露窗口", got)
	}
}

// ★ `idle <= 0` 时 watchdog 必须**立刻**返回(不启用空闲退出)。
//
// `--idle 0` 的语义是"不要因为空闲而退"。若 watchdog 照样跑起来,判据
// `time.Since(lastUsed) >= d.idle` 在 idle=0 时**恒为真**,daemon 会在第一个
// tick 就自退 —— 一条长命令跑到一半 daemon 就没了。
//
// **这条测试返工过一次**:第一版只断言"watchdog 会返回"(5s 窗口),结果变异验证
// 抓不住 —— 因为变异后它仍然会返回,只是**晚 1 秒**(ticker 触发后 shutdown 关掉
// done,循环下一轮命中 <-d.done 就退出)。那种"晚一点返回"正是 bug 本身,而宽松的
// 断言把它当成了正确行为,是典型的假绿。
//
// 现在断言的是"**立刻**返回":正确实现是纯 return(微秒级),起了 ticker 的实现
// 最快也要一个 tick(≥1s)。两者差三个数量级,100ms 的上限不会误伤。
func TestWatchdogNoOpsWhenIdleDisabled(t *testing.T) {
	for _, idle := range []time.Duration{0, -time.Second} {
		d := newTestDaemon()
		d.idle = idle
		// started/lastUsed 留零值也无妨:这个分支应当在读它们之前就返回。

		returned := make(chan struct{})
		go func() {
			d.watchdog()
			close(returned)
		}()

		start := time.Now()
		select {
		case <-returned:
			if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
				t.Fatalf("idle=%v 时 watchdog 用了 %v 才返回 —— "+
					"它起了 ticker,会在第一个 tick 就把 daemon 判成空闲并退出",
					idle, elapsed)
			}
			// 顺带确认它没有把 daemon 关停:done 必须还开着。
			select {
			case <-d.done:
				t.Fatalf("idle=%v 时 watchdog 把 daemon 关停了 —— "+
					"`--idle 0` 的语义是不因空闲退出", idle)
			default:
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("idle=%v 时 watchdog 没有返回 —— "+
				"它会在第一个 tick 就把 daemon 判成空闲并退出", idle)
		}
	}
}

// ★ `idle > 0` 时 watchdog 必须**继续跑**,直到 done 关闭。
//
// 上面那条如果实现成"watchdog 一律立刻返回",空闲退出就彻底失效了 ——
// 而那条测试抓不到(它只验证 idle<=0 时返回)。这里补另一个方向。
func TestWatchdogKeepsRunningUntilDone(t *testing.T) {
	d := newTestDaemon()
	d.idle = time.Hour // 一小时不会到,所以它只会因 done 而退出
	d.lastUsed = time.Now()

	returned := make(chan struct{})
	go func() {
		d.watchdog()
		close(returned)
	}()

	// 给它一点时间进入 select 循环,然后确认它**没有**提前返回。
	select {
	case <-returned:
		t.Fatal("idle>0 时 watchdog 不该立刻返回(否则空闲退出失效)")
	case <-time.After(300 * time.Millisecond):
	}

	// 关闭 done 之后它必须退出,否则每起一个 daemon 就漏一个 goroutine。
	close(d.done)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("done 关闭后 watchdog 没有退出(goroutine 泄漏)")
	}
}

// ★ `readTimeout <= 0` 时 Serve 必须退回默认值,而不是"不设读预算"。
//
// 传 0 的意思是"没指定",不是"关掉保护"。若照着 0 走,handleConn 里那段
// `if readTimeout > 0` 会被整个跳过,于是"连上不说活的连接"能白占一个 goroutine
// 与一个 fd 直到对端消失 —— 正是 DefaultReadTimeout 要挡的攻击面。
//
// **这条测试返工过一次**(记下来,免得再犯):
// 第一版是"用 0 起服务,然后跑一条命令看它成功"。那条断言**没有鉴别力** ——
// 兜底漏掉时 daemon 照样能服务,只是不设读预算,所以它永远是绿的。
//
// 现在改成用**静默连接**去区分两条实现:
//   - 兜底生效(-1 → 5s):连接 1s 内活着(没被立刻断),约 5s 后被 daemon 关掉;
//   - 兜底漏掉但把 -1 直接给 SetReadDeadline:deadline 早已过期 → 1s 内立刻被断;
//   - 兜底漏掉且跳过设置:连接永不关闭 → 8s 窗口内读不到 EOF。
//
// 三个方向都被覆盖。窗口给得很宽(1s / 3~8s),不靠抢时序。
func TestServeDefaultsReadTimeoutWhenNonPositive(t *testing.T) {
	ep := uniqueEndpoint(t)
	// 传负数 —— 比 0 更能说明"非正值一律兜底",而不是恰好 0 被特判。
	go func() { _ = Serve(ep, time.Minute, -1) }()
	waitForEndpoint(t, ep, 10*time.Second)
	t.Cleanup(func() { _ = client.Stop(ep) })

	addr, _ := readEndpointFile(t, ep)
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// 1) 1 秒内必须**还活着**:若把 -1 当成 deadline 直接用,它早就过期了。
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("静默连接居然读到了数据")
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("静默连接在 1s 内就被断开了(%v)—— "+
			"说明 -1 被当成读 deadline 直接用了,而不是兜底成 %v", err, DefaultReadTimeout)
	}

	// 2) 8 秒内必须被 daemon 关掉(兜底值 5s)。读不到 EOF 就意味着压根没设读预算。
	_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
	start := time.Now()
	_, err = conn.Read(make([]byte, 1))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("静默连接读到了数据,不该有")
	}
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("静默连接 8s 内没被关闭 —— readTimeout<=0 没有兜底成 %v,"+
			"「连上不说活」的连接会白占一个 goroutine 与一个 fd", DefaultReadTimeout)
	}
	// 兜底值是 5s:给 (3s, 8s) 的宽松窗口,既能排除"立刻断",也能排除"更长的值"。
	if elapsed < 3*time.Second {
		t.Fatalf("静默连接只撑了 %v 就被关,不像 %v 的兜底", elapsed, DefaultReadTimeout)
	}
}
