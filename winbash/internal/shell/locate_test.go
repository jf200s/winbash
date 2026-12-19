package shell

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winbash/internal/builtins"
	"winbash/internal/errs"
)

// locate 单入口与动态 PATH 的单元测试。
// 行为不变(④ 三行式、command -v、③ 层执行)由既有测试钉:classify_test.go、
// commandv_test.go、scriptname_test.go 等;这里钉新增的三件事:
// 定位结果随层一起返回、miss 后动态发现新安装工具、路径隔离。

// TestLocateReturnsPathWithAbsForBareName 钉「(层, 绝对路径)一起带走」这个契约:
// runExternal 对裸名字不再自己扫,拿的就是这里返回的 abs。
func TestLocateReturnsPathWithAbsForBareName(t *testing.T) {
	dir := t.TempDir()
	name := "wb-locate-hit-cmd"
	if err := os.WriteFile(filepath.Join(dir, name+".exe"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	lay, abs := locate(name, dir)
	if lay != layerPath {
		t.Fatalf("lay=%v want layerPath", lay)
	}
	if want := filepath.Join(dir, name+".exe"); abs != want {
		t.Fatalf("abs=%q want %q", abs, want)
	}
}

func TestLocateUsesSessionPATHEXT(t *testing.T) {
	dir := t.TempDir()
	name := "wb-locate-session-pathext"
	want := filepath.Join(dir, name+".xyz")
	if err := os.WriteFile(want, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	lay, abs := locate(name, dir, builtins.PathExts(".XYZ"))
	if lay != layerPath || abs != want {
		t.Fatalf("lay=%v abs=%q want (layerPath, %q)", lay, abs, want)
	}
}

// TestLocateSeesToolInstalledAfterMiss ensures a tool installed into an
// unchanged PATH becomes visible on the next request.
func TestLocateSeesToolInstalledAfterMiss(t *testing.T) {
	dir := t.TempDir()
	name := "wb-locate-miss-cmd"

	if lay, abs := locate(name, dir); lay != layerMissing || abs != "" {
		t.Fatalf("first lookup: lay=%v abs=%q want (layerMissing, \"\")", lay, abs)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".exe"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	lay, abs := locate(name, dir)
	if lay != layerPath || abs == "" {
		t.Fatalf("newly installed tool was not found: lay=%v abs=%q", lay, abs)
	}
}

// TestLocateSearchPathIsolation 钉路径隔离:同一条命令在 A 路径下 miss,
// 不得污染 B 路径下的判定。
func TestLocateSearchPathIsolation(t *testing.T) {
	dirA := t.TempDir() // 没有这个命令
	dirB := t.TempDir()
	name := "wb-locate-iso-cmd"
	if err := os.WriteFile(filepath.Join(dirB, name+".exe"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if lay, _ := locate(name, dirA); lay != layerMissing {
		t.Fatalf("dirA: lay=%v want layerMissing", lay)
	}
	lay, abs := locate(name, dirB)
	if lay != layerPath {
		t.Fatalf("dirB: lay=%v want layerPath", lay)
	}
	if want := filepath.Join(dirB, name+".exe"); abs != want {
		t.Fatalf("dirB: abs=%q want %q", abs, want)
	}
}

// TestLocatePathFormMissUsesSessionPath 钉路径写法的 miss 不会污染其它目录。
func TestLocatePathFormMissUsesSessionPath(t *testing.T) {
	dir := t.TempDir()
	name := "wb-locate-pathform.sh"
	if lay, _ := locate("./"+name, dir); lay != layerMissing {
		t.Fatalf("path-form miss: lay=%v want layerMissing", lay)
	}
}

// TestLocateShortCircuitsAtUpperLayers 钉 ①/② 的优先级短路:这两层命中后
// 不应扫描 PATH。
func TestLocateShortCircuitsAtUpperLayers(t *testing.T) {
	if lay, abs := locate("ls", ""); lay != layerBuiltin || abs != "" {
		t.Fatalf("ls: lay=%v abs=%q want (layerBuiltin, \"\")", lay, abs)
	}
	if lay, abs := locate("ps", ""); lay != layerWinmgmt || abs != "" {
		t.Fatalf("ps: lay=%v abs=%q want (layerWinmgmt, \"\")", lay, abs)
	}
}

// TestMissingCommandStillErrorsLikeBefore 钉每次 miss 走完 ④ 层的全套产出:
// 三行式错误 + exit 127,同时确保没有缓存状态改变错误形状。
func TestMissingCommandStillErrorsLikeBefore(t *testing.T) {
	s := NewSession()
	defer s.Close()
	name := "wb-cached-miss-cmd"

	_, exit1, _ := s.Run(context.Background(), name, false)
	if exit1 != errs.ExitNotFound {
		t.Fatalf("first run: exit=%d want %d", exit1, errs.ExitNotFound)
	}

	_, exit2, errs2 := s.Run(context.Background(), name, false)
	if exit2 != errs.ExitNotFound {
		t.Fatalf("second run: exit=%d want %d", exit2, errs.ExitNotFound)
	}
	joined := strings.Join(errs2, "\n")
	if !strings.Contains(joined, name) {
		t.Fatalf("error must still name the command: %q", joined)
	}
	if n := strings.Count(joined, "\n"); n != 2 {
		t.Fatalf("error must stay three lines, got %d: %q", n+1, joined)
	}
}

func TestSessionFindsToolInstalledAfterMiss(t *testing.T) {
	if gitBashUsrBin() == "" {
		t.Skip("Git Bash 不在标准位置,跳过执行 shebang 工具的用例")
	}
	dir := t.TempDir()
	name := "wb-late-installed-tool"
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	s := NewSession()
	defer s.Close()
	if _, exit, _ := s.Run(context.Background(), name, false); exit != errs.ExitNotFound {
		t.Fatalf("first run (%s) exit=%d, want %d", name, exit, errs.ExitNotFound)
	}

	writeProbeTool(t, dir, name, "late-tool-ok")
	out, exit, errsOut := s.Run(context.Background(), name, false)
	if exit != 0 || !strings.Contains(out, "late-tool-ok") {
		t.Fatalf("installed tool did not run: exit=%d out=%q errs=%v", exit, out, errsOut)
	}
	whichOut, exit, errsOut := s.Run(context.Background(), "which "+name, false)
	if exit != 0 || !strings.Contains(whichOut, dir) {
		t.Fatalf("which disagrees with execution: exit=%d out=%q errs=%v", exit, whichOut, errsOut)
	}
}
