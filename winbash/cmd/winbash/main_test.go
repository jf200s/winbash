package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"winbash/internal/daemon"
	"winbash/internal/ipc"
	"winbash/internal/shell"
)

// TestMain 先摘掉 WINBASH_SESSION 与 WINBASH_SESSION_NAME。
//
// 本包测的是 **CLI 自己的行为**,而它经常在 winbash 会话里被跑 —— README「开发」节
// 给的命令就是 `go test ./...`,而那时执行它的 shell 正是 winbash。③ 层会把
// EnvNested=1 派给所有子进程,测试进程继承下来后,client 把每次调用都当成"嵌套",
// `--status`/`--stop` 刻意拒绝,于是 3 条 daemon 管理用例必然红 ——
// 而且失败信息看着像产品 bug(用户就这么撞上过)。
//
// 用 TestMain 而不是每个用例 t.Setenv:这个包**每一个**用例都该在非嵌套前提下跑,
// 一处声明比 N 处复制更难漏。测试对自身环境的要求要自己说,不能靠"你恰好在 Git Bash 里跑"。
func TestMain(m *testing.M) {
	_ = os.Unsetenv(shell.EnvNested)
	// WINBASH_SESSION_NAME 是 --session 的默认值来源:不摘掉的话,预热命令会落进一个
	// **具名**会话,白占一个名额,TestSessionLimitIsRejected 就会在第 16 个而不是第 17
	// 个报上限 —— 而那条错误信息会把人引向"上限算错了",不是"环境没清干净"。
	_ = os.Unsetenv("WINBASH_SESSION_NAME")
	code := m.Run()
	cleanupSharedWinbash()
	os.Exit(code)
}

// run 现在接收 args 与 stdout/stderr,所以能直接在测试里驱动 —— 这填掉了审计报告
// 点出的 cmd/winbash 0% 覆盖。原先它读**全局** flag.CommandLine 且只写 os.Stdout/
// os.Stderr:既不能重复调用(第二次注册同名 flag 会 panic),也没法断言输出。
//
// 不把 main() 本身纳入覆盖:那要构建真 exe 再 os/exec 跑它,而子进程的覆盖率
// 不会回传给 go test(除非 go build -cover + GOCOVERDIR 那一套),收益不抵复杂度。
// main 现在只剩一行 os.Exit(run(...))。
func runCLI(t *testing.T, args ...string) (code int, out, errOut string) {
	t.Helper()
	var o, e bytes.Buffer
	code = run(args, &o, &e)
	return code, o.String(), e.String()
}

func tmpEndpoint(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "test.port")
}

