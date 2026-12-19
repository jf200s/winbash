package gitroot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const regExpandSZ = 2

func fakeUsrBin(t *testing.T, withBash bool) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "usr", "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if withBash {
		if err := os.WriteFile(filepath.Join(dir, "bash.exe"), []byte("MZ"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func fakeInstall(t *testing.T) (root, usrBin string) {
	t.Helper()
	root = t.TempDir()
	usrBin = filepath.Join(root, "usr", "bin")
	if err := os.MkdirAll(usrBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(usrBin, "bash.exe"), []byte("MZ"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, usrBin
}

func addGitExe(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "cmd")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "git.exe")
	if err := os.WriteFile(exe, []byte("MZ"), 0o644); err != nil {
		t.Fatal(err)
	}
	return exe
}

func TestProbeRejectsUsrBinWithoutBashExe(t *testing.T) {
	noBash := fakeUsrBin(t, false)
	p := &Probe{Static: []string{noBash}}
	if got := p.Resolve(); got != "" {
		t.Fatalf("没有 bash.exe 的目录不该被采信:got=%q want=%q", got, "")
	}
}

func TestProbeStaticPrecedenceAndZeroDynamicProbes(t *testing.T) {
	want := fakeUsrBin(t, true)
	registryCalls, pathCalls, outputCalls, envCalls := 0, 0, 0, 0
	p := &Probe{
		Static: []string{"", fakeUsrBin(t, false), filepath.Join(t.TempDir(), "missing"), want},
		Registry: func(uintptr, string) (uint32, string) {
			registryCalls++
			return 0, ""
		},
		Path: func() string { pathCalls++; return "" },
		Output: func(context.Context, string, ...string) string {
			outputCalls++
			return ""
		},
		Getenv: func(string) string { envCalls++; return "" },
	}
	if got := p.Resolve(); got != want {
		t.Fatalf("静态候选必须优先并跳过不可用项:got=%q want=%q", got, want)
	}
	if registryCalls != 0 || pathCalls != 0 || outputCalls != 0 || envCalls != 0 {
		t.Fatalf("静态命中时不应执行任何动态探测:registry=%d path=%d output=%d env=%d",
			registryCalls, pathCalls, outputCalls, envCalls)
	}
}

func TestProbeRegistryShortCircuitsRemainingProbes(t *testing.T) {
	root, want := fakeInstall(t)
	registryCalls := 0
	pathCalls, outputCalls, envCalls := 0, 0, 0
	p := &Probe{
		Registry: func(hkey uintptr, subkey string) (uint32, string) {
			registryCalls++
			if hkey != uintptr(syscall.HKEY_LOCAL_MACHINE) || subkey != gitForWindowsKey {
				t.Fatalf("第一条注册表查询应为 HKLM InstallPath: hkey=%#x subkey=%q", hkey, subkey)
			}
			return regSZ, root
		},
		Path: func() string { pathCalls++; return `Z:\should-not-run` },
		Output: func(context.Context, string, ...string) string {
			outputCalls++
			return ""
		},
		Getenv: func(string) string { envCalls++; return "" },
	}
	if got := p.Resolve(); got != want {
		t.Fatalf("应从注册表命中:got=%q want=%q", got, want)
	}
	if registryCalls != 1 || pathCalls != 0 || outputCalls != 0 || envCalls != 0 {
		t.Fatalf("注册表有效后不应执行其余探测:registry=%d path=%d output=%d env=%d",
			registryCalls, pathCalls, outputCalls, envCalls)
	}
}

func TestProbeRegistryRequiresREG_SZ(t *testing.T) {
	badRoot, _ := fakeInstall(t)
	goodRoot, want := fakeInstall(t)
	var calls int
	p := &Probe{
		Registry: func(hkey uintptr, _ string) (uint32, string) {
			calls++
			if hkey == uintptr(syscall.HKEY_LOCAL_MACHINE) {
				return regExpandSZ, badRoot
			}
			return regSZ, goodRoot
		},
		Path:   func() string { t.Fatal("注册表 HKCU 命中后不应再走 PATH"); return "" },
		Output: func(context.Context, string, ...string) string { t.Fatal("不应走外部兜底"); return "" },
		Getenv: func(string) string { t.Fatal("不应走 Scoop/Winget"); return "" },
	}
	if got := p.Resolve(); got != want {
		t.Fatalf("REG_EXPAND_SZ 应被忽略并继续 HKCU:got=%q want=%q", got, want)
	}
	if calls != 2 {
		t.Fatalf("应先查 HKLM 再查 HKCU,实际查询 %d 次", calls)
	}

	if got := regSZString(regExpandSZ, []uint16{'C', ':', '\\'}); got != "" {
		t.Fatalf("REG_EXPAND_SZ 不能当 REG_SZ 使用:got=%q", got)
	}
	if got := regSZString(regSZ, []uint16{'C', ':', '\\', 'G', 'i', 't', 0}); got != `C:\Git` {
		t.Fatalf("REG_SZ UTF-16 解码不对:got=%q", got)
	}
}

func TestProbeSkipsUnusableCandidatesAndUsesLaterPath(t *testing.T) {
	badRoot, _ := fakeInstall(t)
	if err := os.Remove(filepath.Join(badRoot, "usr", "bin", "bash.exe")); err != nil {
		t.Fatal(err)
	}
	badPathRoot := t.TempDir()
	addGitExe(t, badPathRoot) // git.exe without a nearby usr\bin\bash.exe
	goodRoot, want := fakeInstall(t)
	goodExe := addGitExe(t, goodRoot)

	sep := string(filepath.ListSeparator)
	outputCalls, envCalls := 0, 0
	p := &Probe{
		Static: []string{filepath.Join(t.TempDir(), "missing")},
		Registry: func(uintptr, string) (uint32, string) {
			return regSZ, badRoot
		},
		Path: func() string {
			return filepath.Join(badPathRoot, "cmd") + sep + filepath.Dir(goodExe)
		},
		Output: func(context.Context, string, ...string) string {
			outputCalls++
			return ""
		},
		Getenv: func(string) string { envCalls++; return "" },
	}
	if got := p.Resolve(); got != want {
		t.Fatalf("应跳过不可用候选并命中后续 PATH 项:got=%q want=%q", got, want)
	}
	if outputCalls != 0 || envCalls != 0 {
		t.Fatalf("PATH 命中后不应执行外部兜底或 Scoop/Winget:output=%d env=%d", outputCalls, envCalls)
	}
}

func TestProbePathTraversalOrderAndGitExeFilter(t *testing.T) {
	root1, usr1 := fakeInstall(t)
	exe1 := addGitExe(t, root1)
	root2, usr2 := fakeInstall(t)
	exe2 := addGitExe(t, root2)

	shimRoot := t.TempDir()
	shimDir := filepath.Join(shimRoot, "cmd")
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shimDir, "git.cmd"), []byte("@echo off\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirAsExe := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirAsExe, "git.exe"), 0o755); err != nil {
		t.Fatal(err)
	}

	sep := string(filepath.ListSeparator)
	newProbe := func(path string) *Probe {
		return &Probe{
			Path: func() string { return path },
			Output: func(context.Context, string, ...string) string {
				t.Fatal("PATH 命中时不应运行 git fallback")
				return ""
			},
			Getenv: func(string) string { return "" },
		}
	}

	if got := newProbe(filepath.Dir(exe1) + sep + filepath.Dir(exe2)).Resolve(); got != usr1 {
		t.Fatalf("PATH 顺序第一项应优先:got=%q want=%q", got, usr1)
	}
	if got := newProbe(filepath.Dir(exe2) + sep + filepath.Dir(exe1)).Resolve(); got != usr2 {
		t.Fatalf("PATH 顺序应决定先后:got=%q want=%q", got, usr2)
	}
	if got := newProbe(shimDir + sep + dirAsExe + sep + filepath.Dir(exe1)).Resolve(); got != usr1 {
		t.Fatalf("git.cmd 与名为 git.exe 的目录不应命中:got=%q want=%q", got, usr1)
	}
}

func TestProbePathTraversalDoesNotSearchCwd(t *testing.T) {
	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, "usr", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "usr", "bin", "bash.exe"), []byte("MZ"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "git.exe"), []byte("MZ"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)

	emptyPath := t.TempDir()
	p := &Probe{
		Path: func() string { return emptyPath },
		// The old where.exe path searched cwd implicitly; direct PATH traversal
		// must not pick up a git.exe sitting in the current directory.
		Output: func(context.Context, string, ...string) string { return "" },
		Getenv: func(string) string { return "" },
	}
	if got := p.Resolve(); got != "" {
		t.Fatalf("PATH 不含 cwd 时不应搜索当前目录:got=%q", got)
	}

	p2 := &Probe{
		Path:   func() string { return work },
		Output: func(context.Context, string, ...string) string { return "" },
		Getenv: func(string) string { return "" },
	}
	if got := p2.Resolve(); got != filepath.Join(work, "usr", "bin") {
		t.Fatalf("PATH 显式包含 cwd 时应命中:got=%q want=%q", got, filepath.Join(work, "usr", "bin"))
	}
}

