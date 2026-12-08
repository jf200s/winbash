package builtins

import (
	"os"
	"path/filepath"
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

// 慢路径必须**进程级缓存**,与 shell 侧同一条理由。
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