// startDaemon 在测试进程里直接起一个真 daemon。
//
// 为什么必须这样:run 走的 client 在端口文件不存在时会 spawnDaemon(),而后者用
// os.Executable() —— 在测试进程里那是 winbash.test,它不认识 --serve,于是端口文件
// 永远不出现,每条用例都要干等到 startupBudget(20s)才失败(实测就是这么挂的)。
// 自己把 daemon 起起来,run 就走"连上已有 daemon"这条正常路径。
//
// 代价:spawnDaemon 那条"daemon 不在就把它拉起来"的路径仍然没有回归网。要覆盖它
// 得构建真 exe,那是 daemon 包之外的事,已记在 progress 账本里。
func startDaemon(t *testing.T, ep string) {
	t.Helper()
	go func() { _ = daemon.Serve(ep, time.Minute, daemon.DefaultReadTimeout) }()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		// 不能只看"文件存在":Serve 现在**先建空文件 → 收紧 ACL(icacls 子进程,几十毫秒)
		// → 再写地址+token → 再收紧一次**。空文件那一刻端点还不可用 —— 只等文件出现
		// 会让紧跟着的 --status 读到空内容,报「端口文件 … 不存在」(集成门禁实测红过)。
		// 判据与 internal/daemon/daemon_test.go 的 waitForEndpoint、guard_test.go 的
		// readEndpointFile 同形:首行 trim 后非空,且至少两行(地址 + token)。
		if b, err := os.ReadFile(ep); err == nil {
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			if len(lines) >= 2 && strings.TrimSpace(lines[0]) != "" {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("daemon 没在 10s 内写出端口文件")
}

// sanitize 是纯函数,顺手把边界钉住 —— 本机用户名就带空格("Test User"),
// 端口文件名靠它才合法。
func TestSanitizeKeepsOnlySafeCharacters(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Test User", "Test_User"},
		{"a-b_c9", "a-b_c9"},
		{"张三", "__"},    // 非 ASCII 每个 rune 换一个下划线
		{"", "default"}, // 全空时给个兜底,而不是空文件名
		{"  ", "__"},
	}
	for _, c := range cases {
		if got := sanitize(c.in); got != c.want {
			t.Errorf("sanitize(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// 端口文件名要能安全落地:不带空格、不带路径分隔符。
func TestDefaultEndpointIsAUsableFileName(t *testing.T) {
	got := defaultEndpoint()
	base := filepath.Base(got)
	if !strings.HasPrefix(base, "winbash-") || !strings.HasSuffix(base, ".port") {
		t.Fatalf("命名不符: %q", base)
	}
	if strings.ContainsAny(base, ` \/:*?"<>|`) {
		t.Fatalf("文件名里有非法字符: %q", base)
	}
}

func TestNoScriptIsAUsageError(t *testing.T) {
	code, out, errOut := runCLI(t)
	if code != 2 {
		t.Fatalf("code=%d want 2", code)
	}
	if out != "" {
		t.Fatalf("不该有 stdout 输出: %q", out)
	}
	if !strings.Contains(errOut, "用法") {
		t.Fatalf("stderr 该给用法提示: %q", errOut)
	}
}

func TestUnknownFlagIsAUsageError(t *testing.T) {
	code, _, errOut := runCLI(t, "--definitely-not-a-flag")
	if code != 2 {
		t.Fatalf("code=%d want 2 (不认识的 flag 必须报错,不能静默忽略)", code)
	}
	if errOut == "" {
		t.Fatal("该有 stderr 输出")
	}
}

func TestDiscoveryCommandsLocalStableAndSideEffectFree(t *testing.T) {
	// 缺 Git / PowerShell、中文工作目录下都应成功，且不启动 daemon 或创建端点文件。
	t.Setenv("PATH", "")
	chdir := filepath.Join(t.TempDir(), "中文 目录")
	if err := os.MkdirAll(chdir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(chdir)

	runTwice := func(args ...string) (string, string) {
		t.Helper()
		code, out, errOut := runCLI(t, args...)
		if code != 0 || errOut != "" {
			t.Fatalf("%v: exit=%d out=%q stderr=%q", args, code, out, errOut)
		}
		code2, out2, errOut2 := runCLI(t, args...)
		if code2 != 0 || errOut2 != "" || out2 != out {
			t.Fatalf("%v 第二次输出不稳定: exit=%d out=%q/%q stderr=%q", args, code2, out, out2, errOut2)
		}
		if strings.Contains(strings.ToLower(out), "token") {
			t.Fatalf("%v 输出不应包含 token 字样: %q", args, out)
		}
		return out, errOut
	}

	versionOut, _ := runTwice("--version")
	if !strings.HasPrefix(versionOut, "winbash version=") ||
		!strings.Contains(versionOut, fmt.Sprintf("protocol=%d", ipc.ProtoVersion)) {
		t.Fatalf("--version 输出不稳定格式: %q", versionOut)
	}

	helpOut, _ := runTwice("--help")
	if !strings.Contains(helpOut, "用法:") || !strings.Contains(helpOut, "--capabilities") ||
		!strings.Contains(helpOut, "--version") || len(helpOut) > 3000 {
		t.Fatalf("--help 应为简短可用帮助: %q", helpOut)
	}
	if code, out, errOut := runCLI(t, "-h"); code != 0 || out != helpOut || errOut != "" {
		t.Fatalf("-h 应与 --help 一致: exit=%d out=%q stderr=%q", code, out, errOut)
	}

	capText, _ := runTwice("--capabilities")
	for _, want := range []string{
		fmt.Sprintf("protocol=%d\n", ipc.ProtoVersion),
		"output_modes=batch,json,json-batch,text\n",
		"features=args,batch,batch-compress,batch-envelope,capabilities,detach,endpoint,forget-session,fresh,help,idle,json,json-batch,prewarm-pwsh,script,session,strict-cwd,timeout,version,wait\n",
	} {
		if !strings.Contains(capText, want) {
			t.Fatalf("--capabilities 文本缺少 %q:\n%s", want, capText)
		}
	}

	capJSON, _ := runTwice("--capabilities", "--json")
	var report struct {
		Schema           int                                           `json:"schema"`
		Program          string                                        `json:"program"`
		Version          string                                        `json:"version"`
		Protocol         int                                           `json:"protocol"`
		Platform         string                                        `json:"platform"`
		Features         []string                                      `json:"features"`
		OutputModes      []string                                      `json:"output_modes"`
		Dependencies     []struct{ Name, Status, Path, Detail string } `json:"dependencies"`
		NativeValidation map[string]string                             `json:"native_validation"`
	}
	if err := json.Unmarshal([]byte(capJSON), &report); err != nil {
		t.Fatalf("--capabilities --json 不是合法 JSON: %v\n%s", err, capJSON)
	}
	if report.Schema != 2 || report.Program != "winbash" ||
		report.Version == "" || report.Protocol != ipc.ProtoVersion ||
		!strings.Contains(report.Platform, "/") || len(report.Dependencies) != 2 || report.NativeValidation["acceptance"] == "" {
		t.Fatalf("能力清单字段异常: %+v", report)
	}
	for _, dep := range report.Dependencies {
		switch dep.Status {
		case "available":
			if dep.Path == "" || dep.Detail != "" {
				t.Fatalf("available dependency shape: %+v", dep)
			}
		case "missing":
			if dep.Path != "" || dep.Detail == "" {
				t.Fatalf("missing dependency shape: %+v", dep)
			}
		default:
			t.Fatalf("unexpected dependency status: %+v", dep)
		}
	}
	for _, list := range [][]string{report.Features, report.OutputModes} {
		if len(list) == 0 {
			t.Fatal("能力清单列表不能为空")
		}
		for i := 1; i < len(list); i++ {
			if list[i-1] >= list[i] {
				t.Fatalf("能力清单未稳定排序/去重: %v", list)
			}
		}
	}
}

func TestDiscoveryCommandsRejectExtraArguments(t *testing.T) {
	for _, args := range [][]string{
		{"--version", "-c", "echo hi"},
		{"--version", "extra"},
		{"--capabilities", "--status"},
		{"--status-json", "--fresh"},
		{"--status-json", "--strict-cwd"},
		{"--status-json", "--session", "named"},
		{"--status-json", "--batch"},
		{"--status-json", "--status"},
		{"--status-json", "--json"},
		{"--capabilities", "--endpoint", tmpEndpoint(t)},
		{"--capabilities", "extra"},
	} {
		code, out, errOut := runCLI(t, args...)
		if code != 2 || out != "" || errOut == "" {
			t.Errorf("%v: exit=%d out=%q stderr=%q, want exit=2 且仅 stderr", args, code, out, errOut)
		}
	}
}

func TestDiscoveryCommandsPropagateOutputWriteFailures(t *testing.T) {
	for _, args := range [][]string{
		{"--version"},
		{"--help"},
		{"--capabilities"},
		{"--capabilities", "--json"},
	} {
		var stderr bytes.Buffer
		stdout := &captureFailWriter{short: true}
		if code := run(args, stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "输出") {
			t.Errorf("%v: exit=%d stderr=%q", args, code, stderr.String())
		}
	}
}

// --fresh 只对「执行脚本」这条路有意义。和 --serve/--stop/--status 一起给时
// ★ --serve / --stop / --status 三者互斥,任意两个同用都是用法错误。
//
// 修之前它们按 if 顺序取第一个,而 `if serve` 在最前 —— 于是实测:
//
//	--serve --stop    → **真的去 serve 并常驻**(超时 4s 都没返回)
//	--serve --status  → 同样挂住
//
// 这比"忽略一个"严重得多:使用者想停掉 daemon,结果把自己挂在一个前台 daemon 上。
// 两个开关都在手边、以为可以一起给,是最容易踩的一种。
func TestControlFlagsAreMutuallyExclusive(t *testing.T) {
	// 守卫:本用例曾经**不带 `--endpoint`** 跑过 `--stop`。不带就用 defaultEndpoint(),
	// 也就是调用者正在用的那个 daemon —— 而本包经常在 winbash 会话里被跑(README
	// 「开发」节)。那时这条 --stop 会把承载 `go test` 自己的 daemon 停掉:表现是
	// `go test ./...` 只输出前几个包就断流、会话里的变量 / set -e / trap 一起没,
	// 而本用例照样 PASS。所以这里快照默认端点,结束时要求它**原样不动**。
	//
	// 这条守卫只在「默认端点正被某个 daemon 使用」时才有鉴别力(CI 上通常没有),
	// 但它恰好覆盖出事的那台机器:开发机上跑测试时 daemon 是常驻的。
	defaultEP := defaultEndpoint()
	before, beforeErr := os.ReadFile(defaultEP)
	t.Cleanup(func() {
		after, afterErr := os.ReadFile(defaultEP)
		if (beforeErr == nil) != (afterErr == nil) || !bytes.Equal(before, after) {
			t.Errorf("本用例改动了默认端点 %s:管理开关必须带 --endpoint,否则会停掉调用者自己的 daemon", defaultEP)
		}
	})

	combos := [][]string{
		{"--serve", "--stop"},
		{"--serve", "--status"},
		{"--stop", "--status"},
		{"--serve", "--stop", "--status"},
	}
	for _, c := range combos {
		// 这里不会真的挂住:互斥校验在 `if serve` 之前。若它退化了,这个测试会卡住 ——
		// go test 的默认超时会把整包判红,不会静默通过。
		code, _, errOut := runCLI(t, c...)
		if code != 2 {
			t.Errorf("%v: code=%d want 2(互斥的管理动作不能静默取第一个)", c, code)
		}
		if !strings.Contains(errOut, "互斥") {
			t.Errorf("%v: stderr 应当说明互斥,got %q", c, errOut)
		}
	}
	// 单独给的时候不能被误伤。
	//
	// 每条都显式指向**不存在的临时端点**:--stop / --status 在那种端点上返回 1
	// (不是 2),正好够验证「单独给不是用法错误」这件事,又不会碰到任何真实 daemon。
	for _, ctl := range []string{"--stop", "--status"} {
		if code, _, errOut := runCLI(t, ctl, "--endpoint", tmpEndpoint(t)); code == 2 {
			t.Errorf("单独 %s 不该是用法错误,stderr=%q", ctl, errOut)
		}
	}
}

// 报用法错误,而不是默默忽略 —— 静默忽略会让人以为隔离生效了。
func TestFreshWithControlFlagsIsAUsageError(t *testing.T) {
	for _, ctl := range []string{"--serve", "--stop", "--status"} {
		code, _, errOut := runCLI(t, "--fresh", ctl)
		if code != 2 {
			t.Errorf("--fresh %s: code=%d want 2 (组合不合法不能静默放过)", ctl, code)
		}
		if !strings.Contains(errOut, "--fresh") {
			t.Errorf("--fresh %s: stderr 应当说明冲突,got %q", ctl, errOut)
		}
	}
}

// 脚本(-c / --script / 位置参数)与 --json/-j 都只对「执行脚本」这条路有意义;
// --serve/--stop/--status 只用于 daemon 管理。同给时报用法错误,而不是静默只走管理
// 开关 —— 修之前 `-c 'echo hi' --status` 只回状态、脚本从不执行且无任何提示,
// `--json --status` 同样把 --json 静默吞掉。与 --fresh/--session 的组合守卫同一原则。
//
// 组合里凡涉 --stop/--status 的都指向**不存在的**临时端点:守卫在任何连接尝试之前
// 就退出 2,不会碰真实 daemon;若守卫退化,--stop/--status 会在那种端点上返回 1,
// 用例照样红,不会假绿。--serve 那条用**目录**当端点(TestServeFailsFastOnBadEndpoint
// 的做法):万一守卫退化也不会挂住一个前台 daemon。
func TestScriptAndJSONWithControlFlagsAreAUsageError(t *testing.T) {
	combos := [][]string{
		{"-c", "echo hi", "--status"},                                   // 修之前:只回状态,脚本不执行、无提示
		{"--script", "echo hi", "--stop", "--endpoint", tmpEndpoint(t)}, // --script 与 -c 同变量,也要算
		{"--endpoint", tmpEndpoint(t), "--stop", "echo", "hi"},          // 位置参数(写在 flag 之后)+ --stop
		{"--serve", "--endpoint", t.TempDir(), "echo", "hi"},            // 位置参数 + --serve
		{"--json", "--status", "--endpoint", tmpEndpoint(t)},            // 修之前:--json 被静默吞掉
		{"-j", "--stop", "--endpoint", tmpEndpoint(t)},                  // -j 与 --json 同变量,也要算
	}
	for _, c := range combos {
		code, _, errOut := runCLI(t, c...)
		if code != 2 {
			t.Errorf("%v: code=%d want 2 (组合不合法不能静默放过)", c, code)
		}
		if !strings.Contains(errOut, "daemon 管理") {
			t.Errorf("%v: stderr 应当说明管理开关只用于 daemon 管理, got %q", c, errOut)
		}
	}

	// 单独给管理开关不被误伤:在**不存在的**临时端点上 --status 返回 1(连不上),
	// 不是 2 —— 证明新守卫只拦「同给」,没有把合法的单用打成用法错误。
	if code, _, errOut := runCLI(t, "--status", "--endpoint", tmpEndpoint(t)); code == 2 {
		t.Errorf("单独 --status 不该是用法错误, stderr=%q", errOut)
	}
}

// --session 的默认值来自 WINBASH_SESSION_NAME,而那个变量是给**执行脚本**那条路用的。
// 所以互斥校验的判据必须是「用户显式给了 flag」,不能是「值非空」——
// 按值判会让一个环境变量把 --status / --stop / --serve 全部打成 exit 2。
//
// 实测过的后果(修之前):设了 WINBASH_SESSION_NAME 之后连 daemon 都起不来
// (client 拉起的 `--serve` 子进程继承了同一个环境),而 --stop 正是版本不匹配时
// 唯一的处置 —— 于是使用者会卡在一个既用不了又停不掉的 daemon 上。
// 而 README 恰恰推荐并行子代理去设这个变量,所以这条不是理论风险。
//
// 两个方向都要钉住:环境变量不该触发互斥,显式 flag 仍必须触发。
func TestSessionEnvVarDoesNotTriggerUsageErrors(t *testing.T) {
	t.Setenv("WINBASH_SESSION_NAME", "build")

	// 方向一:环境变量在场时,管理开关与 --fresh 都不能被误判成"与 --session 同用"。
	ep := tmpEndpoint(t)
	startDaemon(t, ep)
	defer func() { _, _, _ = runCLI(t, "--stop", "--endpoint", ep) }()

	if code, _, errOut := runCLI(t, "--status", "--endpoint", ep); code != 0 {
		t.Errorf("环境变量在场时 --status 不该失败: code=%d stderr=%q", code, errOut)
	}
	// --fresh 与环境变量给的默认会话名不冲突:--fresh 已经把"不要持久会话"说清楚了。
	if code, out, errOut := runCLI(t, "--fresh", "-c", "echo fresh-ok", "--endpoint", ep); code != 0 {
		t.Errorf("环境变量在场时 --fresh 不该失败: code=%d out=%q stderr=%q", code, out, errOut)
	}
	// 普通执行当然也要能用。
	if code, out, _ := runCLI(t, "-c", "echo plain", "--endpoint", ep); code != 0 || !strings.Contains(out, "plain") {
		t.Errorf("环境变量在场时普通执行失败: code=%d out=%q", code, out)
	}

	// 方向二:显式写出来的组合**仍然**必须是用法错误 ——
	// 修 bug 不能把校验一起废掉,否则又回到"静默忽略,以为隔离生效了"。
	for _, ctl := range []string{"--serve", "--stop", "--status"} {
		if code, _, _ := runCLI(t, "--session", "x", ctl, "--endpoint", ep); code != 2 {
			t.Errorf("显式 --session %s: code=%d want 2", ctl, code)
		}
	}
	if code, _, _ := runCLI(t, "--fresh", "--session", "x", "-c", "echo x", "--endpoint", ep); code != 2 {
		t.Errorf("显式 --fresh --session: code=%d want 2", code)
	}
}

// --detach 的用法守卫:只对「执行脚本」这条路有意义,且必须与 -c/--script 同用
// (2026-10-31 会话语义决议)。与 --fresh/--session 的组合守卫同一原则:组合不合法
// 就响亮拒绝,不静默忽略。
//
// 本包跑在 go test 进程里,os.Executable() 是 winbash.test —— 合法组合
// (`--detach -c '…'`)真的会去拉子进程,所以**只在这里测用法错误**,行为本身由
// e2e 的 TestDetachSpawnsIndependentProcess(真 exe)覆盖。涉管理开关的组合都刻意
// 配了坏端点:万一守卫退化,--serve 会在目录端点上秒败、--stop/--status 连不上也
// 很快返回 1 —— 用例照样红,不会假绿,也不会挂住一个前台 daemon。
func TestDetachUsageGuards(t *testing.T) {
	combos := [][]string{
		{"--detach"},             // 裸 --detach:没有脚本
		{"--detach", "ls", "-l"}, // 位置参数不算:脚本文本得写在 -c 后
		{"--detach", "--serve", "--endpoint", t.TempDir()},                    // 管理开关同给(目录当端点:守卫退化也秒失败)
		{"--detach", "--stop", "--endpoint", tmpEndpoint(t)},                  // 同上
		{"--detach", "--status", "--endpoint", tmpEndpoint(t)},                // 同上
		{"--detach", "-c", "echo hi", "--stop", "--endpoint", tmpEndpoint(t)}, // -c 与管理开关同给(既有守卫,也要继续拦)
		{"--detach", "-c", ""}, // 空脚本:不让它变成"父进程报成功、日志里报用法错误"
	}
	for _, c := range combos {
		code, out, errOut := runCLI(t, c...)
		if code != 2 {
			t.Errorf("%v: code=%d want 2 (组合不合法不能静默放过) out=%q stderr=%q", c, code, out, errOut)
		}
		if !strings.Contains(errOut, "--detach") && !strings.Contains(errOut, "没有要执行的脚本") {
			t.Errorf("%v: stderr 应当点名 --detach 或空脚本, got %q", c, errOut)
		}
	}
}

// --wait 只对 --detach 有意义:它让父进程等脱离的子进程跑完并回传真实退出码。
// 不带 --detach 时本进程自己就是执行者,没有子进程可等 —— 静默忽略会让人以为
// 「退出码被回传了」。重复给同一个开关同样不能静默取最后一个。
//
// 报错是三行式(错在哪 / 为什么 / 怎么办),与「响亮拒绝」的底线同一原则。
// 涉管理开关的组合都配了坏端点:万一守卫退化,--serve 在目录端点上秒败、
// --stop/--status 连不上很快返回 1 —— 用例照样红,不会假绿,也不会挂住前台 daemon。
func TestWaitUsageGuards(t *testing.T) {
	combos := [][]string{
		{"--wait"},                  // 裸 --wait:没有 --detach
		{"--wait", "-c", "echo hi"}, // 脚本照跑、--wait 被静默吞掉 —— 不行
		{"--wait", "ls", "-l"},      // 位置参数同理
		{"--wait", "--status", "--endpoint", tmpEndpoint(t)},
		{"--wait", "--stop", "--endpoint", tmpEndpoint(t)},
		{"--wait", "--serve", "--endpoint", t.TempDir()},
		{"--wait", "--wait"}, // 重复给:不能静默取最后一个
		{"--detach", "--wait", "--wait", "-c", "echo hi", "--endpoint", tmpEndpoint(t)},
	}
	for _, c := range combos {
		code, out, errOut := runCLI(t, c...)
		if code != 2 {
			t.Errorf("%v: code=%d want 2 (组合不合法不能静默放过) out=%q stderr=%q", c, code, out, errOut)
		}
		if !strings.Contains(errOut, "--wait") || !strings.Contains(errOut, "怎么办") {
			t.Errorf("%v: stderr 应当点名 --wait 并给出三行式指路, got %q", c, errOut)
		}
	}

	// --detach --wait 但没给 -c:仍由 --detach 自己的守卫拦下(位置参数不算脚本文本)。
	for _, c := range [][]string{
		{"--detach", "--wait"},
		{"--detach", "--wait", "ls", "-l"},
	} {
		if code, _, errOut := runCLI(t, c...); code != 2 {
			t.Errorf("%v: code=%d want 2 stderr=%q", c, code, errOut)
		}
	}
}

// pruneDetachLogs 只清**本工具自己命名**的日志(winbash-detach-*.log),按 mtime
// 留最新的 keep 份。别人的文件、名字差一个字符的文件、同名目录,一个都不许碰 ——
// 清理误伤用户文件比不清更糟。
func TestPruneDetachLogsKeepsNewestAndOnlyOurPattern(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, age time.Duration) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(name), 0o600); err != nil {
			t.Fatalf("写 %s 失败: %v", name, err)
		}
		ts := time.Now().Add(-age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatalf("改 %s 的 mtime 失败: %v", name, err)
		}
		return p
	}
	oldest := write("winbash-detach-aaa.log", 3*time.Hour)
	middle := write("winbash-detach-bbb.log", 2*time.Hour)
	newest := write("winbash-detach-ccc.log", 1*time.Hour)
	// 以下四个都不该被碰:不是本工具的命名模式、或不是普通文件。
	other := write("winbash-other.log", 9*time.Hour)
	wrongExt := write("winbash-detach-ddd.txt", 9*time.Hour)
	noPrefix := write("detach-eee.log", 9*time.Hour)
	dirNamed := filepath.Join(dir, "winbash-detach-fff.log")
	if err := os.Mkdir(dirNamed, 0o700); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}

	pruneDetachLogs(dir, 2)

	for _, p := range []string{middle, newest, other, wrongExt, noPrefix} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s 不该被删: %v", filepath.Base(p), err)
		}
	}
	if _, err := os.Stat(oldest); err == nil {
		t.Errorf("最旧的 %s 应当被清掉(只留最新 2 份)", filepath.Base(oldest))
	}
	if fi, err := os.Stat(dirNamed); err != nil || !fi.IsDir() {
		t.Errorf("同名目录不该被删: err=%v", err)
	}

	// 数量没超过 keep 时一个都不删。
	pruneDetachLogs(dir, 20)
	if _, err := os.Stat(middle); err != nil {
		t.Errorf("keep 足够大时不该删任何文件: %v", err)
	}
	// 目录读不到时静默返回(清理失败不能让 --detach 本身失败)。
	pruneDetachLogs(filepath.Join(dir, "不存在"), 2)
}