func TestProbeFallbackGitExecPathUsesBudget(t *testing.T) {
	root, want := fakeInstall(t)
	start := time.Now()
	var gotRemaining time.Duration
	var gotArgs []string
	p := &Probe{
		Path: func() string { return t.TempDir() },
		Output: func(ctx context.Context, name string, args ...string) string {
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Fatal("git fallback 必须带总预算 deadline")
			}
			gotRemaining = time.Until(deadline)
			gotArgs = append([]string{name}, args...)
			return "\r\n" + filepath.Join(root, "mingw64", "libexec", "git-core") + "\r\n"
		},
		Getenv: func(string) string {
			t.Fatal("git --exec-path 命中后不应继续 Scoop/Winget")
			return ""
		},
	}
	if got := p.Resolve(); got != want {
		t.Fatalf("git --exec-path 兜底未命中:got=%q want=%q", got, want)
	}
	if len(gotArgs) != 2 || gotArgs[0] != "git" || gotArgs[1] != "--exec-path" {
		t.Fatalf("fallback 命令不对:got=%q", gotArgs)
	}
	if gotRemaining <= 0 || gotRemaining > ProbeBudget || time.Since(start) > ProbeBudget {
		t.Fatalf("fallback 预算异常:remaining=%v elapsed=%v budget=%v", gotRemaining, time.Since(start), ProbeBudget)
	}
}

