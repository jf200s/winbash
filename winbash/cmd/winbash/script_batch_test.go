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
		{"--serve"}, {"--stop"}, {"--status"}, {"--status-json"}, {"--forget-session", "named"},
		{"--detach"}, {"--wait"}, {"-c", "echo hi"}, {"--script", "echo hi"}, {"echo"},
		{"--json"}, {"-j"}, {"--json-batch", "-c", "sys os"}, {"--fresh", "--session", "named"},
	} {
		code, out, stderr := runCLI(t, append([]string{"--endpoint", tmpEndpoint(t), "--batch"}, args...)...)
		if code != 2 || out != "" || stderr == "" {
			t.Errorf("%v: exit=%d stdout=%q stderr=%q", args, code, out, stderr)
		}
	}
}

func TestScriptBatchEnvelopeE2E(t *testing.T) {
	exe, ep := buildWinbash(t), benchEndpoint(t)
	defer runWinbash(t, exe, ep, "--stop")
	invoke := func(args []string, input string, want int, nested bool) (string, string) {
		t.Helper()
		cmd := exec.Command(exe, append([]string{"--endpoint", ep}, args...)...)
		if nested {
			cmd.Env = append(os.Environ(), shell.EnvNested+"=1")
		}
		cmd.Stdin = strings.NewReader(input)
		var out, errs bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errs
		err := cmd.Run()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
			t.Fatalf("%v want exit %d, got %v (%v) stdout=%q stderr=%q", args, want, cmd.ProcessState, err, out.String(), errs.String())
		}
		return out.String(), errs.String()
	}

	if code, out, diag := runCLI(t, "--batch-envelope"); code != 2 || out != "" || !strings.Contains(diag, "--batch-envelope") {
		t.Fatalf("--batch-envelope 无 --batch 应 exit 2: exit=%d out=%q stderr=%q", code, out, diag)
	}
	if out, diag := invoke([]string{"--batch", "--batch-envelope"}, `["echo ok",null]`, 2, false); out != "" || !strings.Contains(diag, "--batch") {
		t.Fatalf("malformed envelope input: stdout=%q stderr=%q", out, diag)
	}

	for _, nested := range []bool{false, true} {
		out, diag := invoke([]string{"--batch", "--batch-envelope", "--session", "envelope-batch"},
			`["wb_env_test=ok","false","echo \"$wb_env_test\"","cat"]`, 1, nested)
		if diag != "" {
			t.Fatalf("nested=%t unexpected stderr %q", nested, diag)
		}
		var env struct {
			Version            int    `json:"version"`
			TotalCount         int    `json:"total_count"`
			CompletedCount     int    `json:"completed_count"`
			StoppedAt          *int   `json:"stopped_at"`
			Reason             string `json:"reason"`
			ExecutionUncertain bool   `json:"execution_uncertain"`
			FirstExit          int    `json:"first_exit"`
			FailedIndex        *int   `json:"failed_index"`
			Results            []struct {
				Exit   int      `json:"exit"`
				Stdout string   `json:"stdout"`
				Errors []string `json:"errors"`
			} `json:"results"`
		}
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("nested=%t invalid envelope: %v\n%s", nested, err, out)
		}
		if env.Version != 1 || env.TotalCount != 4 || env.CompletedCount != 4 || env.StoppedAt != nil ||
			env.Reason != "completed" || env.ExecutionUncertain || env.FirstExit != 1 ||
			env.FailedIndex == nil || *env.FailedIndex != 1 || len(env.Results) != 4 ||
			env.Results[0].Exit != 0 || env.Results[1].Exit != 1 ||
			env.Results[2].Stdout != "ok\n" || env.Results[3].Exit != 0 || env.Results[3].Stdout != "" {
			t.Fatalf("nested=%t unexpected envelope: %+v", nested, env)
		}
	}
	if out, code := runWinbash(t, exe, ep, "--session", "envelope-batch", "-c", "echo $wb_env_test"); code != 0 || out != "ok\n" {
		t.Fatalf("same session after envelope batch: exit=%d out=%q", code, out)
	}
}