// 回收必须钉在**生产路径**上:只测 pruneDetachLogs 这个函数不够 —— 把 detachRun
// 里那行调用注掉,函数测试照样绿,而 --detach 实际上再也不清理了(评审实测如此)。
//
// 本用例走生产入口 run():把 os.TempDir() 指到临时目录(**绝不往真实 %TEMP% 写**,
// 别的 worktree 还在并行跑),造 21 份递旧的日志 + 1 份别人的文件,跑一次 --detach,
// 断言「最旧那份被清、其余 20 份还在、新日志建出来、别人的文件没被碰、父进程仍 exit 0」。
func TestDetachPrunesOldLogsOnTheProductionPath(t *testing.T) {
	dir := t.TempDir()
	// os.TempDir() 在 Windows 上依次看 TMP / TEMP:两个都指过去,免得落到真实 %TEMP%。
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)

	const oldLogs = keepDetachLogs + 1 // 21 份:多出 1 份才会触发清理
	olds := make([]string, oldLogs)
	for i := range olds {
		p := filepath.Join(dir, fmt.Sprintf("winbash-detach-old-%02d.log", i))
		if err := os.WriteFile(p, []byte("old"), 0o600); err != nil {
			t.Fatalf("写 %s 失败: %v", p, err)
		}
		// i=0 最旧、最后一份最新:清理只该动最旧那一份。
		ts := time.Now().Add(-time.Duration(oldLogs-i) * time.Hour)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatalf("改 %s 的 mtime 失败: %v", p, err)
		}
		olds[i] = p
	}
	other := filepath.Join(dir, "winbash-other.log")
	if err := os.WriteFile(other, []byte("别人的文件"), 0o600); err != nil {
		t.Fatalf("写 %s 失败: %v", other, err)
	}

	// --endpoint 指向临时目录里的文件:--detach 自己不碰 daemon,但万一守卫退化,
	// 它也不会去连调用者正在用的默认端点。
	code, out, errOut := runCLI(t, "--detach", "-c", "echo hi", "--endpoint", filepath.Join(dir, "wiring.port"))
	if code != 0 {
		t.Fatalf("--detach 应当 exit 0: code=%d out=%q stderr=%q", code, out, errOut)
	}

	// 子进程是 winbash.test 自己(它不认识 -c,会在 flag 解析处秒退)。它退出之前
	// 还攥着日志句柄,不等它走掉的话 t.TempDir() 的清理会撞上 Access is denied。
	var pid int
	if _, err := fmt.Sscanf(out, "winbash: 已脱离启动,pid=%d", &pid); err != nil || pid <= 0 {
		t.Fatalf("从父进程输出里解析 pid 失败: %q (%v)", out, err)
	}
	waitForProcessGone(t, pid)

	logPath := detachLogPath(t, out)
	if _, err := os.Stat(logPath); err != nil {
		t.Errorf("--detach 报告的日志文件应当已建好: %v", err)
	}
	if _, err := os.Stat(olds[0]); err == nil {
		t.Errorf("最旧的 %s 应当被清掉(21 份 → 留 20 份)", filepath.Base(olds[0]))
	}
	for _, p := range olds[1:] {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s 不该被清: %v", filepath.Base(p), err)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("别人的文件 %s 不该被碰: %v", filepath.Base(other), err)
	}

	// 清理后留 20 份 + 本次新建 1 份 = 21 份。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读临时目录失败: %v", err)
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "winbash-detach-") && strings.HasSuffix(e.Name(), ".log") {
			n++
		}
	}
	if n != keepDetachLogs+1 {
		t.Errorf("目录里本工具的日志数 = %d,期望 %d(清理后留 %d 份 + 本次新建 1 份)",
			n, keepDetachLogs+1, keepDetachLogs)
	}
}