func TestProbeFallsBackToScoopAfterExternalFallback(t *testing.T) {
	home := t.TempDir()
	scoopUsr := filepath.Join(home, `scoop`, `apps`, `git`, `current`, `usr`, `bin`)
	if err := os.MkdirAll(scoopUsr, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scoopUsr, "bash.exe"), []byte("MZ"), 0o644); err != nil {
		t.Fatal(err)
	}
	outputCalls := 0
	env := map[string]string{"USERPROFILE": home, "LOCALAPPDATA": ""}
	p := &Probe{
		Path: func() string { return t.TempDir() },
		Output: func(context.Context, string, ...string) string {
			outputCalls++
			return ""
		},
		Getenv: func(k string) string { return env[k] },
	}
	if got := p.Resolve(); got != scoopUsr {
		t.Fatalf("Scoop 落点应为最后兜底:got=%q want=%q", got, scoopUsr)
	}
	if outputCalls != 1 {
		t.Fatalf("Scoop 之前应先执行一次 git fallback,实际 %d 次", outputCalls)
	}
}

func TestProbeCachesDynamicProbe(t *testing.T) {
	root, want := fakeInstall(t)
	calls := 0
	p := &Probe{
		Static: []string{filepath.Join(t.TempDir(), "missing")},
		Registry: func(uintptr, string) (uint32, string) {
			calls++
			return regSZ, root
		},
	}
	for i := 0; i < 3; i++ {
		if got := p.Resolve(); got != want {
			t.Fatalf("第 %d 次调用结果不对:got=%q want=%q", i+1, got, want)
		}
	}
	if calls != 1 {
		t.Fatalf("动态探测必须缓存,3 次调用实际执行 %d 次(应为 1)", calls)
	}
}

