package daemon

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"winbash/internal/ipc"
)

func strictRawCall(addr, token string, req ipc.Request) (ipc.Response, error) {
	req.Token = token
	req.Proto = ipc.ProtoVersion
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return ipc.Response{}, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(8 * time.Second))
	body, err := ipc.Encode(req)
	if err != nil {
		return ipc.Response{}, err
	}
	if err := ipc.WriteMessage(c, body); err != nil {
		return ipc.Response{}, err
	}
	raw, err := ipc.ReadMessage(c)
	if err != nil {
		return ipc.Response{}, err
	}
	return ipc.DecodeResponse(raw)
}

func shellWriteScript(path string) string {
	return fmt.Sprintf("echo side > \"%s\"", filepath.ToSlash(path))
}

func TestStrictCwdRejectsInvalidBeforeExecution(t *testing.T) {
	ep := startDaemon(t, DefaultReadTimeout)
	addr, token := readEndpointFile(t, ep)
	marker := filepath.Join(t.TempDir(), "must-not-exist")
	script := shellWriteScript(marker)
	for _, cwd := range []string{"", "relative-dir"} {
		resp, err := strictRawCall(addr, token, ipc.Request{Script: script, Cwd: cwd, StrictCwd: true})
		if err != nil {
			t.Fatalf("cwd=%q request: %v", cwd, err)
		}
		msg := strings.Join(resp.Errors, "\n")
		if resp.OK || resp.Exit != 1 || !strings.Contains(msg, "--strict-cwd") || !strings.Contains(msg, "脚本未执行") {
			t.Fatalf("cwd=%q response = %+v", cwd, resp)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("cwd=%q executed script despite strict failure", cwd)
		}
	}
}

func TestStrictCwdQueuedDirectoryDisappearsDoesNotExecute(t *testing.T) {
	ep := startDaemon(t, DefaultReadTimeout)
	addr, token := readEndpointFile(t, ep)
	oldDir := t.TempDir()
	queued := filepath.Join(t.TempDir(), "queued")
	if err := os.Mkdir(queued, 0o755); err != nil {
		t.Fatal(err)
	}
	const session = "strict-queued"
	resp, err := strictRawCall(addr, token, ipc.Request{Script: "true", Cwd: oldDir, Session: session})
	if err != nil || !resp.OK {
		t.Fatalf("setup session dir: resp=%+v err=%v", resp, err)
	}

	blockMarker := filepath.Join(oldDir, "block.marker")
	blockScript := "echo started > block.marker; sleep 1"
	type result struct {
		resp ipc.Response
		err  error
	}
	blockDone := make(chan result, 1)
	go func() {
		resp, err := strictRawCall(addr, token, ipc.Request{Script: blockScript, Cwd: oldDir, Session: session})
		blockDone <- result{resp, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(blockMarker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("blocker did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := os.RemoveAll(queued); err != nil {
		t.Fatal(err)
	}
	resp, err = strictRawCall(addr, token, ipc.Request{
		Script: "echo SIDE > side.marker", Cwd: queued, Session: session, StrictCwd: true,
	})
	if err != nil {
		t.Fatalf("strict request: %v", err)
	}
	msg := strings.Join(resp.Errors, "\n")
	if resp.OK || resp.Exit != 1 || !strings.Contains(msg, "--strict-cwd") || !strings.Contains(msg, "脚本未执行") {
		t.Fatalf("strict response = %+v", resp)
	}
	if _, err := os.Stat(filepath.Join(oldDir, "side.marker")); err == nil {
		t.Fatal("script ran in previous directory after strict cwd failure")
	}
	br := <-blockDone
	if br.err != nil || !br.resp.OK {
		t.Fatalf("blocker failed: resp=%+v err=%v", br.resp, br.err)
	}
}

func TestStrictCwdAcceptsAliasesAndLegacyFallbackStillRuns(t *testing.T) {
	ep := startDaemon(t, DefaultReadTimeout)
	addr, token := readEndpointFile(t, ep)

	longDir := filepath.Join(t.TempDir(), "strict-long-directory-name")
	if err := os.Mkdir(longDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if short, ok := shortPath(longDir); ok && !strings.EqualFold(short, longDir) {
		resp, err := strictRawCall(addr, token, ipc.Request{
			Script: "echo ok > alias.marker", Cwd: short, StrictCwd: true, Session: "strict-short",
		})
		if err != nil || !resp.OK || resp.Exit != 0 {
			t.Fatalf("short alias rejected: resp=%+v err=%v", resp, err)
		}
		if _, err := os.Stat(filepath.Join(longDir, "alias.marker")); err != nil {
			t.Fatalf("short alias ran elsewhere: %v", err)
		}
	}

	caseDir := filepath.Join(t.TempDir(), "CaseDir")
	if err := os.Mkdir(caseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resp, err := strictRawCall(addr, token, ipc.Request{
		Script: "echo ok > case.marker", Cwd: strings.ToLower(caseDir), StrictCwd: true, Session: "strict-case",
	})
	if err != nil || !resp.OK {
		t.Fatalf("case alias rejected: resp=%+v err=%v", resp, err)
	}
	if _, err := os.Stat(filepath.Join(caseDir, "case.marker")); err != nil {
		t.Fatalf("case alias ran elsewhere: %v", err)
	}

	oldDir := t.TempDir()
	missing := filepath.Join(t.TempDir(), "gone")
	resp, err = strictRawCall(addr, token, ipc.Request{Script: "true", Cwd: oldDir, Session: "strict-legacy"})
	if err != nil || !resp.OK {
		t.Fatalf("setup legacy session: resp=%+v err=%v", resp, err)
	}
	resp, err = strictRawCall(addr, token, ipc.Request{
		Script: "echo legacy > legacy.marker", Cwd: missing, Session: "strict-legacy",
	})
	if err != nil || !resp.OK || resp.Exit != 0 || !strings.Contains(strings.Join(resp.Errors, "\n"), "无法切换") {
		t.Fatalf("legacy fallback changed: resp=%+v err=%v", resp, err)
	}
	if _, err := os.Stat(filepath.Join(oldDir, "legacy.marker")); err != nil {
		t.Fatalf("legacy fallback did not run in previous dir: %v", err)
	}
}

func shortPath(long string) (string, bool) {
	p, err := syscall.UTF16PtrFromString(long)
	if err != nil {
		return "", false
	}
	var buf [32768]uint16
	n, err := syscall.GetShortPathName(p, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) >= len(buf) {
		return "", false
	}
	return syscall.UTF16ToString(buf[:n]), true
}

func TestSameDirUsesIdentityForCaseAndAliases(t *testing.T) {
	base := t.TempDir()
	if !sameDir(base, strings.ToLower(base)) {
		t.Fatalf("sameDir failed for case alias %q vs %q", base, strings.ToLower(base))
	}
	if short, ok := shortPath(base); ok && !sameDir(base, short) {
		t.Fatalf("sameDir failed for short alias %q vs %q", base, short)
	}
	parent := t.TempDir()
	upper := filepath.Join(parent, "CaseOnly")
	lower := filepath.Join(parent, "caseonly")
	if err := os.Mkdir(upper, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lower, 0o755); err == nil {
		// Case-sensitive directory: the two names are distinct directories.
		if sameDir(upper, lower) {
			t.Fatalf("distinct case-sensitive directories collapsed: %q %q", upper, lower)
		}
	}
}
