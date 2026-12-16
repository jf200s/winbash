package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"winbash/internal/shell"
)

func TestScriptBatchRejectsOptions(t *testing.T) {
	for _, args := range [][]string{
		{"--serve"}, {"--stop"}, {"--status"}, {"--forget-session", "named"},
		{"--detach"}, {"--wait"}, {"-c", "echo hi"}, {"--script", "echo hi"}, {"echo"},
		{"--json"}, {"-j"}, {"--json-batch", "-c", "sys os"}, {"--fresh", "--session", "named"},
	} {
		code, out, stderr := runCLI(t, append([]string{"--endpoint", tmpEndpoint(t), "--batch"}, args...)...)
		if code != 2 || out != "" || stderr == "" {
			t.Errorf("%v: exit=%d stdout=%q stderr=%q", args, code, out, stderr)
		}
	}
}

func TestScriptBatchWindowsE2E(t *testing.T) {
	exe, ep := buildWinbash(t), benchEndpoint(t)
	defer runWinbash(t, exe, ep, "--stop")
	invoke := func(input string, want int, nested bool) (string, string) {
		t.Helper()
		cmd := exec.Command(exe, "--endpoint", ep, "--batch", "--session", "script-batch")
		if nested {
			cmd.Env = append(os.Environ(), shell.EnvNested+"=1")
		}
		cmd.Stdin = strings.NewReader(input)
		var out, errs bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errs
		err := cmd.Run()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
			t.Fatalf("want exit %d, got %v (%v) stdout=%q stderr=%q", want, cmd.ProcessState, err, out.String(), errs.String())
		}
		return out.String(), errs.String()
	}
	if out, diag := invoke(`["echo bad",null]`, 2, false); out != "" || !strings.Contains(diag, "--batch") {
		t.Fatalf("bad input: stdout=%q stderr=%q", out, diag)
	}
	if _, err := os.Stat(ep); !os.IsNotExist(err) {
		t.Fatalf("malformed input started daemon: %v", err)
	}
	for _, nested := range []bool{false, true} {
		out, diag := invoke(`["wb_batch_test=ok","false","echo \"$wb_batch_test\"","cat"]`, 1, nested)
		var rows []struct {
			Exit   int
			Stdout string
			Errors []string
		}
		if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 4 || diag != "" ||
			rows[0].Exit != 0 || rows[1].Exit != 1 || rows[2].Exit != 0 || rows[2].Stdout != "ok\n" ||
			rows[3].Exit != 0 || rows[3].Stdout != "" {
			t.Fatalf("nested=%t stdout=%q stderr=%q err=%v", nested, out, diag, err)
		}
	}
	if out, code := runWinbash(t, exe, ep, "--session", "script-batch", "-c", "echo $wb_batch_test"); code != 0 || out != "ok\n" {
		t.Fatalf("same session: exit=%d out=%q", code, out)
	}
}