// run 的主路径:真拉起一个 daemon(端点指向临时目录),跑一条命令。
func TestEchoRunsThroughARealDaemon(t *testing.T) {
	ep := tmpEndpoint(t)
	t.Cleanup(func() { _, _, _ = runCLI(t, "--stop", "--endpoint", ep) })
	startDaemon(t, ep)

	code, out, errOut := runCLI(t, "-c", "echo hi", "--endpoint", ep)
	if code != 0 {
		t.Fatalf("code=%d stderr=%q", code, errOut)
	}
	if strings.TrimSpace(out) != "hi" {
		t.Fatalf("out=%q", out)
	}
}

// 位置参数也要当脚本(README 里承诺 `winbash ls -l` 这种写法)。
// --endpoint 必须写在位置参数**之前**:flag 包在遇到第一个非 flag 参数时就停下,
// 否则它会落进脚本里、而这条用例会去连默认端点(污染使用者自己的 daemon)。
func TestPositionalArgsBecomeTheScript(t *testing.T) {
	ep := tmpEndpoint(t)
	t.Cleanup(func() { _, _, _ = runCLI(t, "--stop", "--endpoint", ep) })
	startDaemon(t, ep)

	code, out, errOut := runCLI(t, "--endpoint", ep, "echo", "hello", "world")
	if code != 0 {
		t.Fatalf("code=%d stderr=%q", code, errOut)
	}
	if strings.TrimSpace(out) != "hello world" {
		t.Fatalf("位置参数没有被拼成脚本: out=%q", out)
	}
}

