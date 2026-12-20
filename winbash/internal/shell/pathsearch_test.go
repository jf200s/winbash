package shell

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winbash/internal/builtins"
	"winbash/internal/gitroot"
	"winbash/internal/winpath"
)

// 计划里的 4 个用例来自 plan Task 12,其中第一条的名称与断言按下面的理由改过;
// 另外两条是本轮补的。

// 这条原名 TestBuildSearchPathAppendsGitBashUsrBinWhenPresent(断言"追加")。
// 语料扫描实测:追加会让 Windows System32 里的 sort.exe/find.exe 抢先,而它们与
// Unix 同名工具语义完全不同(`find . -name` 直接报参数格式不正确)。
// 改为断言**前置** —— 依据是 Git Bash 自己的解析顺序也是 usr\bin 优先。
func TestBuildSearchPathPutsGitBashUsrBinFirst(t *testing.T) {
	got := BuildSearchPath(`C:\Windows\system32`)
	usrBin := gitBashUsrBin()
	if usrBin == "" {
		t.Skipf("这台机器上没有标准位置的 Git Bash;path=%q", got)
	}
	parts := filepath.SplitList(got)
	if len(parts) == 0 || !strings.EqualFold(filepath.Clean(parts[0]), filepath.Clean(usrBin)) {
		t.Fatalf("Git Bash 的 usr\\bin 必须在最前:got=%q want first=%q", got, usrBin)
	}
}

func TestBuildSearchPathDoesNotMutateEnviron(t *testing.T) {
	before := os.Getenv("PATH")
	BuildSearchPath(os.Getenv("PATH"))
	if os.Getenv("PATH") != before {
		t.Fatal("BuildSearchPath mutated PATH; it must not touch the process environment")
	}
}

