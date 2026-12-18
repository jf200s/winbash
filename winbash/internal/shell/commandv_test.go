package shell

import (
	"context"
	"strings"
	"testing"
)

// `command -v` 是 AI 做"这个命令有没有"的标准写法,而 mvdan/sh 的原逻辑
// 只查**进程 PATH** 与它自己的内建表 —— 于是它对 winbash 自己的内建(`ls`)
// 和只在 Git Bash usr\bin 里的工具(`sed`)都会说"没有"。
// 这一误判是**静默**的:`command -v ls >/dev/null && …` 会安静地不执行。
//
// 修法:CallHandler 把 `command -v` 改写为内部路由 CommandVCmd,
// 逐个操作数查函数、mvdan 内建、winbash 内建、② 层注册表与增强 PATH。
func TestCommandVDiscoversWinbashBuiltinsAndGitBashTools(t *testing.T) {
	cases := []struct{ script, want string }{
		{`command -v ls`, "ls"},
		{`command -v cat`, "cat"},
		{`command -v which`, "which"},
		{`command -v svc`, "svc"}, // ② 层
		{`command -v ls >/dev/null && echo found`, "found"},
		{`command -v sed`, "sed.exe"}, // ③ 层,只在 Git Bash 的 usr\bin 里
	}
	for _, c := range cases {
		s := NewSession()
		out, exit, errsOut := s.Run(context.Background(), c.script, false)
		if exit != 0 {
			t.Errorf("script %q: exit=%d errs=%v", c.script, exit, errsOut)
			continue
		}
		if got := strings.TrimSpace(out); !strings.Contains(got, c.want) {
			t.Errorf("script %q: got %q want to contain %q", c.script, got, c.want)
		}
	}
}

// 找不到时要非零(存在性判断的两个分支都得对),而且不能把 stdout 弄脏。
func TestCommandVStaysNonZeroForMissingCommand(t *testing.T) {
	s := NewSession()
	out, exit, errsOut := s.Run(context.Background(),
		`command -v definitely-not-installed-xyz >/dev/null 2>&1 && echo found || echo missing`, false)
	if exit != 0 {
		t.Fatalf("exit=%d errs=%v", exit, errsOut)
	}
	if strings.TrimSpace(out) != "missing" {
		t.Fatalf("got %q", out)
	}
}

// 与之相邻的用法不能被误伤:`command -v` 仍能认出 shell 函数。
func TestCommandVStillResolvesShellFunctions(t *testing.T) {
	s := NewSession()
	out, exit, errsOut := s.Run(context.Background(),
		`f() { echo hi; }; command -v f >/dev/null && f`, false)
	if exit != 0 {
		t.Fatalf("exit=%d errs=%v", exit, errsOut)
	}
	if strings.TrimSpace(out) != "hi" {
		t.Fatalf("got %q", out)
	}
}

// ★ `command -v` 支持**多名字**,而且每个都必须答对。
//
// 修之前 guard 的判据是 `len(args)==3`(只覆盖一个名字),于是多名字那条整条漏拦:
// mvdan/sh 原逻辑只查进程 PATH,对 ①/② 层内建与只在 Git Bash usr\bin 里的工具
// 一律说"没有"。实测(宿主 PATH 不含 usr\bin 时)`command -v sed cat` 无任何输出、
// exit 1,而 sed 与 cat 都跑得动 —— AI 写的 `command -v a b && …` 会静默短路。
//
// 三个方向都要钉:
//  1. 全是我们的(内建/usr\bin 工具)→ 每个都答出来;
//  2. 任一名字不存在 → 非零,且结果与参数顺序无关(明确采用「全部命中」策略);
//  3. 混有函数/外部命令/内建 → 逐个解析,不误伤任何一层。
func TestCommandVHandlesMultipleNames(t *testing.T) {
	s := NewSession()
	defer s.Close()

	// 1. 两个都是 ① 层内建:都必须被答出来。
	out, exit, errsOut := s.Run(context.Background(), `command -v ls cat`, false)
	if exit != 0 {
		t.Fatalf("command -v ls cat: exit=%d out=%q errs=%v", exit, out, errsOut)
	}
	lines := strings.Fields(strings.TrimSpace(out))
	if len(lines) != 2 {
		t.Fatalf("两个名字都应当有输出,got %q(期望两行)", out)
	}
	joined := strings.Join(lines, " ")
	for _, want := range []string{"ls", "cat"} {
		if !strings.Contains(joined, want) {
			t.Errorf("输出里缺 %q: %q", want, out)
		}
	}

	// 2. 混一个不存在的:必须非零,且不论它在哪个位置都仍然输出命中的名字 ——
	//    否则 `command -v a b && …` 会走错分支,或让最后一个名字决定结果。
	for _, script := range []string{
		`command -v ls definitely-not-installed-xyz; echo "rc=$?"`,
		`command -v definitely-not-installed-xyz ls; echo "rc=$?"`,
	} {
		out, _, errsOut := s.Run(context.Background(), script, false)
		fields := strings.Fields(out)
		if len(fields) == 0 || !strings.Contains(fields[0], "ls") || !strings.Contains(out, "rc=1") {
			t.Errorf("%q: want ls output and rc=1, got %q errs=%v", script, out, errsOut)
		}
	}

	// 3. 混一个函数:不能因为"有一个要我们处理"就整体改写而把函数答成
	//    "不存在"。这里断言函数仍被认出来且能调用。
	out, exit, errsOut = s.Run(context.Background(),
		`f() { echo fn-ok; }; command -v f; f`, false)
	if exit != 0 {
		t.Fatalf("函数混在多名字路径里被误伤: exit=%d out=%q errs=%v", exit, out, errsOut)
	}
	if !strings.Contains(out, "fn-ok") {
		t.Errorf("函数没被认出来(或调用失败): %q", out)
	}
}