// -c 后面的位置参数按真 bash 语义绑成 $0/$1…:真 bash 对
// `bash -c 'echo $0 $1' foo bar` 输出 `foo bar`(第一个位置参数当 $0,其余当 $1+),
// 与脚本文件路径的绑法一致。修之前这些参数被**静默扔掉** —— 违反「不静默做错事」。
//
// --endpoint 必须写在位置参数之前,理由同 TestPositionalArgsBecomeTheScript。
func TestDashCPositionalArgsBindToDollar0And1(t *testing.T) {
	ep := tmpEndpoint(t)
	t.Cleanup(func() { _, _, _ = runCLI(t, "--stop", "--endpoint", ep) })
	startDaemon(t, ep)

	// 基本绑定:$0 = 第一个位置参数,$1 = 第二个,与真 bash 逐字一致。
	code, out, errOut := runCLI(t, "--endpoint", ep, "-c", "echo $0 $1", "foo", "bar")
	if code != 0 {
		t.Fatalf("code=%d stderr=%q", code, errOut)
	}
	if got := strings.TrimSpace(out); got != "foo bar" {
		t.Fatalf("got %q want %q", got, "foo bar")
	}

	// 参数按**参数**传,不是拼进脚本文本:引号与空格要原样活到 $0/$1。
	// 若被 join 进脚本,`a b` 会裂成两个词、`$0` 就只剩 `a`。
	// (绑法与 bash 一致:第一个位置参数是 $0,`a b` 是 $0、`c d` 才是 $1。)
	code, out, errOut = runCLI(t, "--endpoint", ep, "-c", `echo "[$0] [$1]"`, "a b", "c d")
	if code != 0 {
		t.Fatalf("code=%d stderr=%q", code, errOut)
	}
	if got := strings.TrimSpace(out); got != "[a b] [c d]" {
		t.Fatalf("参数没有按原样绑定: got %q want %q", got, "[a b] [c d]")
	}
}