func TestProbeReturnsEmptyWhenNothingUsable(t *testing.T) {
	p := &Probe{
		Static: []string{filepath.Join(t.TempDir(), "missing")},
		Registry: func(uintptr, string) (uint32, string) {
			return 0, ""
		},
		Path:   func() string { return filepath.Join(t.TempDir(), "missing") },
		Output: func(context.Context, string, ...string) string { return "" },
		Getenv: func(string) string { return "" },
	}
	if got := p.Resolve(); got != "" {
		t.Fatalf("全都不可用时应返回空串:got=%q", got)
	}
}

func TestScoopWingetUsrBins(t *testing.T) {
	up := t.TempDir()
	la := t.TempDir()
	env := map[string]string{"USERPROFILE": up, "LOCALAPPDATA": la}
	getenv := func(k string) string { return env[k] }

	got := scoopWingetUsrBins(getenv)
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
	if got := scoopWingetUsrBins(func(string) string { return "" }); len(got) != 0 {
		t.Fatalf("环境变量为空时不该给候选:got=%q", got)
	}
	got = scoopWingetUsrBins(func(k string) string {
		if k == "USERPROFILE" {
			return up
		}
		return ""
	})
	want = []string{filepath.Join(up, `scoop`, `apps`, `git`, `current`, `usr`, `bin`)}
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("只设 USERPROFILE 时应只给 Scoop:got=%q want=%q", got, want)
	}
}

func TestScoopWingetUsrBinsHonorsScoopRoots(t *testing.T) {
	user := t.TempDir()
	global := t.TempDir()
	local := t.TempDir()
	env := map[string]string{
		"SCOOP":        user,
		"SCOOP_GLOBAL": global,
		"USERPROFILE":  filepath.Join(t.TempDir(), "ignored-profile"),
		"LOCALAPPDATA": local,
	}
	getenv := func(k string) string { return env[k] }

	got := scoopWingetUsrBins(getenv)
	want := []string{
		filepath.Join(user, `apps`, `git`, `current`, `usr`, `bin`),
		filepath.Join(global, `apps`, `git`, `current`, `usr`, `bin`),
		filepath.Join(local, `Programs`, `Git`, `usr`, `bin`),
	}
	if len(got) != len(want) {
		t.Fatalf("数量不对:got=%q want=%q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 条不对:got=%q want=%q", i, got[i], want[i])
		}
	}
}

func TestProbeRegistryInstallPath(t *testing.T) {
	t.Run("continues-after-wrong-type", func(t *testing.T) {
		var views []uint32
		typ, got := probeRegistryInstallPath(func(view uint32) (uint32, string) {
			views = append(views, view)
			switch view {
			case rrfSubKeyWOW6432:
				return regSZ, `C:\Git`
			case rrfSubKeyWOW6464:
				return 0, ""
			default:
				return regExpandSZ, ""
			}
		})
		if typ != regSZ || got != `C:\Git` {
			t.Fatalf("typ=%d value=%q", typ, got)
		}
		wantViews := []uint32{0, rrfSubKeyWOW6464, rrfSubKeyWOW6432}
		if len(views) != len(wantViews) {
			t.Fatalf("views=%v want=%v", views, wantViews)
		}
		for i := range wantViews {
			if views[i] != wantViews[i] {
				t.Fatalf("views=%v want=%v", views, wantViews)
			}
		}
	})
	t.Run("keeps-last-type-without-reg-sz", func(t *testing.T) {
		typ, got := probeRegistryInstallPath(func(view uint32) (uint32, string) {
			if view == 0 {
				return regExpandSZ, ""
			}
			return 0, ""
		})
		if typ != regExpandSZ || got != "" {
			t.Fatalf("typ=%d value=%q", typ, got)
		}
	})
	t.Run("empty-value-is-not-accepted", func(t *testing.T) {
		calls := 0
		typ, got := probeRegistryInstallPath(func(uint32) (uint32, string) {
			calls++
			return regSZ, ""
		})
		if typ != regSZ || got != "" || calls != 3 {
			t.Fatalf("typ=%d value=%q calls=%d", typ, got, calls)
		}
	})
}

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

