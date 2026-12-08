package shell

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 本文件钉住 Git Bash usr\bin 的**探测链**,而不是标准安装本身 —— 标准安装那几条
// 在 pathsearch_test.go 里。探测链的每一条断言都靠注入候选来源成立:这台机器上
// 只有 `C:\Program Files\Git\usr\bin`,非标准安装(注册表 / where git / scoop)
// 在本机**无法真机复现**,所以候选来源必须可注入,否则这些行为等于没有测试。

// fakeUsrBin 造一个临时的 usr\bin;withBash 决定里面有没有 bash.exe。
func fakeUsrBin(t *testing.T, withBash bool) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "usr", "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("建临时 usr\\bin 失败: %v", err)
	}
	if withBash {
		if err := os.WriteFile(filepath.Join(dir, "bash.exe"), []byte("MZ"), 0o644); err != nil {
			t.Fatalf("写假 bash.exe 失败: %v", err)
		}
	}
	return dir
}

// 只判目录存在是不够的:一个恰好叫 `usr\bin` 的目录(残留的旧安装、别的工具建的、
// 被删掉 bash.exe 的半残安装)会让 ③ 层把一整个**没有 bash** 的目录排到 PATH 最前,
// 之后 `sort`/`find` 照样落回 System32 —— 故障形态与「没装 Git」一模一样,却更难查。
func TestGitBashProbeRejectsUsrBinWithoutBashExe(t *testing.T) {
	noBash := fakeUsrBin(t, false)
	p := &gitBashProbe{static: []string{noBash}, dynamic: func() []string { return nil }}
	if got := p.resolve(); got != "" {
		t.Fatalf("没有 bash.exe 的目录不该被采信:got=%q want=%q", got, "")
	}
}

// 静态候选全 miss 时必须落到动态探测 —— 这正是「Git 装在非标准位置」的整条主张。
func TestGitBashProbeFallsBackToDynamicWhenStaticMisses(t *testing.T) {
	want := fakeUsrBin(t, true)
	p := &gitBashProbe{
		static:  []string{filepath.Join(t.TempDir(), "nope")},
		dynamic: func() []string { return []string{want} },
	}
	if got := p.resolve(); got != want {
		t.Fatalf("静态候选全 miss 时应落到动态探测:got=%q want=%q", got, want)
	}
}

// 顺序是硬约束:两个 Program Files 候选存在时,动态探测**一次都不许跑**
// (它要起子进程,跑一次就是几十毫秒,而 BuildSearchPath 每条外部命令都可能走到)。
func TestGitBashProbeNeverRunsDynamicWhenStaticHits(t *testing.T) {
	static := fakeUsrBin(t, true)
	dynamic := fakeUsrBin(t, true)
	calls := 0
	p := &gitBashProbe{
		static:  []string{static},
		dynamic: func() []string { calls++; return []string{dynamic} },
	}
	if got := p.resolve(); got != static {
		t.Fatalf("静态候选必须优先:got=%q want=%q", got, static)
	}
	if calls != 0 {
		t.Fatalf("静态命中时不该跑动态探测,实际跑了 %d 次", calls)
	}
}

// 动态候选里混进不可用的(空串 / 没有 bash.exe 的目录 / 不存在的路径)必须逐条跳过,
// 继续往后找 —— 探测链是「多给几个候选」,不是「第一个候选必须对」。
func TestGitBashProbeSkipsUnusableDynamicCandidates(t *testing.T) {
	want := fakeUsrBin(t, true)
	p := &gitBashProbe{
		static: []string{filepath.Join(t.TempDir(), "nope")},
		dynamic: func() []string {
			return []string{"", fakeUsrBin(t, false), filepath.Join(t.TempDir(), "missing"), want}
		},
	}
	if got := p.resolve(); got != want {
		t.Fatalf("应跳过不可用候选、命中第一个可用的:got=%q want=%q", got, want)
	}
}

