package main

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"winbash/internal/shell"
)

func TestJSONBatchCLIRejectsIncompatibleOptions(t *testing.T) {
	for _, args := range [][]string{
		{"sys", "os"}, {"-c", "sys os", "arg"}, {"--detach", "-c", "sys os"},
		{"--status", "-c", "sys os"}, {"--stop", "-c", "sys os"}, {"--serve", "-c", "sys os"},
		{"--json=false", "-c", "sys os"}, {"--wait", "-c", "sys os"},
	} {
		code, out, stderr := runCLI(t, append([]string{"--endpoint", tmpEndpoint(t), "--json-batch"}, args...)...)
		if code != 2 || out != "" || stderr == "" {
			t.Errorf("%v: exit=%d out=%q stderr=%q", args, code, out, stderr)
		}
	}
}

func TestJSONBatchNestedRejectsScript(t *testing.T) {
	t.Setenv(shell.EnvNested, "1")
	code, out, stderr := runCLI(t, "--endpoint", tmpEndpoint(t), "--json-batch", "--script", "sys os; echo unexpected")
	if code != 2 || out != "" || !strings.Contains(stderr, "--json-batch") {
		t.Errorf("exit=%d out=%q stderr=%q", code, out, stderr)
	}
}

// 引擎起不来仍有结果文档，不能把两次失败直接变成空的 stdout。
func TestJSONBatchNestedMissingEngine(t *testing.T) {
	t.Setenv(shell.EnvNested, "1")
	empty := t.TempDir()
	for _, k := range []string{"PATH", "ProgramFiles", "LOCALAPPDATA", "USERPROFILE"} {
		t.Setenv(k, empty)
	}
	code, out, stderr := runCLI(t, "--endpoint", tmpEndpoint(t), "--json-batch", "--script", "sys os; sys mem")
	var doc struct {
		OK      bool
		Exit    int
		Results []struct{ Exit int }
		Errors  []string
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || code != 1 || doc.OK || doc.Exit != code || len(doc.Results) != 2 || doc.Results[0].Exit != 1 || doc.Results[1].Exit != 1 || len(doc.Errors) != 2 || !strings.Contains(stderr, "第 2 条") {
		t.Fatalf("exit=%d out=%q stderr=%q err=%v", code, out, stderr, err)
	}
}

type shortBatchWriter struct{}

func (shortBatchWriter) Write(p []byte) (int, error) { return len(p) / 2, nil }

// 真 CLI → daemon → 常驻 pwsh。分开收集 stdout 和 stderr，整段解码而非按行拆。
func TestJSONBatchWindowsE2E(t *testing.T) {
	exe, ep := buildWinbash(t), benchEndpoint(t)
	defer runWinbash(t, exe, ep, "--stop")
	invoke := func(want int, args ...string) (string, string) {
		t.Helper()
		cmd := exec.Command(exe, append([]string{"--endpoint", ep}, args...)...)
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		err := cmd.Run()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
			t.Fatalf("%v: want exit %d, got %v (%v) out=%q stderr=%q", args, want, cmd.ProcessState, err, out.String(), stderr.String())
		}
		return out.String(), stderr.String()
	}
	type report struct {
		OK      bool
		Exit    int
		Results []struct {
			Exit int
			Rows []map[string]any
		}
		Errors []string
	}
	out, stderr := invoke(0, "--json", "--json-batch", "-c", "sys os; sys mem")
	var ok report
	if err := json.Unmarshal([]byte(out), &ok); err != nil || !ok.OK || ok.Exit != 0 || len(ok.Results) != 2 || len(ok.Results[0].Rows) == 0 || len(ok.Results[1].Rows) == 0 || len(ok.Errors) != 0 || stderr != "" {
		t.Fatalf("batch: out=%q stderr=%q err=%v", out, stderr, err)
	}
	var diag bytes.Buffer
	if code := run([]string{"--endpoint", ep, "--json-batch", "-c", "sys os"}, shortBatchWriter{}, &diag); code != 1 || !strings.Contains(diag.String(), "输出未写完") {
		t.Fatalf("short write: exit=%d stderr=%q", code, diag.String())
	}
	out, stderr = invoke(2, "--json-batch", "-c", "sys os; sys --bad")
	var failed report
	if err := json.Unmarshal([]byte(out), &failed); err != nil || failed.OK || failed.Exit != 2 || len(failed.Results) != 2 || len(failed.Results[0].Rows) == 0 || failed.Results[1].Exit != 2 || failed.Results[1].Rows != nil || len(failed.Errors) != 1 || !strings.Contains(stderr, "第 2 条") {
		t.Fatalf("partial failure: out=%q stderr=%q err=%v", out, stderr, err)
	}
	out, stderr = invoke(2, "--json-batch", "-c", "sys os; echo unexpected")
	if out != "" || !strings.Contains(stderr, "--json-batch") {
		t.Fatalf("unsupported script: out=%q stderr=%q", out, stderr)
	}
	out, stderr = invoke(0, "--json", "-c", "sys os")
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) == 0 || stderr != "" {
		t.Fatalf("legacy single: out=%q stderr=%q err=%v", out, stderr, err)
	}
	out, stderr = invoke(0, "--json", "-c", "sys os; sys mem")
	if json.Valid([]byte(out)) || strings.Count(stderr, "--json-batch") != 1 {
		t.Fatalf("legacy multi: out=%q stderr=%q", out, stderr)
	}
}
