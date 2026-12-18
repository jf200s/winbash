package shell

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"winbash/internal/testenv"
)

type compatCase struct {
	Name               string   `json:"name"`
	Kind               string   `json:"kind"`
	Whitelist          string   `json:"whitelist"`
	Script             string   `json:"script"`
	Args               []string `json:"args"`
	Stdin              string   `json:"stdin"`
	WantExit           int      `json:"want_exit"`
	WantStderrContains string   `json:"want_stderr_contains"`
	OptIn              *bool    `json:"opt_in"`
	OutputCompatible   *bool    `json:"output_compatible"`
	Note               string   `json:"note"`
}

type compatManifest struct {
	Schema  int               `json:"schema"`
	Scope   string            `json:"scope"`
	Fixture map[string]string `json:"fixture"`
	Cases   []compatCase      `json:"cases"`
}

func runChecklistBash(t *testing.T, bash, dir, script string, args []string, stdin string) (string, string, int) {
	t.Helper()
	cmdArgs := []string{"-c", script}
	cmdArgs = append(cmdArgs, args...)
	cmd := exec.Command(bash, cmdArgs...)
	if isMSYSBinary(bash) {
		parts := []string{quoteMSYSArg(bash), "-c", quoteMSYSArg(script)}
		for _, a := range args {
			parts = append(parts, quoteMSYSArg(a))
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: strings.Join(parts, " ")}
	}
	cmd.Dir = dir
	cmd.Env = testenv.WithPosixPath(testenv.CleanBashEnv(), filepath.Dir(bash))
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("运行真 bash %q 失败: %v", script, err)
	}
	return stdout.String(), stderr.String(), code
}

func TestBashCompatibilityChecklist(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "compat-checklist.json"))
	if err != nil {
		t.Fatalf("读取兼容清单: %v", err)
	}
	var m compatManifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("解析 compat-checklist.json: %v", err)
	}
	if m.Schema != 1 || strings.TrimSpace(m.Scope) == "" || len(m.Cases) == 0 {
		t.Fatalf("清单头无效: schema=%d scope=%q cases=%d", m.Schema, m.Scope, len(m.Cases))
	}

	fixture := t.TempDir()
	for name, content := range m.Fixture {
		if filepath.IsAbs(name) || strings.Contains(name, "..") {
			t.Fatalf("夹具文件名不合法: %q", name)
		}
		p := filepath.Join(fixture, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	bash := findRealBash(t)
	seen := map[string]bool{}
	for _, c := range m.Cases {
		c := c
		if c.Name == "" || seen[c.Name] {
			t.Fatalf("用例名缺失或重复: %q", c.Name)
		}
		seen[c.Name] = true
		if c.Note == "" || c.Script == "" {
			t.Errorf("%s: note/script 不能为空", c.Name)
		}
		if c.OptIn == nil || c.OutputCompatible == nil {
			t.Errorf("%s: 必须登记 opt_in 与 output_compatible 验收项", c.Name)
			continue
		}
		switch c.Whitelist {
		case "allow", "deny", "careful":
		default:
			t.Errorf("%s: 未知 whitelist=%q", c.Name, c.Whitelist)
		}
		if c.OutputCompatible != nil && !*c.OutputCompatible {
			t.Errorf("%s: 现有默认输出必须保持兼容；若确要破坏兼容必须显式 opt-in 而不是改默认", c.Name)
		}

		t.Run(c.Name, func(t *testing.T) {
			s := NewSession()
			defer s.Close()
			if err := s.ChangeDir(context.Background(), fixture); err != nil {
				t.Fatalf("切夹具目录失败: %v", err)
			}
			if c.Stdin != "" {
				s.SetStdinBytes([]byte(c.Stdin))
			}
			gotOut, gotExit, errs := s.RunArgs(context.Background(), c.Script, append([]string(nil), c.Args...), false)
			gotErr := strings.Join(errs, "\n")

			switch c.Kind {
			case "same":
				bashOut, bashErr, bashExit := runChecklistBash(t, bash, fixture, c.Script, c.Args, c.Stdin)
				if gotExit != bashExit || gotOut != bashOut || strings.TrimSpace(gotErr) != strings.TrimSpace(bashErr) {
					t.Fatalf("与真 bash 不一致:\n  bash   : exit=%d stdout=%q stderr=%q\n  winbash: exit=%d stdout=%q stderr=%q",
						bashExit, bashOut, bashErr, gotExit, gotOut, gotErr)
				}
				if c.Whitelist != "allow" {
					t.Errorf("same 用例应允许进入白名单，whitelist=%q", c.Whitelist)
				}
			case "rejected":
				if gotExit != c.WantExit || gotExit != 2 || gotOut != "" ||
					c.WantStderrContains == "" || !strings.Contains(gotErr, c.WantStderrContains) {
					t.Fatalf("拒绝用例不符: exit=%d(want %d) stdout=%q stderr=%q(应含 %q)",
						gotExit, c.WantExit, gotOut, gotErr, c.WantStderrContains)
				}
				if c.Whitelist != "deny" {
					t.Errorf("拒绝用例应标为 deny，whitelist=%q", c.Whitelist)
				}
			case "difference":
				bashOut, bashErr, bashExit := runChecklistBash(t, bash, fixture, c.Script, c.Args, c.Stdin)
				if gotExit != c.WantExit || gotOut == "" || strings.TrimSpace(gotErr) != "" {
					t.Fatalf("差异用例 winbash 输出异常: exit=%d(want %d) stdout=%q stderr=%q",
						gotExit, c.WantExit, gotOut, gotErr)
				}
				if gotExit == bashExit && gotOut == bashOut && gotErr == bashErr {
					t.Fatalf("差异用例与真 bash 相同，应改为 same 或更新已知差异: out=%q", gotOut)
				}
				if c.Whitelist != "careful" {
					t.Errorf("差异用例应标为 careful，whitelist=%q", c.Whitelist)
				}
			default:
				t.Fatalf("未知 kind=%q", c.Kind)
			}
		})
	}
}