func TestReadRegistryInstallPathMissingKey(t *testing.T) {
	typ, value := ReadRegistryInstallPath(uintptr(syscall.HKEY_CURRENT_USER), `SOFTWARE\WinbashProbeMissing-7e4c2f`)
	if typ != 0 || value != "" {
		t.Fatalf("不存在的注册表值应返回空:typ=%d value=%q", typ, value)
	}
}

func TestProbeLongAndShortPathConsistency(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Long Directory Name 123456789")
	want := filepath.Join(root, "usr", "bin")
	if err := os.MkdirAll(want, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(want, "bash.exe"), []byte("MZ"), 0o644); err != nil {
		t.Fatal(err)
	}
	addGitExe(t, root)
	ptr, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		t.Fatal(err)
	}
	var buf [32768]uint16
	n, err := syscall.GetShortPathName(ptr, &buf[0], uint32(len(buf)))
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skipf("当前卷不支持短名: %v", err)
	}
	if err != nil || n >= uint32(len(buf)) {
		t.Fatalf("GetShortPathName(%q): n=%d err=%v", root, n, err)
	}
	short := syscall.UTF16ToString(buf[:n])
	if strings.EqualFold(short, root) {
		t.Skip("临时目录没有独立的 8.3 短名")
	}

	sameFixtureFile := func(got, wantFile string) bool {
		a, err := os.Stat(got)
		if err != nil {
			t.Fatalf("stat %q: %v", got, err)
		}
		b, err := os.Stat(wantFile)
		if err != nil {
			t.Fatalf("stat %q: %v", wantFile, err)
		}
		return os.SameFile(a, b)
	}
	wantBash := filepath.Join(want, "bash.exe")
	if !sameFixtureFile(filepath.Join(short, `usr`, `bin`, "bash.exe"), wantBash) {
		t.Fatalf("短名夹具应与长名指向同一 bash.exe: root=%q short=%q", root, short)
	}

	pReg := &Probe{
		Registry: func(uintptr, string) (uint32, string) { return regSZ, short },
	}
	got := pReg.Resolve()
	if !sameFixtureFile(filepath.Join(got, "bash.exe"), wantBash) {
		t.Fatalf("注册表短名应命中原安装:got=%q", got)
	}

	pPath := &Probe{
		Path:   func() string { return filepath.Join(short, "cmd") },
		Output: func(context.Context, string, ...string) string { t.Fatal("不应运行 fallback"); return "" },
		Getenv: func(string) string { return "" },
	}
	got = pPath.Resolve()
	if !sameFixtureFile(filepath.Join(got, "bash.exe"), wantBash) {
		t.Fatalf("PATH 短名应命中原安装:got=%q", got)
	}
}

func TestDefaultProbeDynamicFindsGitOnThisMachine(t *testing.T) {
	p := New()
	p.Static = nil
	realOutput := p.Output
	outputCalls := 0
	p.Output = func(ctx context.Context, name string, args ...string) string {
		outputCalls++
		return realOutput(ctx, name, args...)
	}
	got := p.Resolve()
	if got == "" {
		t.Skip("这台机器上动态探测链也没找到 Git Bash(没装,或注册表/PATH/git 都不可用)")
	}
	if !HasGitBash(got) {
		t.Fatalf("探测链交出的目录不可用:got=%q", got)
	}
	t.Logf("动态探测命中: %s(外部命令调用 %d 次)", got, outputCalls)
}

func TestDefaultProbeStaticHitRunsNoSubprocess(t *testing.T) {
	p := New()
	p.Output = func(context.Context, string, ...string) string {
		t.Fatal("标准安装静态命中不应执行任何探测子进程")
		return ""
	}
	got := p.Resolve()
	if got == "" {
		t.Skip("这台机器没有标准安装的 Git Bash")
	}
	if !HasGitBash(got) {
		t.Fatalf("默认探测结果不可用:got=%q", got)
	}
	t.Logf("标准安装静态命中: %s", got)
}
