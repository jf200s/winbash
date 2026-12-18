package daemon

import (
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"winbash/internal/client"
)

func TestServeReadyFailureLeavesNoPublishedEndpoint(t *testing.T) {
	ep := uniqueEndpoint(t)
	injected := errors.New("injected ready failure")
	var seen []byte
	var readErr error

	err := ServeWithOptions(ep, time.Minute, DefaultReadTimeout, Options{Ready: func() error {
		seen, readErr = os.ReadFile(ep)
		return injected
	}})
	if !errors.Is(err, injected) || !strings.Contains(err.Error(), "启动就绪") {
		t.Fatalf("Ready 失败应带明确诊断并保留原因, got %v", err)
	}
	if readErr != nil {
		t.Fatalf("Ready 回调时端口文件应已建好但为空, 读取失败: %v", readErr)
	}
	if len(strings.TrimSpace(string(seen))) != 0 {
		t.Fatalf("Ready 失败前不应发布地址/token, 文件内容=%q", seen)
	}
	if _, statErr := os.Stat(ep); !os.IsNotExist(statErr) {
		t.Fatalf("Ready 失败后不应残留端口文件, stat err=%v", statErr)
	}
	if _, statErr := os.Stat(ep + ".lock"); !os.IsNotExist(statErr) {
		t.Fatalf("Ready 失败后启动锁应已释放, stat err=%v", statErr)
	}
}

func TestServeWaitsForReadyBeforePublishingEndpoint(t *testing.T) {
	ep := uniqueEndpoint(t)
	readyEntered := make(chan struct{})
	releaseReady := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseReady) }) }

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- ServeWithOptions(ep, time.Minute, DefaultReadTimeout, Options{Ready: func() error {
			close(readyEntered)
			<-releaseReady
			return nil
		}})
	}()
	defer func() {
		release()
		_ = client.Stop(ep)
		select {
		case <-serveDone:
		case <-time.After(5 * time.Second):
		}
	}()

	select {
	case <-readyEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve 没有调用 Ready 回调")
	}

	b, err := os.ReadFile(ep)
	if err != nil {
		t.Fatalf("Ready 期间端口文件应是空文件而不是不存在: %v", err)
	}
	if strings.TrimSpace(string(b)) != "" {
		t.Fatalf("Ready 返回前就发布了端口内容: %q", b)
	}
	if _, err := client.Status(ep); err == nil {
		t.Fatal("Ready 返回前 --status 不应成功")
	}

	type runResult struct {
		out  string
		exit int
		err  error
	}
	runCh := make(chan runResult, 1)
	go func() {
		resp, rerr := client.RunTimeout(ep, "echo READY-OK", t.TempDir(), false, 5*time.Second, time.Minute)
		runCh <- runResult{out: string(resp.Out), exit: resp.Exit, err: rerr}
	}()
	select {
	case r := <-runCh:
		t.Fatalf("Ready 完成前 client 不应得到结果: %+v", r)
	case <-time.After(200 * time.Millisecond):
	}

	release()
	select {
	case r := <-runCh:
		if r.err != nil || r.exit != 0 || !strings.Contains(r.out, "READY-OK") {
			t.Fatalf("Ready 完成后 client 应正常拿到结果: out=%q exit=%d err=%v", r.out, r.exit, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Ready 完成后 client 仍未返回")
	}

	// 发布格式统一为地址行 + token 行。
	raw, err := os.ReadFile(ep)
	if err != nil {
		t.Fatalf("发布后读取端口文件: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[0]) == "" || strings.TrimSpace(lines[1]) == "" {
		t.Fatalf("发布后的端口文件格式异常: %q", raw)
	}
}

func TestRemoveIfOwnedInstanceRequiresSameGeneration(t *testing.T) {
	ep := uniqueEndpoint(t)
	const addr = "127.0.0.1:60001"
	if err := os.WriteFile(ep, []byte(addr+"\ntok-new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	removeIfOwnedInstance(ep, addr, "tok-old")
	b, err := os.ReadFile(ep)
	if err != nil || string(b) != addr+"\ntok-new\n" {
		t.Fatalf("旧 token 清理了新一代端点: err=%v content=%q", err, b)
	}
	removeIfOwnedInstance(ep, addr, "tok-new")
	if _, err := os.Stat(ep); !os.IsNotExist(err) {
		t.Fatalf("同代 token 应删掉自己的端点, stat err=%v", err)
	}
}

func TestRemoveUnpublishedEndpointRefusesNonEmpty(t *testing.T) {
	ep := uniqueEndpoint(t)
	if err := os.WriteFile(ep, []byte("127.0.0.1:60001\nother-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeUnpublishedEndpoint(ep); err == nil {
		t.Fatal("非空端口文件不应被未发布清理删除")
	}
	if b, err := os.ReadFile(ep); err != nil || !strings.Contains(string(b), "other-token") {
		t.Fatalf("非空端口文件被改动了: err=%v content=%q", err, b)
	}
}