func TestCommandVHandlesMixedBuiltinAndShellBuiltin(t *testing.T) {
	s := NewSession()
	defer s.Close()
	out, exit, errsOut := s.Run(context.Background(), `command -v ls echo`, false)
	if exit != 0 {
		t.Fatalf("mixed command -v should succeed: exit=%d out=%q errs=%v", exit, out, errsOut)
	}
	lines := strings.Fields(out)
	if len(lines) != 2 || lines[0] != "ls" || lines[1] != "echo" {
		t.Fatalf("mixed query lost a result: %q", out)
	}
}

func TestCommandVHandlesMixedFunctionAndWinbashBuiltin(t *testing.T) {
	s := NewSession()
	defer s.Close()
	out, exit, errsOut := s.Run(context.Background(), `f() { echo fn-ok; }; command -v ls f; f`, false)
	if exit != 0 {
		t.Fatalf("mixed function query should succeed: exit=%d out=%q errs=%v", exit, out, errsOut)
	}
	if !strings.Contains(out, "ls\nf\nfn-ok") {
		t.Fatalf("mixed query output=%q errs=%v", out, errsOut)
	}
}

func TestCommandVHandlesMixedWinbashBuiltinAndExternal(t *testing.T) {
	s := NewSession()
	defer s.Close()
	out, exit, errsOut := s.Run(context.Background(), `command -v ls git`, false)
	if exit != 0 {
		t.Fatalf("mixed builtin/external query should succeed: exit=%d out=%q errs=%v", exit, out, errsOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 || lines[0] != "ls" || !strings.Contains(strings.ToLower(lines[1]), "git") {
		t.Fatalf("mixed builtin/external output=%q", out)
	}
}

func TestCommandVOptionTerminatorAndStrictOptionPolicy(t *testing.T) {
	s := NewSession()
	defer s.Close()
	out, exit, errsOut := s.Run(context.Background(), `command -v -- ls echo`, false)
	if exit != 0 || strings.Join(strings.Fields(out), " ") != "ls echo" {
		t.Fatalf("command -v -- ls echo: exit=%d out=%q errs=%v", exit, out, errsOut)
	}
	if _, exit, _ := s.Run(context.Background(), `command -v -q ls`, false); exit != 2 {
		t.Fatalf("invalid command -v option exit=%d, want 2", exit)
	}
	if out, _, _ := s.Run(context.Background(), `command -v command-v`, false); strings.TrimSpace(out) == "command-v" {
		t.Fatal("internal command-v dispatch leaked into command -v output")
	}
}

func TestCommandVOrderDoesNotDecideExitAcrossAllLayers(t *testing.T) {
	s := NewSession()
	defer s.Close()
	for _, script := range []string{
		`f() { :; }; command -v f git definitely-not-installed-xyz; echo "rc=$?"`,
		`f() { :; }; command -v definitely-not-installed-xyz git f; echo "rc=$?"`,
	} {
		out, _, errsOut := s.Run(context.Background(), script, false)
		if !strings.Contains(out, "f\n") || !strings.Contains(strings.ToLower(out), "git") || !strings.Contains(out, "rc=1") {
			t.Fatalf("%q: got %q errs=%v; want f, git path, rc=1", script, out, errsOut)
		}
	}
}

// ① 层的 `which` 本身:三个层各给什么,以及找不到时的行为。
func TestWhichCommandReportsEachLayer(t *testing.T) {
	s := NewSession()
	out, exit, errsOut := s.Run(context.Background(), `which ls svc git`, false)
	if exit != 0 {
		t.Fatalf("exit=%d errs=%v", exit, errsOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %q", out)
	}
	// ① 层与 ② 层报名字(bash 的 command -v 对内建就是这样);③ 层报绝对路径。
	if strings.TrimSpace(lines[0]) != "ls" || strings.TrimSpace(lines[1]) != "svc" {
		t.Fatalf("①/② 层应当报名字: %q", out)
	}
	if !strings.Contains(lines[2], "git") {
		t.Fatalf("③ 层应当报路径: %q", lines[2])
	}
}

func TestWhichCommandIsNonZeroWhenMissing(t *testing.T) {
	s := NewSession()
	out, exit, errsOut := s.Run(context.Background(), `which definitely-not-installed-xyz`, false)
	if exit == 0 {
		t.Fatal("expected non-zero exit")
	}
	if out != "" {
		t.Fatalf("nothing should reach stdout, got %q", out)
	}
	if !strings.Contains(strings.Join(errsOut, "\n"), "找不到") {
		t.Fatalf("expected an explicit message, got %v", errsOut)
	}
}
