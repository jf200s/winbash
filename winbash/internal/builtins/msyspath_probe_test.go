package builtins

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 本文件钉住 Git Bash usr\bin 的**探测链**,而不是标准安装本身 —— 标准安装那几条
// 在 msyspath_test.go 里。探测链的每一条断言都靠注入候选来源成立:这台机器上
// 只有 `C:\Program Files\Git\usr\bin`,非标准安装(注册表 / where git / scoop)
// 在本机**无法真机复现**,所以候选来源必须可注入,否则这些行为等于没有测试。
//
// 与 internal/shell/pathsearch_probe_test.go 是同一套断言的两处实现 —— 两边不能
// 共享代码(shell import builtins,反向 import 会成环),所以只能各写一份。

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
// 被删掉 bash.exe 的半残安装)会让 `/usr/bin`、`/bin`、`/` 三个挂载点**一起**指错地方。
func TestGitBashProbeRejectsUsrBinWithoutBashExe(t *testing.T) {
	noBash := fakeUsrBin(t, false)
	p := &gitBashProbe{static: []string{noBash}, dynamic: func() []string { return nil }}
	if got := p.resolve(); got != "" {
		t.Fatalf("没有 bash.exe 的目录不该被采信:got=%q want=%q", got, "")
	}
}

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
// (它要起子进程;而 gitUsrBin 经 msysMounts 的闭包在每次路径改写时都可能被问到)。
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

// 慢路径必须缓存(粒度:每个包各一次,一个进程里最多跑两遍),与 shell 侧同一条理由。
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

func TestGitBashProbeReturnsEmptyWhenNothingUsable(t *testing.T) {
	p := &gitBashProbe{
		static:  []string{filepath.Join(t.TempDir(), "nope")},
		dynamic: func() []string { return []string{"", fakeUsrBin(t, false)} },
	}
	if got := p.resolve(); got != "" {
		t.Fatalf("全都不可用时应返回空串:got=%q", got)
	}
}

// 探测到的非标准 usr\bin 必须真的接上 MSYS 挂载表 —— `/usr/bin`、`/bin` 与 `/`
// (安装根 = usr\bin 的祖父目录)三处都要跟着走,否则 shell 侧找到了、挂载侧还在
// Program Files,`/usr/bin/grep` 与 ③ 层定位会分叉。
func TestMountsFollowInjectedNonStandardUsrBin(t *testing.T) {
	usrBin := fakeUsrBin(t, true)
	old := gitBashUsrBinProbe
	t.Cleanup(func() { gitBashUsrBinProbe = old })
	gitBashUsrBinProbe = &gitBashProbe{static: []string{usrBin}}

	if got := gitUsrBin(); got != usrBin {
		t.Fatalf("gitUsrBin 应返回注入的目录:got=%q want=%q", got, usrBin)
	}
	wantRoot := filepath.Dir(filepath.Dir(usrBin))
	if got := gitInstallRoot(); got != wantRoot {
		t.Fatalf("安装根应从 usr\\bin 反推:got=%q want=%q", got, wantRoot)
	}
	if got, ok := msysMountFor("/usr/bin/grep"); !ok || got != filepath.Join(usrBin, "grep") {
		t.Fatalf("/usr/bin 挂载点没跟上:got=%q ok=%v", got, ok)
	}
	if got, ok := msysMountFor("/bin/sh"); !ok || got != filepath.Join(usrBin, "sh") {
		t.Fatalf("/bin 挂载点没跟上:got=%q ok=%v", got, ok)
	}
	if got, ok := msysMountFor("/etc"); !ok || got != filepath.Join(wantRoot, "etc") {
		t.Fatalf("/ 挂载点没跟上:got=%q ok=%v", got, ok)
	}
}

// ---- ③~⑥ 的输出解析:纯函数,不依赖本机装没装 ----
// 与 internal/shell/pathsearch_probe_test.go 的同名用例是同一份断言的两处实现。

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