// 慢路径必须**进程级缓存**:BuildSearchPath 每条外部命令都可能调用,
// 探测失败一次(命令不存在 / 非零退出 / 输出解析不出来)也不该让之后的调用再付一次子进程的钱。
func TestGitBashProbeCachesDynamicProbe(t *testing.T) {
	want := fakeUsrBin(t, true)
	calls := 0
	p := &gitBashProbe{
		static:  []string{filepath.Join(t.TempDir(), "nope")},
		dynamic: func() []string { calls++; return []string{want} },
	}
	for i := 0; i < 3; i++ {
		if got := p.resolve(); got != want {
			t.Fatalf("第 %d 次调用结果不对:got=%q want=%q", i+1, got, want)
		}
	}
	if calls != 1 {
		t.Fatalf("动态探测必须缓存,3 次调用实际跑了 %d 次(应为 1)", calls)
	}
}

// 一条都不命中时必须退回空串(= 退回进程原 PATH),而不是报错、也不是瞎猜一个目录。
func TestGitBashProbeReturnsEmptyWhenNothingUsable(t *testing.T) {
	p := &gitBashProbe{
		static:  []string{filepath.Join(t.TempDir(), "nope")},
		dynamic: func() []string { return []string{"", fakeUsrBin(t, false)} },
	}
	if got := p.resolve(); got != "" {
		t.Fatalf("全都不可用时应返回空串:got=%q", got)
	}
}

// 探测出来的非标准 usr\bin 必须真的进 ③ 层的搜索路径,而且排在最前、只出现一次 ——
// 否则「探测到了」和「用上了」之间还差一层,等于没修。
func TestBuildSearchPathPutsInjectedNonStandardUsrBinFirst(t *testing.T) {
	usrBin := fakeUsrBin(t, true)
	old := gitBashUsrBinProbe
	t.Cleanup(func() { gitBashUsrBinProbe = old })
	gitBashUsrBinProbe = &gitBashProbe{static: []string{usrBin}}

	got := BuildSearchPath(`C:\Windows\system32`)
	parts := filepath.SplitList(got)
	if len(parts) == 0 || !strings.EqualFold(filepath.Clean(parts[0]), filepath.Clean(usrBin)) {
		t.Fatalf("注入的非标准 usr\\bin 必须在最前:got=%q want first=%q", got, usrBin)
	}
}

// ---- ③~⑥ 的输出解析:纯函数,不依赖本机装没装 ----