// 无位置参数的 -c 行为不变:$1/$2 照旧为空(修之前后都一样),不凭空多出参数。
// $0 的默认值(interp 的兜底)刻意不钉 —— 那是另一件事,本任务不引入新行为。
func TestDashCWithoutPositionalArgsUnchanged(t *testing.T) {
	ep := tmpEndpoint(t)
	t.Cleanup(func() { _, _, _ = runCLI(t, "--stop", "--endpoint", ep) })
	startDaemon(t, ep)

	code, out, errOut := runCLI(t, "-c", `echo "[$1] [$2]"`, "--endpoint", ep)
	if code != 0 {
		t.Fatalf("code=%d stderr=%q", code, errOut)
	}
	if got := strings.TrimSpace(out); got != "[] []" {
		t.Fatalf("无位置参数时 $1/$2 应当为空: got %q", got)
	}
}

// 这条命令注入的 $1 不得泄漏给同一会话的下一条命令:runner.Params 是跨 Run 持久的
// 会话状态,注入后必须还原(见 shell.RunArgs)。同一条 daemon、同一个默认会话,
// 第二条命令的 $1 必须为空。
func TestDashCPositionalArgsDoNotLeakIntoNextCommand(t *testing.T) {
	ep := tmpEndpoint(t)
	t.Cleanup(func() { _, _, _ = runCLI(t, "--stop", "--endpoint", ep) })
	startDaemon(t, ep)

	if code, _, errOut := runCLI(t, "--endpoint", ep, "-c", "echo $1", "leaked"); code != 0 {
		t.Fatalf("预热失败: code=%d stderr=%q", code, errOut)
	}
	code, out, errOut := runCLI(t, "--endpoint", ep, "-c", `echo "[$1]"`)
	if code != 0 {
		t.Fatalf("code=%d stderr=%q", code, errOut)
	}
	if got := strings.TrimSpace(out); got != "[]" {
		t.Fatalf("位置参数泄漏进了同会话的下一条命令: got %q want \"[]\"", got)
	}
}

// --status 看到 daemon,--stop 停掉它,之后 --status 必须失败(而不是又把它拉起来)。
func TestStatusThenStopThenStatusFails(t *testing.T) {
	ep := tmpEndpoint(t)
	t.Cleanup(func() { _, _, _ = runCLI(t, "--stop", "--endpoint", ep) })
	startDaemon(t, ep)

	if code, _, errOut := runCLI(t, "-c", "echo warmup", "--endpoint", ep); code != 0 {
		t.Fatalf("预热失败: code=%d stderr=%q", code, errOut)
	}

	code, out, errOut := runCLI(t, "--status", "--endpoint", ep)
	if code != 0 {
		t.Fatalf("--status 失败: code=%d stderr=%q", code, errOut)
	}
	if !strings.Contains(out, "pid=") {
		t.Fatalf("--status 该报出 pid: %q", out)
	}

	if code, _, errOut = runCLI(t, "--stop", "--endpoint", ep); code != 0 {
		t.Fatalf("--stop 失败: code=%d stderr=%q", code, errOut)
	}

	code, _, errOut = runCLI(t, "--status", "--endpoint", ep)
	if code != 1 {
		t.Fatalf("停掉之后 --status 该失败,而不是把 daemon 又拉起来: code=%d stderr=%q", code, errOut)
	}
}

// --serve 写不出端口文件时必须**快速失败**并给非零退出码(拿目录当端口文件路径)。
func TestServeFailsFastOnBadEndpoint(t *testing.T) {
	dir := t.TempDir() // 用一个**目录**当端口文件路径,写它一定失败

	code, _, errOut := runCLI(t, "--serve", "--endpoint", dir)
	if code != 1 {
		t.Fatalf("code=%d want 1", code)
	}
	if !strings.Contains(errOut, "serve") {
		t.Fatalf("stderr 该点名 serve: %q", errOut)
	}
}

type captureFailWriter struct {
	buf   bytes.Buffer
	short bool
}

func (w *captureFailWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	if w.short {
		return len(p) / 2, nil
	}
	return 0, os.ErrClosed
}