func TestUsrBinUnderAncestors(t *testing.T) {
	got := usrBinUnderAncestors(`C:\Program Files\Git\ucrt64\bin`)
	want := []string{
		`C:\Program Files\Git\ucrt64\bin\usr\bin`,
		`C:\Program Files\Git\ucrt64\usr\bin`,
		`C:\Program Files\Git\usr\bin`,
		`C:\Program Files\usr\bin`,
		`C:\usr\bin`,
	}
	if len(got) != len(want) {
		t.Fatalf("回溯层数不对:got=%q want=%q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 层不对:got=%q want=%q", i, got[i], want[i])
		}
	}

	got = usrBinUnderAncestors(`C:/Program Files/Git/ucrt64/libexec/git-core`)
	if len(got) != 5 || got[3] != `C:\Program Files\Git\usr\bin` {
		t.Fatalf("exec-path 形态应回溯到安装根:got=%q", got)
	}

	if got := usrBinUnderAncestors(`C:\`); len(got) != 1 || got[0] != `C:\usr\bin` {
		t.Fatalf("盘根处应停下:got=%q", got)
	}
	if got := usrBinUnderAncestors(""); len(got) != 0 {
		t.Fatalf("空输入应给空切片:got=%q", got)
	}
}

// 这条是**真机**验证:静态候选全 miss 时,动态探测链必须能独立找到 usr\bin。
// 挂载表侧与 ③ 层用的是同一份逻辑,所以这里也要跑一遍 —— 两处分叉是最容易漏的。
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

// ---- 探测链的**组成与顺序** ----
//
// 上一轮评审的实测结论:把 ⑤ `git --exec-path` 与 ⑥ Scoop/Winget 整条删掉,门禁仍然
// 全绿 —— 因为没有任何测试断言「链上到底有哪些候选、顺序是什么」。这条表驱动测试
// 就是补那个洞:注入 probeOutput,一条子进程都不起,断言 gitBashUsrBinDynamicCandidates()
// 交出的**完整序列**。
//
// 与 internal/shell/pathsearch_probe_test.go 的同名用例是同一份断言的两处实现。

// probeCmdKey 把一条探测命令拼成表里的键。
func probeCmdKey(name string, args []string) string {
	return name + " " + strings.Join(args, " ")
}

// stubProbeOutput 用「命令 → stdout」的表替换 probeOutput,测试结束后还原。
func stubProbeOutput(t *testing.T, table map[string]string) {
	t.Helper()
	old := probeOutput
	t.Cleanup(func() { probeOutput = old })
	probeOutput = func(name string, args ...string) string {
		return table[probeCmdKey(name, args)]
	}
}

const (
	regKeyHKLM  = `reg query HKLM\SOFTWARE\GitForWindows /v InstallPath`
	regKeyHKCU  = `reg query HKCU\SOFTWARE\GitForWindows /v InstallPath`
	whereKey    = `where git`
	execPathKey = `git --exec-path`
)

// joinSlices 把几段候选拼成一条期望序列。
func joinSlices(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func TestGitBashUsrBinDynamicCandidatesSequence(t *testing.T) {
	up := t.TempDir()
	la := t.TempDir()
	t.Setenv("USERPROFILE", up)
	t.Setenv("LOCALAPPDATA", la)
	scoop := filepath.Join(up, `scoop`, `apps`, `git`, `current`, `usr`, `bin`)
	winget := filepath.Join(la, `Programs`, `Git`, `usr`, `bin`)

	regOut := func(root string) string {
		return "HKEY_LOCAL_MACHINE\\SOFTWARE\\GitForWindows\r\n    InstallPath    REG_SZ    " + root + "\r\n"
	}

	chain4 := []string{`C:\Git\cmd\usr\bin`, `C:\Git\usr\bin`, `C:\usr\bin`}
	chain5 := []string{
		`C:\Git\mingw64\libexec\git-core\usr\bin`,
		`C:\Git\mingw64\libexec\usr\bin`,
		`C:\Git\mingw64\usr\bin`,
		`C:\Git\usr\bin`,
		`C:\usr\bin`,
	}

	cases := []struct {
		name  string
		table map[string]string
		want  []string
	}{
		{
			name: "③两条 → ④回溯链 → ⑤回溯链 → ⑥两条",
			table: map[string]string{
				regKeyHKLM:  regOut(`C:\Git`),
				regKeyHKCU:  regOut(`C:\GitUser`),
				whereKey:    "C:\\Git\\cmd\\git.exe\r\n",
				execPathKey: "C:/Git/mingw64/libexec/git-core\r\n",
			},
			want: joinSlices(
				[]string{`C:\Git\usr\bin`, `C:\GitUser\usr\bin`},
				chain4, chain5,
				[]string{scoop, winget},
			),
		},
		{
			name: "注册表两条都读不到时 ③ 贡献 0 条,④⑤⑥ 的相对顺序不变",
			table: map[string]string{
				regKeyHKLM:  "ERROR: The system was unable to find the specified registry key or value.\r\n",
				regKeyHKCU:  "ERROR: The system was unable to find the specified registry key or value.\r\n",
				whereKey:    "C:\\Git\\cmd\\git.exe\r\n",
				execPathKey: "C:/Git/mingw64/libexec/git-core\r\n",
			},
			want: joinSlices(chain4, chain5, []string{scoop, winget}),
		},
		{
			name:  "探测命令全不可用(空输出)时只剩 ⑥ 两条",
			table: map[string]string{},
			want:  []string{scoop, winget},
		},
		{
			name: "④ 给两条 git.exe 时,两条回溯链按 where 的输出顺序依次展开",
			table: map[string]string{
				whereKey:    "C:\\A\\cmd\\git.exe\r\nC:\\B\\cmd\\git.exe\r\n",
				execPathKey: "",
			},
			want: joinSlices(
				[]string{`C:\A\cmd\usr\bin`, `C:\A\usr\bin`, `C:\usr\bin`},
				[]string{`C:\B\cmd\usr\bin`, `C:\B\usr\bin`, `C:\usr\bin`},
				[]string{scoop, winget},
			),
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stubProbeOutput(t, c.table)
			got := gitBashUsrBinDynamicCandidates()
			if len(got) != len(c.want) {
				t.Fatalf("候选序列长度不对(%d vs %d):\n got=%q\nwant=%q", len(got), len(c.want), got, c.want)
			}
			for i := range c.want {
				if got[i] != c.want[i] {
					t.Fatalf("第 %d 条候选不对:\n got=%q\nwant=%q\n完整 got=%q", i, got[i], c.want[i], got)
				}
			}
		})
	}
}

// ⑥ 之前零覆盖。它不依赖任何子进程,只依赖两个环境变量,所以可以完全确定性地测。
func TestScoopWingetUsrBins(t *testing.T) {
	t.Run("路径构造:Scoop 在前、Winget 在后", func(t *testing.T) {
		up := t.TempDir()
		la := t.TempDir()
		t.Setenv("USERPROFILE", up)
		t.Setenv("LOCALAPPDATA", la)

		got := scoopWingetUsrBins()
		want := []string{
			filepath.Join(up, `scoop`, `apps`, `git`, `current`, `usr`, `bin`),
			filepath.Join(la, `Programs`, `Git`, `usr`, `bin`),
		}
		if len(got) != len(want) {
			t.Fatalf("数量不对:got=%q want=%q", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("第 %d 条不对:got=%q want=%q", i, got[i], want[i])
			}
		}
	})

	t.Run("两个环境变量都空时一条都不给", func(t *testing.T) {
		t.Setenv("USERPROFILE", "")
		t.Setenv("LOCALAPPDATA", "")
		if got := scoopWingetUsrBins(); len(got) != 0 {
			t.Fatalf("环境变量为空时不该给候选:got=%q", got)
		}
	})

	t.Run("只设 USERPROFILE 时只给 Scoop 那一条", func(t *testing.T) {
		up := t.TempDir()
		t.Setenv("USERPROFILE", up)
		t.Setenv("LOCALAPPDATA", "")
		got := scoopWingetUsrBins()
		want := filepath.Join(up, `scoop`, `apps`, `git`, `current`, `usr`, `bin`)
		if len(got) != 1 || got[0] != want {
			t.Fatalf("应只给 Scoop 那一条:got=%q want=%q", got, want)
		}
	})

	// 端到端:造出 Scoop 形态的目录,resolve 必须从 ⑥ 命中 —— 全程不起子进程。
	t.Run("resolve 能从 ⑥ 命中 Scoop 形态", func(t *testing.T) {
		up := t.TempDir()
		la := t.TempDir()
		t.Setenv("USERPROFILE", up)
		t.Setenv("LOCALAPPDATA", la)
		scoop := filepath.Join(up, `scoop`, `apps`, `git`, `current`, `usr`, `bin`)
		if err := os.MkdirAll(scoop, 0o755); err != nil {
			t.Fatalf("建 Scoop 形态目录失败: %v", err)
		}
		if err := os.WriteFile(filepath.Join(scoop, "bash.exe"), []byte("MZ"), 0o644); err != nil {
			t.Fatalf("写假 bash.exe 失败: %v", err)
		}

		p := &gitBashProbe{static: nil, dynamic: scoopWingetUsrBins}
		if got := p.resolve(); got != scoop {
			t.Fatalf("应从 ⑥ 命中 Scoop 形态:got=%q want=%q", got, scoop)
		}
	})
}
