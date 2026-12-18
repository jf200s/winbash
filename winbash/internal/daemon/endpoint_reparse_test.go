package daemon

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"winbash/internal/client"
)

func makeJunction(t *testing.T, link, target string) {
	t.Helper()
	cmd := exec.Command("cmd", "/c", "mklink", "/J", link, target)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("无法创建 junction %s -> %s: %v: %s", link, target, err, out)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
}

func TestServeRejectsReparseEndpointWithoutWritingToken(t *testing.T) {
	t.Run("junction", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(target, "marker.txt")
		if err := os.WriteFile(marker, []byte("victim-original"), 0o600); err != nil {
			t.Fatal(err)
		}
		ep := filepath.Join(dir, "wb-junction.port")
		makeJunction(t, ep, target)

		readyCalled := false
		err := ServeWithOptions(ep, time.Minute, DefaultReadTimeout, Options{Ready: func() error {
			readyCalled = true
			return nil
		}})
		if err == nil || !strings.Contains(err.Error(), "reparse") {
			t.Fatalf("junction 端点应被拒绝并点名 reparse, err=%v", err)
		}
		if readyCalled {
			t.Fatal("reparse 端点被拒绝前不应调用 Ready")
		}
		if b, rerr := os.ReadFile(marker); rerr != nil || string(b) != "victim-original" {
			t.Fatalf("替换目标被改动: err=%v content=%q", rerr, b)
		}
		if entries, derr := os.ReadDir(target); derr != nil || len(entries) != 1 {
			t.Fatalf("替换目标目录被写入额外内容: entries=%v err=%v", entries, derr)
		}
		if _, serr := os.Stat(ep + ".lock"); !os.IsNotExist(serr) {
			t.Fatalf("拒绝启动后不应残留启动锁: %v", serr)
		}
	})

	t.Run("file-symlink", func(t *testing.T) {
		dir := t.TempDir()
		victim := filepath.Join(dir, "victim.txt")
		if err := os.WriteFile(victim, []byte("victim-original"), 0o600); err != nil {
			t.Fatal(err)
		}
		ep := filepath.Join(dir, "wb-symlink.port")
		if err := os.Symlink(victim, ep); err != nil {
			t.Skipf("当前账户/开发者模式不能创建文件符号链接: %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(ep) })

		err := Serve(ep, time.Minute, DefaultReadTimeout)
		if err == nil || !strings.Contains(err.Error(), "reparse") {
			t.Fatalf("文件符号链接端点应被拒绝并点名 reparse, err=%v", err)
		}
		if b, rerr := os.ReadFile(victim); rerr != nil || string(b) != "victim-original" {
			t.Fatalf("符号链接目标被改动: err=%v content=%q", rerr, b)
		}
		if _, lerr := os.Lstat(ep); lerr != nil {
			t.Fatalf("失败清理不应删除 reparse 端点本身: %v", lerr)
		}
	})
}

func TestServePinsEndpointPathDuringReadyAndPublish(t *testing.T) {
	dir := t.TempDir()
	ep := filepath.Join(dir, "wb.port")
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("victim-original"), 0o600); err != nil {
		t.Fatal(err)
	}
	readyEntered := make(chan struct{})
	releaseReady := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseReady) }) }
	attackDone := make(chan error, 1)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- ServeWithOptions(ep, time.Minute, DefaultReadTimeout, Options{Ready: func() error {
			close(readyEntered)
			<-releaseReady
			// Ready 回调执行时发布句柄仍持有端点，路径不能被删除/改名/写入/替换。
			if err := os.Remove(ep); err == nil {
				attackDone <- errors.New("os.Remove 在发布窗口内居然成功")
				return nil
			}
			if err := os.Rename(ep, ep+".moved"); err == nil {
				attackDone <- errors.New("os.Rename 在发布窗口内居然成功")
				return nil
			}
			if err := os.WriteFile(ep, []byte("attacker\n"), 0o600); err == nil {
				attackDone <- errors.New("os.WriteFile 在发布窗口内居然成功")
				return nil
			}
			if err := os.Symlink(victim, ep); err == nil {
				attackDone <- errors.New("os.Symlink 在发布窗口内居然覆盖了端点")
				return nil
			}
			attackDone <- nil
			return nil
		}})
	}()
	t.Cleanup(func() {
		release()
		_ = client.Stop(ep)
	})

	select {
	case <-readyEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve 没有进入 Ready 回调")
	}
	// 句柄共享模式允许读：Ready 阶段仍能读到空文件。
	if b, err := os.ReadFile(ep); err != nil || len(b) != 0 {
		t.Fatalf("Ready 阶段应能读到空端点文件: err=%v content=%q", err, b)
	}
	release()
	select {
	case err := <-attackDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Ready 中的替换尝试未返回")
	}

	waitForEndpoint(t, ep, 10*time.Second)
	raw, err := os.ReadFile(ep)
	if err != nil {
		t.Fatalf("发布后读取端点失败: %v", err)
	}
	if strings.Contains(string(raw), "attacker") || len(strings.Split(strings.TrimSpace(string(raw)), "\n")) < 2 {
		t.Fatalf("发布内容异常: %q", raw)
	}
	if b, rerr := os.ReadFile(victim); rerr != nil || string(b) != "victim-original" {
		t.Fatalf("替换目标被改动: err=%v content=%q", rerr, b)
	}
	if _, serr := os.Stat(ep + ".moved"); !os.IsNotExist(serr) {
		t.Fatalf("不应出现被改名的端点: %v", serr)
	}
	resp, rerr := client.RunTimeout(ep, "echo PINNED-OK", dir, false, 5*time.Second, time.Minute)
	if rerr != nil || resp.Exit != 0 || !strings.Contains(string(resp.Out), "PINNED-OK") {
		t.Fatalf("发布后 daemon 未正常服务: resp=%+v err=%v", resp, rerr)
	}
	if err := client.Stop(ep); err != nil {
		t.Fatalf("停止 daemon 失败: %v", err)
	}
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve 返回错误: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("停止后 Serve 未返回")
	}
}