func TestOutputWriteFailuresChangeResult(t *testing.T) {
	ep := tmpEndpoint(t)
	startDaemon(t, ep)
	t.Cleanup(func() { _, _, _ = runCLI(t, "--stop", "--endpoint", ep) })

	for _, tc := range []struct {
		name       string
		args       []string
		short      bool
		prepare    func(t *testing.T)
		wantMarker string
	}{
		{"normal-short", []string{"--endpoint", ep, "-c", "echo hello"}, true, nil, "输出未写完"},
		{"normal-error", []string{"--endpoint", ep, "-c", "echo hello"}, false, nil, "输出未写完"},
		{"normal-nonzero-preserved", []string{"--endpoint", ep, "-c", "echo hello; exit 7"}, true, nil, "输出未写完"},
		{"json", []string{"--endpoint", ep, "--json", "-c", "sys os"}, true, nil, "输出未写完"},
		{"json-error", []string{"--endpoint", ep, "--json", "-c", "sys os"}, false, nil, "输出未写完"},
		{"json-batch", []string{"--endpoint", ep, "--json-batch", "-c", "sys os"}, false, nil, "--json-batch 输出未写完"},
		{"batch", []string{"--endpoint", ep, "--batch"}, true, func(t *testing.T) {
			f, err := os.CreateTemp(t.TempDir(), "batch-in-*.json")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(`["echo batch"]`); err != nil {
				t.Fatal(err)
			}
			if _, err := f.Seek(0, 0); err != nil {
				t.Fatal(err)
			}
			old := os.Stdin
			os.Stdin = f
			t.Cleanup(func() {
				os.Stdin = old
				_ = f.Close()
			})
		}, "--batch 输出未写完"},
		{"status-json", []string{"--endpoint", ep, "--status-json"}, false, nil, "输出未写完"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.prepare != nil {
				tc.prepare(t)
			}
			var stderr bytes.Buffer
			w := &captureFailWriter{short: tc.short}
			code := run(tc.args, w, &stderr)
			want := 1
			if tc.name == "normal-nonzero-preserved" {
				want = 7
			}
			if code != want || !strings.Contains(stderr.String(), tc.wantMarker) {
				t.Fatalf("exit=%d want=%d stderr=%q", code, want, stderr.String())
			}
		})
	}

	var stderr bytes.Buffer
	w := &captureFailWriter{short: true}
	if code := run([]string{"--endpoint", ep, "--status"}, w, &stderr); code != 1 || !strings.Contains(stderr.String(), "输出未写完") {
		t.Fatalf("status: exit=%d stderr=%q", code, stderr.String())
	}
}

func TestDetachOutputWriteFailureReportsStartedProcess(t *testing.T) {
	for _, jsonOut := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%t", jsonOut), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMP", dir)
			t.Setenv("TEMP", dir)
			args := []string{"--endpoint", filepath.Join(dir, "unused.port"), "--detach", "-c", "echo hi"}
			if jsonOut {
				args = append(args, "--json")
			}
			var stderr bytes.Buffer
			w := &captureFailWriter{short: true}
			code := run(args, w, &stderr)
			if code != 1 || !strings.Contains(stderr.String(), "输出未写完") ||
				!strings.Contains(stderr.String(), "子进程已启动") || !strings.Contains(stderr.String(), "pid=") {
				t.Fatalf("exit=%d stderr=%q captured=%q", code, stderr.String(), w.buf.String())
			}
			var logPath string
			if jsonOut {
				var report struct {
					PID int    `json:"pid"`
					Log string `json:"log"`
				}
				if err := json.Unmarshal(w.buf.Bytes(), &report); err != nil {
					t.Fatalf("report JSON invalid: %v (%q)", err, w.buf.String())
				}
				if report.PID <= 0 || report.Log == "" {
					t.Fatalf("report missing pid/log: %+v", report)
				}
				waitForProcessGone(t, report.PID)
				logPath = report.Log
			} else {
				var pid int
				if _, err := fmt.Sscanf(w.buf.String(), "winbash: 已脱离启动,pid=%d", &pid); err != nil || pid <= 0 {
					t.Fatalf("parse pid: %v (%q)", err, w.buf.String())
				}
				waitForProcessGone(t, pid)
				logPath = detachLogPath(t, w.buf.String())
			}
			if fi, err := os.Stat(logPath); err != nil || !fi.Mode().IsRegular() {
				t.Fatalf("log %q should exist: %v", logPath, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			logs := 0
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "winbash-detach-") && strings.HasSuffix(e.Name(), ".log") {
					logs++
				}
			}
			if logs != 1 {
				t.Fatalf("detach should start once and create one log, got %d", logs)
			}
		})
	}
}

func TestEmptyCScriptDoesNotExecutePositional(t *testing.T) {
	ep := tmpEndpoint(t)
	startDaemon(t, ep)
	t.Cleanup(func() { _, _, _ = runCLI(t, "--stop", "--endpoint", ep) })
	for _, args := range [][]string{
		{"-c", "", "echo", "SHOULD-NOT-RUN"},
		{"--script", "", "echo", "SHOULD-NOT-RUN"},
	} {
		full := append([]string{"--endpoint", ep}, args...)
		code, out, errOut := runCLI(t, full...)
		if code != 2 || out != "" || !strings.Contains(errOut, "没有要执行的脚本") || strings.Contains(out, "SHOULD-NOT-RUN") {
			t.Fatalf("%v: exit=%d out=%q stderr=%q", args, code, out, errOut)
		}
	}
}

func TestNegativeDurationFlagsAreUsageErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"timeout separated", []string{"--timeout", "-1s", "--status", "--endpoint", tmpEndpoint(t)}, "--timeout"},
		{"timeout equals", []string{"--timeout=-500ms", "--status", "--endpoint", tmpEndpoint(t)}, "--timeout"},
		{"idle separated", []string{"--idle=-1ns", "--status", "--endpoint", tmpEndpoint(t)}, "--idle"},
		{"idle equals", []string{"--idle", "-1m", "--status", "--endpoint", tmpEndpoint(t)}, "--idle"},
	} {
		code, out, errOut := runCLI(t, tc.args...)
		if code != 2 || out != "" || !strings.Contains(errOut, tc.want) || !strings.Contains(errOut, "0") {
			t.Errorf("%s: exit=%d out=%q stderr=%q, want exit=2 并指出 %s 与 0 的语义", tc.name, code, out, errOut, tc.want)
		}
	}
	// 显式 0 仍表示「不设限/永不退出」，是合法值而不是负数误配置。
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--timeout", "0", "--status", "--endpoint", tmpEndpoint(t)}, "timeout"},
		{[]string{"--idle", "0s", "--status", "--endpoint", tmpEndpoint(t)}, "idle"},
	} {
		code, _, errOut := runCLI(t, tc.args...)
		if code == 2 || strings.Contains(errOut, "不能为负数") {
			t.Errorf("显式 0 不应被当成负时长拒绝: %v exit=%d stderr=%q", tc.args, code, errOut)
		}
	}
}