// 无论输入里有没有那个目录,结果都必须是「usr\bin 恰好出现一次、而且在最前」。
// (旧实现是"已有就不追加",现在是从输入里摘掉再前置 —— 两种情况下都不能出现两份。)
func TestBuildSearchPathKeepsUsrBinExactlyOnceAtFront(t *testing.T) {
	usrBin := gitBashUsrBin()
	if usrBin == "" {
		t.Skip("这台机器上没有标准位置的 Git Bash")
	}

	sep := string(filepath.ListSeparator)
	for _, in := range []string{
		`C:\Windows\system32`,
		`C:\Windows\system32` + sep + usrBin,
		usrBin + sep + `C:\Windows\system32`,
	} {
		got := BuildSearchPath(in)
		n := 0
		for _, p := range filepath.SplitList(got) {
			if strings.EqualFold(filepath.Clean(p), filepath.Clean(usrBin)) {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("usr\\bin 出现了 %d 次(输入 %q → %q)", n, in, got)
		}
		if parts := filepath.SplitList(got); !strings.EqualFold(filepath.Clean(parts[0]), filepath.Clean(usrBin)) {
			t.Fatalf("usr\\bin 不在最前(输入 %q → %q)", in, got)
		}
	}
}

// 这一条钉住整个顺序改动的**主张**:Git Bash 的 usr\bin 必须在 System32 之前,
// 否则 `sort`/`find` 会被 Windows 的同名工具抢走。
func TestBuildSearchPathPrefersGitBashOverWindowsSystem32(t *testing.T) {
	usrBin := gitBashUsrBin()
	if usrBin == "" {
		t.Skip("这台机器上没有标准位置的 Git Bash")
	}
	got := BuildSearchPath(`C:\Windows\system32`)
	lower := strings.ToLower(got)

	iUsr := strings.Index(lower, strings.ToLower(usrBin))
	iSys := strings.Index(lower, `c:\windows\system32`)
	if iUsr < 0 || iSys < 0 {
		t.Fatalf("两个目录都该在结果里: %q", got)
	}
	if iUsr > iSys {
		t.Fatalf("Git Bash 的 usr\\bin 排在 System32 之后 —— 这会让 find/sort 被 Windows 版抢走: %q", got)
	}
}

// 本机实测:usr\bin 里确实有 sort 与 find;没有它们就说明这台机器的情况不同,
// 那么上面的顺序主张也就不适用于它。
func TestGitBashUsrBinCarriesTheConflictingTools(t *testing.T) {
	usrBin := gitBashUsrBin()
	if usrBin == "" {
		t.Skip("这台机器上没有标准位置的 Git Bash")
	}
	for _, name := range []string{"sort", "find", "sed", "awk"} {
		if _, err := os.Stat(filepath.Join(usrBin, name+".exe")); err != nil {
			t.Skipf("%s 不在 %s 里,跳过(这台机器的 Git Bash 布局不同)", name, usrBin)
		}
	}
}

func useFakeGitBashUsrBin(t *testing.T) string {
	t.Helper()
	usrBin := filepath.Join(t.TempDir(), "usr", "bin")
	if err := os.MkdirAll(usrBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(usrBin, "bash.exe"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	old := gitBashUsrBinProbe
	t.Cleanup(func() { gitBashUsrBinProbe = old })
	p := gitroot.New()
	p.Static = []string{usrBin}
	gitBashUsrBinProbe = p
	return usrBin
}

func TestBuildSearchPathPreservesQuotedSemicolonEntry(t *testing.T) {
	usrBin := useFakeGitBashUsrBin(t)
	in := `"C:\Tools;Dev";C:\Windows;;"C:\Tools;Dev\bin";"C:\Program Files\Git"`
	got := BuildSearchPath(in)
	parts := winpath.Split(got)
	want := []string{usrBin, `C:\Tools;Dev`, `C:\Windows`, `C:\Tools;Dev\bin`, `C:\Program Files\Git`}
	if len(parts) != len(want) {
		t.Fatalf("BuildSearchPath(%q) = %q, split %q; want %q", in, got, parts, want)
	}
	for i := range want {
		if i == 0 && !strings.EqualFold(filepath.Clean(parts[i]), filepath.Clean(want[i])) {
			t.Fatalf("first entry = %q, want usr-bin %q", parts[i], want[i])
		}
		if i > 0 && parts[i] != want[i] {
			t.Fatalf("entry %d = %q, want %q (all=%q)", i, parts[i], want[i], parts)
		}
	}
	if !strings.Contains(got, `"C:\Tools;Dev"`) {
		t.Fatalf("quoted semicolon boundary was lost: %q", got)
	}
}

func TestWhichRespectsQuotedSemicolonPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Tools;Dev")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "wb-path-semicolon-probe"
	exe := filepath.Join(dir, name+".EXE")
	if err := os.WriteFile(exe, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	searchPath := `"` + dir + `";C:\wb-missing-dir`
	if got, ok := builtins.Which(name, searchPath); !ok || !strings.EqualFold(filepath.Clean(got), filepath.Clean(exe)) {
		t.Fatalf("Which(%q, %q) = (%q, %v), want %q", name, searchPath, got, ok, exe)
	}
	if hits := builtins.WhichAll(name, searchPath); len(hits) != 1 || !strings.EqualFold(filepath.Clean(hits[0]), filepath.Clean(exe)) {
		t.Fatalf("WhichAll(%q, %q) = %q, want [%q]", name, searchPath, hits, exe)
	}
	if got, ok := whichOnPath(name+".EXE", searchPath); !ok || !strings.EqualFold(filepath.Clean(got), filepath.Clean(exe)) {
		t.Fatalf("whichOnPath(%q, %q) = (%q, %v), want %q", name+".EXE", searchPath, got, ok, exe)
	}
}

func TestFirstSuspiciousPathEntryIgnoresQuotedSemicolon(t *testing.T) {
	if got := firstSuspiciousPathEntry(`"C:\Tools;Dev";C:\Windows;/tmp`); got != "/tmp" {
		t.Fatalf("first suspicious entry = %q, want /tmp", got)
	}
}

func TestKnownUnixCommandRejectsSystemSuffixVariants(t *testing.T) {
	for _, name := range []string{"find", "find.exe", "SORT.EXE", "sed"} {
		if !isKnownUnixCommand(name) {
			t.Fatalf("%q not recognized", name)
		}
	}
	if isKnownUnixCommand("my-find.exe") {
		t.Fatal("unrelated command recognized")
	}
}

func TestWindowsSystemBinaryOnlyMatchesSystemRoots(t *testing.T) {
	t.Setenv("SystemRoot", `C:\\Windows`)
	if !isWindowsSystemBinary(`C:\\Windows\\System32\\find.exe`) {
		t.Fatal("System32 path not recognized")
	}
	if !isWindowsSystemBinary(`C:\\Windows\\SysWOW64\\sort.exe`) {
		t.Fatal("SysWOW64 path not recognized")
	}
	if isWindowsSystemBinary(`C:\\Users\\me\\find.exe`) {
		t.Fatal("user path falsely recognized")
	}
}