func TestServeReadyFailureCleansOwnEndpointAndLeavesReplacement(t *testing.T) {
	dir := t.TempDir()
	ep := filepath.Join(dir, "wb.port")
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("victim-original"), 0o600); err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected ready failure")
	err := ServeWithOptions(ep, time.Minute, DefaultReadTimeout, Options{Ready: func() error {
		if err := os.Remove(ep); err == nil {
			t.Error("Ready 窗口内不应能删除被句柄锁定的端点")
		}
		return injected
	}})
	if !errors.Is(err, injected) {
		t.Fatalf("应保留 Ready 失败原因, got %v", err)
	}
	if _, serr := os.Stat(ep); !os.IsNotExist(serr) {
		t.Fatalf("Ready 失败后应删除本实例端口文件: %v", serr)
	}
	if _, serr := os.Stat(ep + ".lock"); !os.IsNotExist(serr) {
		t.Fatalf("Ready 失败后不应残留启动锁: %v", serr)
	}
	if b, rerr := os.ReadFile(victim); rerr != nil || string(b) != "victim-original" {
		t.Fatalf("清理误伤替换目标: err=%v content=%q", rerr, b)
	}
}

func TestEndpointRemoveRefusesReplacedPath(t *testing.T) {
	dir := t.TempDir()
	ep := filepath.Join(dir, "own.port")
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openEndpointFile(ep)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = f.close()
		_ = os.Remove(ep)
		_ = os.Remove(victim)
	})
	// 模拟清理路径被替换成另一个文件：身份不符必须拒绝删除。
	f.path = victim
	if err := f.remove(); err == nil || !strings.Contains(err.Error(), "拒绝删除") {
		t.Fatalf("路径已指向另一文件时应拒绝清理, got %v", err)
	}
	if b, rerr := os.ReadFile(victim); rerr != nil || string(b) != "keep" {
		t.Fatalf("替换目标被误删/改动: err=%v content=%q", rerr, b)
	}
	if _, serr := os.Stat(ep); serr != nil {
		t.Fatalf("真正属于本实例的文件不应因身份不符被删: %v", serr)
	}
}

func TestRemoveUnpublishedEndpointHandlesEmptyAndReparse(t *testing.T) {
	dir := t.TempDir()
	ep := filepath.Join(dir, "empty.port")
	if err := os.WriteFile(ep, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeUnpublishedEndpoint(ep); err != nil {
		t.Fatalf("空端口文件应被清理: %v", err)
	}
	if _, err := os.Stat(ep); !os.IsNotExist(err) {
		t.Fatalf("空端口文件应已删除: %v", err)
	}

	target := filepath.Join(dir, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(target, "marker.txt")
	if err := os.WriteFile(marker, []byte("victim-original"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "junction.port")
	makeJunction(t, link, target)
	if err := removeUnpublishedEndpoint(link); err == nil || !strings.Contains(err.Error(), "reparse") {
		t.Fatalf("reparse 端点应拒绝清理, got %v", err)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "victim-original" {
		t.Fatalf("reparse 清理误伤目标: err=%v content=%q", err, b)
	}
}