func TestDoubleDashStopsFlagParsing(t *testing.T) {
	ep := tmpEndpoint(t)
	startDaemon(t, ep)
	t.Cleanup(func() { _, _, _ = runCLI(t, "--stop", "--endpoint", ep) })

	// `--` 之后的 -dash/--json 都是位置参数：有 -c 时按 $0/$1 原样绑定。
	code, out, errOut := runCLI(t, "--endpoint", ep, "-c", `printf '%s|%s\n' "$0" "$1"`, "--", "-dash", "--json")
	if code != 0 || strings.TrimSpace(out) != "-dash|--json" {
		t.Fatalf("-- 后参数未按位置参数传递: exit=%d out=%q stderr=%q", code, out, errOut)
	}
	// 没有 -c 时，`--` 之后的位置参数组成脚本（开头的 --json 不会被当成 flag 吞掉）。
	code, out, errOut = runCLI(t, "--endpoint", ep, "--", "echo", "--json")
	if code != 0 || strings.TrimSpace(out) != "--json" {
		t.Fatalf("无 -c 时 -- 后位置参数应拼成脚本: exit=%d out=%q stderr=%q", code, out, errOut)
	}
}

func TestBooleanNegationContract(t *testing.T) {
	ep := tmpEndpoint(t)
	startDaemon(t, ep)
	t.Cleanup(func() { _, _, _ = runCLI(t, "--stop", "--endpoint", ep) })

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"detach=false runs directly", []string{"--detach=false", "-c", "echo direct"}, "direct"},
		{"strict-cwd=false runs", []string{"--strict-cwd=false", "-c", "echo nosc"}, "nosc"},
		{"wait=false without detach runs", []string{"--wait=false", "-c", "echo nowait"}, "nowait"},
		{"json=false text output", []string{"--json=false", "-c", "echo plain"}, "plain"},
	} {
		args := append([]string{"--endpoint", ep}, tc.args...)
		code, out, errOut := runCLI(t, args...)
		if code != 0 || strings.TrimSpace(out) != tc.want || errOut != "" {
			t.Errorf("%s: exit=%d out=%q stderr=%q", tc.name, code, out, errOut)
		}
	}
	// 显式 json=false 不作为管理动作的冲突开关。
	if code, out, errOut := runCLI(t, "--endpoint", ep, "--json=false", "--status"); code != 0 || !strings.Contains(out, "pid=") || errOut != "" {
		t.Errorf("--json=false --status: exit=%d out=%q stderr=%q", code, out, errOut)
	}
}

func TestFreshFalseExplicitBehavior(t *testing.T) {
	ep := tmpEndpoint(t)
	startDaemon(t, ep)
	t.Cleanup(func() { _, _, _ = runCLI(t, "--stop", "--endpoint", ep) })
	t.Setenv("WINBASH_SESSION_NAME", "issue45-env")

	for _, tc := range []struct {
		flag, script, probe string
	}{
		{"--fresh=false", "F45A=one", `echo "${F45A:-missing}"`},
		{"--no-state=false", "F45B=two", `echo "${F45B:-missing}"`},
	} {
		if code, out, errOut := runCLI(t, "--endpoint", ep, tc.flag, "-c", tc.script); code != 0 || out != "" {
			t.Fatalf("%s set: exit=%d out=%q stderr=%q", tc.flag, code, out, errOut)
		}
		if code, out, errOut := runCLI(t, "--endpoint", ep, "-c", tc.probe); code != 0 || strings.TrimSpace(out) == "missing" || strings.TrimSpace(out) == "" {
			t.Fatalf("%s did not keep default session: exit=%d out=%q stderr=%q", tc.flag, code, out, errOut)
		}
	}

	if code, out, errOut := runCLI(t, "--endpoint", ep, "--fresh=false", "--session", "issue45-named", "-c", "F45C=three"); code != 0 || out != "" {
		t.Fatalf("fresh=false with explicit session: exit=%d out=%q stderr=%q", code, out, errOut)
	}
	if code, out, errOut := runCLI(t, "--endpoint", ep, "--session", "issue45-named", "-c", `echo "${F45C:-missing}"`); code != 0 || strings.TrimSpace(out) != "three" {
		t.Fatalf("explicit session lost: exit=%d out=%q stderr=%q", code, out, errOut)
	}

	if code, _, _ := runCLI(t, "--endpoint", ep, "--fresh", "--session", "x", "-c", "echo x"); code != 2 {
		t.Fatalf("--fresh --session should stay a usage error, got exit=%d", code)
	}
	if code, out, errOut := runCLI(t, "--endpoint", ep, "--fresh=false", "--status"); code != 0 || !strings.Contains(out, "pid=") {
		t.Fatalf("--fresh=false with --status should work: exit=%d out=%q stderr=%q", code, out, errOut)
	}
}

func TestDetachChildArgsPreserveNormalizedInvocation(t *testing.T) {
	got := detachChildArgs("echo", []string{"-l", "a b"},
		map[string]bool{"endpoint": true, "timeout": true, "idle": true},
		true, false, false, true, "sess", "ep", time.Second, time.Minute)
	want := []string{"-c", "echo", "--json", "--session", "sess", "--endpoint", "ep",
		"--timeout", "1s", "--idle", "1m0s", "--", "-l", "a b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("child args = %q, want %q", got, want)
	}
	if strings.Contains(fmt.Sprint(got), "--fresh") {
		t.Fatalf("fresh=false must not pass --fresh: %q", got)
	}
	got = detachChildArgs("echo", []string{"-dash"}, map[string]bool{}, false, true, true, false,
		"", "ep", time.Second, time.Minute)
	want = []string{"-c", "echo", "--fresh", "--strict-cwd", "--", "-dash"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("fresh child args = %q, want %q", got, want)
	}
	if code, _, diag := runCLI(t, "--strict-cwd", "--status"); code != 2 || !strings.Contains(diag, "strict-cwd") {
		t.Fatalf("--strict-cwd --status: exit=%d stderr=%q", code, diag)
	}
	if code, _, diag := runCLI(t, "--strict-cwd", "--json-batch", "-c", "sys os"); code != 2 || !strings.Contains(diag, "strict-cwd") {
		t.Fatalf("--strict-cwd --json-batch: exit=%d stderr=%q", code, diag)
	}
}