func TestScriptBatchCompressRejectsOptions(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--batch-compress"}, "--batch"},
		{[]string{"--batch", "--batch-compress"}, "--batch-envelope"},
		{[]string{"--batch-envelope", "--batch-compress"}, "--batch"},
	} {
		args := append([]string{"--endpoint", tmpEndpoint(t)}, tc.args...)
		code, out, stderr := runCLI(t, args...)
		if code != 2 || out != "" || !strings.Contains(stderr, tc.want) {
			t.Errorf("%v: exit=%d stdout=%q stderr=%q want %q", args, code, out, stderr, tc.want)
		}
	}
}

func TestScriptBatchCompressE2E(t *testing.T) {
	exe, ep := buildWinbash(t), benchEndpoint(t)
	defer runWinbash(t, exe, ep, "--stop")
	invoke := func(input string, nested bool, extra ...string) (string, string) {
		t.Helper()
		args := append([]string{"--endpoint", ep, "--batch", "--batch-envelope"}, extra...)
		cmd := exec.Command(exe, args...)
		if nested {
			cmd.Env = append(os.Environ(), shell.EnvNested+"=1")
		}
		cmd.Stdin = strings.NewReader(input)
		var out, errs bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errs
		err := cmd.Run()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 0 {
			t.Fatalf("%v want exit 0, got %v (%v) stdout=%q stderr=%q", args, cmd.ProcessState, err, out.String(), errs.String())
		}
		return out.String(), errs.String()
	}

	bigScripts := make([]string, 8)
	for i := range bigScripts {
		bigScripts[i] = "echo " + strings.Repeat("a", 1024)
	}
	bigInput, err := json.Marshal(bigScripts)
	if err != nil {
		t.Fatal(err)
	}
	smallInput, err := json.Marshal([]string{"echo ok"})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		input     string
		wantCount int
		wantOut   string
	}{
		{"compressible", string(bigInput), 8, strings.Repeat("a", 1024) + "\n"},
		{"identity-small", string(smallInput), 1, "ok\n"},
	} {
		plain, plainDiag := invoke(tc.input, false)
		if plainDiag != "" {
			t.Fatalf("%s plain stderr=%q", tc.name, plainDiag)
		}
		compressed, compressedDiag := invoke(tc.input, false, "--batch-compress")
		if compressedDiag != "" {
			t.Fatalf("%s compressed stderr=%q", tc.name, compressedDiag)
		}
		if compressed != plain {
			t.Fatalf("%s compressed stdout differs from plain output", tc.name)
		}
		var env struct {
			Version        int    `json:"version"`
			TotalCount     int    `json:"total_count"`
			CompletedCount int    `json:"completed_count"`
			Reason         string `json:"reason"`
			Results        []struct {
				Stdout string `json:"stdout"`
			} `json:"results"`
		}
		if err := json.Unmarshal([]byte(compressed), &env); err != nil {
			t.Fatalf("%s invalid envelope: %v\n%s", tc.name, err, compressed)
		}
		if env.Version != 1 || env.TotalCount != tc.wantCount || env.CompletedCount != tc.wantCount ||
			env.Reason != "completed" || len(env.Results) != tc.wantCount {
			t.Fatalf("%s unexpected envelope: %+v", tc.name, env)
		}
		for i := range env.Results {
			if env.Results[i].Stdout != tc.wantOut {
				t.Fatalf("%s result %d stdout=%q want=%q", tc.name, i, env.Results[i].Stdout, tc.wantOut)
			}
		}
	}

	plain, plainDiag := invoke(string(bigInput), false)
	if plainDiag != "" {
		t.Fatalf("plain big stderr=%q", plainDiag)
	}
	nested, nestedDiag := invoke(string(bigInput), true, "--batch-compress")
	if nestedDiag != "" {
		t.Fatalf("nested compressed stderr=%q", nestedDiag)
	}
	if nested != plain {
		t.Fatal("nested --batch-compress output differs from plain envelope")
	}
}

func TestScriptBatchEnvelopeRejectsOptions(t *testing.T) {
	for _, args := range [][]string{
		{"--serve"}, {"-c", "echo hi"}, {"--json"}, {"--json-batch", "-c", "sys os"},
	} {
		code, out, stderr := runCLI(t, append([]string{"--endpoint", tmpEndpoint(t), "--batch", "--batch-envelope"}, args...)...)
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
