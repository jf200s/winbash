package shell

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

var updateMVdanManifest = flag.Bool("update-mvdan-manifest", false, "rewrite computed fields of third_party/mvdan-sh/WINBASH-PATCHES.json")

type mvdanManifest struct {
	Schema   int `json:"schema"`
	Upstream struct {
		Module  string `json:"module"`
		Version string `json:"version"`
		ZipH1   string `json:"zip_h1"`
		GoModH1 string `json:"gomod_h1"`
	} `json:"upstream"`
	Patches []struct {
		ID    string   `json:"id"`
		Name  string   `json:"name"`
		Files []string `json:"files"`
		Tests []string `json:"tests"`
	} `json:"patches"`
	Files      map[string]string `json:"files"`
	FileCount  int               `json:"file_count"`
	TreeSHA256 string            `json:"tree_sha256"`
}

func hashFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s: %v", path, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hashTree(files map[string]string) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		fmt.Fprintf(h, "%s\n%s\n", name, files[name])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func scanVendorTree(t *testing.T, dir, manifestName string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == manifestName {
			return nil
		}
		files[rel] = hashFile(t, path)
		return nil
	})
	if err != nil {
		t.Fatalf("扫描 %s: %v", dir, err)
	}
	return files
}

func TestVendoredMVdanManifest(t *testing.T) {
	moduleRoot := filepath.Join("..", "..")
	vendorDir := filepath.Join(moduleRoot, "third_party", "mvdan-sh")
	const manifestName = "WINBASH-PATCHES.json"
	manifestPath := filepath.Join(vendorDir, manifestName)
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("读取补丁清单: %v", err)
	}
	var m mvdanManifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("解析 %s: %v", manifestPath, err)
	}
	if m.Schema != 1 {
		t.Fatalf("不认识的清单 schema=%d", m.Schema)
	}
	if m.Upstream.Module != "mvdan.cc/sh/v3" || m.Upstream.Version != "v3.14.1" {
		t.Fatalf("上游版本记录异常: %+v", m.Upstream)
	}
	goMod, err := os.ReadFile(filepath.Join(moduleRoot, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	requireLine := fmt.Sprintf("require %s %s", m.Upstream.Module, m.Upstream.Version)
	replaceLine := fmt.Sprintf("replace %s => ./third_party/mvdan-sh", m.Upstream.Module)
	if !strings.Contains(string(goMod), requireLine) {
		t.Fatalf("go.mod 缺少固定上游版本 %q", requireLine)
	}
	if !strings.Contains(string(goMod), replaceLine) {
		t.Fatalf("go.mod 缺少本地替换 %q", replaceLine)
	}
	goSum, err := os.ReadFile(filepath.Join(moduleRoot, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		fmt.Sprintf("%s %s %s", m.Upstream.Module, m.Upstream.Version, m.Upstream.ZipH1),
		fmt.Sprintf("%s %s/go.mod %s", m.Upstream.Module, m.Upstream.Version, m.Upstream.GoModH1),
	} {
		if !strings.Contains(string(goSum), want) {
			t.Fatalf("go.sum 未固定上游内容: 缺少 %q", want)
		}
	}
	vendorMod, err := os.ReadFile(filepath.Join(vendorDir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if first, _, _ := strings.Cut(string(vendorMod), "\n"); strings.TrimSpace(first) != "module "+m.Upstream.Module {
		t.Fatalf("vendored go.mod 模块行异常: %q", first)
	}

	actual := scanVendorTree(t, vendorDir, manifestName)
	if *updateMVdanManifest {
		m.Files = actual
		m.FileCount = len(actual)
		m.TreeSHA256 = hashTree(actual)
		out, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, '\n')
		if err := os.WriteFile(manifestPath, out, 0o644); err != nil {
			t.Fatalf("更新 %s: %v", manifestPath, err)
		}
		t.Logf("已重写补丁清单: %d 个文件, tree=%s", m.FileCount, m.TreeSHA256)
		return
	}

	if len(m.Files) != m.FileCount {
		t.Fatalf("清单 file_count=%d 与 files 条目数 %d 不一致", m.FileCount, len(m.Files))
	}
	var problems []string
	for rel, want := range m.Files {
		got, ok := actual[rel]
		if !ok {
			problems = append(problems, "清单列出但目录缺失: "+rel)
			continue
		}
		if got != want {
			problems = append(problems, fmt.Sprintf("文件哈希漂移 %s: 实际 %s 清单 %s", rel, got, want))
		}
	}
	for rel := range actual {
		if _, ok := m.Files[rel]; !ok {
			problems = append(problems, "目录新增但清单未记录: "+rel)
		}
	}
	if tree := hashTree(actual); tree != m.TreeSHA256 {
		problems = append(problems, fmt.Sprintf("vendored 树哈希漂移: 实际 %s 清单 %s", tree, m.TreeSHA256))
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		t.Fatalf("vendored mvdan 内容与补丁清单不一致（升级或改补丁后运行 go test ./internal/shell -run '^TestVendoredMVdanManifest$' -update-mvdan-manifest 并核对差异）:\n%s",
			strings.Join(problems, "\n"))
	}

	seenID := map[string]bool{}
	patched := map[string]bool{}
	for _, p := range m.Patches {
		if p.ID == "" || p.Name == "" || seenID[p.ID] {
			t.Fatalf("补丁条目 id/name 缺失或重复: %+v", p)
		}
		seenID[p.ID] = true
		if len(p.Files) == 0 || len(p.Tests) == 0 {
			t.Fatalf("补丁 %s 必须同时列出 files 与差分测试 tests", p.ID)
		}
		for _, f := range p.Files {
			if _, ok := m.Files[f]; !ok {
				t.Errorf("补丁 %s 引用了清单外的文件 %q", p.ID, f)
			}
			patched[f] = true
		}
		for _, tf := range p.Tests {
			info, err := os.Stat(filepath.Join(moduleRoot, filepath.FromSlash(tf)))
			if err != nil || info.IsDir() || info.Size() == 0 {
				t.Errorf("补丁 %s 的差分测试 %q 不存在或为空: %v", p.ID, tf, err)
			}
		}
	}
	if len(m.Patches) < 9 {
		t.Fatalf("补丁清单只有 %d 类，WINBASH-PATCH.md 记录了九类", len(m.Patches))
	}
	for _, must := range []string{
		"expand/param.go", "interp/api.go", "interp/builtin.go", "interp/fdtable.go",
		"interp/handler.go", "interp/interp_test.go", "interp/runner.go", "interp/runner_state.go",
	} {
		if !patched[must] {
			t.Errorf("已打补丁文件 %s 未归入任何补丁条目", must)
		}
	}
}