// 样本取自本机实测(`reg query HKLM\SOFTWARE\GitForWindows /v InstallPath`)。
func TestParseRegSZ(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"本机实测输出", "HKEY_LOCAL_MACHINE\\SOFTWARE\\GitForWindows\r\n    InstallPath    REG_SZ    C:\\Program Files\\Git\r\n", `C:\Program Files\Git`},
		{"键不存在", "ERROR: The system was unable to find the specified registry key or value.\r\n", ""},
		{"空输出", "", ""},
		{"值是空的", "    InstallPath    REG_SZ    \r\n", ""},
		// 只认 REG_SZ:REG_EXPAND_SZ 的值里带未展开的 %VAR%,拿去 stat 必然落空,
		// 当没读到比猜一个错路径更诚实。
		{"REG_EXPAND_SZ 不采信", "    InstallPath    REG_EXPAND_SZ    %ProgramFiles%\\Git\r\n", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseRegSZ(c.in); got != c.want {
				t.Fatalf("parseRegSZ(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// 样本取自本机实测(`where git` 给两条:ucrt64\bin 与 cmd)。
func TestParseWhereOutput(t *testing.T) {
	in := "C:\\Program Files\\Git\\ucrt64\\bin\\git.exe\r\nC:\\Program Files\\Git\\cmd\\git.exe\r\n"
	got := parseWhereOutput(in)
	want := []string{`C:\Program Files\Git\ucrt64\bin\git.exe`, `C:\Program Files\Git\cmd\git.exe`}
	if len(got) != len(want) {
		t.Fatalf("parseWhereOutput 数量不对:got=%q want=%q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 条不对:got=%q want=%q", i, got[i], want[i])
		}
	}

	// 垫片不是 git.exe:同名 .cmd / .bat 不该被当成 git.exe。
	if got := parseWhereOutput("C:\\x\\git.cmd\r\nC:\\y\\git.exe\r\n"); len(got) != 1 || got[0] != `C:\y\git.exe` {
		t.Fatalf("应只留 git.exe:got=%q", got)
	}
	if got := parseWhereOutput(""); len(got) != 0 {
		t.Fatalf("空输出应给空切片:got=%q", got)
	}
}

// 样本取自本机实测(`git --exec-path` 给 `C:/Program Files/Git/ucrt64/libexec/git-core`)。
func TestParseExecPathOutput(t *testing.T) {
	if got := parseExecPathOutput("\r\nC:/Program Files/Git/ucrt64/libexec/git-core\r\n"); len(got) != 1 || got[0] != "C:/Program Files/Git/ucrt64/libexec/git-core" {
		t.Fatalf("应取第一行非空:got=%q", got)
	}
	if got := parseExecPathOutput("  \r\n\r\n"); len(got) != 0 {
		t.Fatalf("全空应给空切片:got=%q", got)
	}
}

// 回溯层数是按本机两种形态定的:`where git` 第一条要回溯 2 层,
// `git --exec-path` 要回溯 3 层才到安装根 —— 上限 4 层留一格余量。
func TestUsrBinUnderAncestors(t *testing.T) {
	got := usrBinUnderAncestors(`C:\Program Files\Git\ucrt64\bin`)
	want := []string{
		`C:\Program Files\Git\ucrt64\bin\usr\bin`,
		`C:\Program Files\Git\ucrt64\usr\bin`,
		`C:\Program Files\Git\usr\bin`,
		`C:\Program Files\usr\bin`,
	}
	if len(got) != len(want) {
		t.Fatalf("回溯层数不对:got=%q want=%q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 层不对:got=%q want=%q", i, got[i], want[i])
		}
	}

	// exec-path 形态:安装根落在第 4 层(下标 3),仍在上限之内。
	got = usrBinUnderAncestors(`C:/Program Files/Git/ucrt64/libexec/git-core`)
	if len(got) != 4 || got[3] != `C:\Program Files\Git\usr\bin` {
		t.Fatalf("exec-path 形态应回溯到安装根:got=%q", got)
	}

	// 盘根必须停住,不能无限回溯。
	if got := usrBinUnderAncestors(`C:\`); len(got) != 1 || got[0] != `C:\usr\bin` {
		t.Fatalf("盘根处应停下:got=%q", got)
	}
	if got := usrBinUnderAncestors(""); len(got) != 0 {
		t.Fatalf("空输入应给空切片:got=%q", got)
	}
}

// 这条是**真机**验证:静态候选全 miss 时,动态探测链必须能独立找到 usr\bin。
// 生产路径在本机恒命中 ①,所以慢路径只有这一条测得到 —— 日志里逐条列出候选,
// 用来确认到底命中的是 ③~⑥ 的哪一条。
func TestDynamicChainFindsUsrBinOnThisMachine(t *testing.T) {
	cands := gitBashUsrBinDynamicCandidates()
	for i, c := range cands {
		t.Logf("动态候选 %d: %s  可用=%v", i, c, hasGitBash(c))
	}
	p := &gitBashProbe{static: nil, dynamic: func() []string { return cands }}
	got := p.resolve()
	if got == "" {
		t.Skip("这台机器上动态探测链也没找到 Git Bash(没装,或 reg/where/git 都不可用)")
	}
	if !hasGitBash(got) {
		t.Fatalf("探测链交出的目录不可用:got=%q", got)
	}
	t.Logf("动态探测链命中: %s", got)
}
