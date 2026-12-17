package client

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestServeLockRespectsLauncherAndLiveEndpoint(t *testing.T) {
	ep := filepath.Join(t.TempDir(), "manual.port")
	t.Setenv(startLockParentEnv, "")
	unlock, err := LockForServe(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// 在首个 --serve 持锁但尚未发布时进入，等锁的第一轮发布。
	// 第二个启动者必须拒绝，不能动别人的锁或端口文件。
	original := pollSleep
	defer func() { pollSleep = original }()
	pollSleep = func(time.Duration) {
		writePortFile(t, ep, ln.Addr().String(), "original")
		pollSleep = func(time.Duration) { t.Fatal("已有新端点，仍在等锁") }
	}
	if other, err := LockForServe(ep); err == nil || other != nil {
		t.Fatal("等锁期间出现了其它 daemon，仍允许覆盖端点")
	}
	if _, err := os.Stat(startLockPath(ep)); err != nil {
		t.Fatal("竞争者移除了持有者的锁:", err)
	}
	unlock()
	if other, err := LockForServe(ep); err == nil || other != nil {
		t.Fatal("锁释放后仍不应覆盖存活的 daemon")
	}
	if info, err := readEndpoint(ep); err != nil || info.addr != ln.Addr().String() || info.token != "original" {
		t.Fatal("竞争者改了原端点")
	}
}

func TestServeBorrowsOnlyTheParentLock(t *testing.T) {
	ep := filepath.Join(t.TempDir(), "launch.port")
	parent := os.Getppid()
	if parent <= 0 {
		t.Fatal("无法读取实际父进程")
	}
	t.Setenv(startLockParentEnv, strconv.Itoa(parent))
	lock := startLockPath(ep)
	owner := fmt.Sprintf("%d\n123\n", parent)
	if err := os.WriteFile(lock, []byte(owner), 0o600); err != nil {
		t.Fatal(err)
	}
	original := pollSleep
	defer func() { pollSleep = original }()
	pollSleep = func(time.Duration) { t.Fatal("自动拉起的子进程等待父进程放锁，形成自锁") }
	release, err := LockForServe(ep)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if b, err := os.ReadFile(lock); err != nil || string(b) != owner {
		t.Fatal("子进程不应释放或改写父进程的启动锁")
	}
	if _, ok := os.LookupEnv(startLockParentEnv); ok {
		t.Fatal("内部标记不应泄漏给会话")
	}

	t.Setenv(startLockParentEnv, strconv.Itoa(os.Getpid()))
	pollSleep = func(time.Duration) {
		if err := os.Remove(lock); err != nil {
			t.Fatal(err)
		}
	}
	release, err = LockForServe(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	b, err := os.ReadFile(lock)
	if err != nil || !strings.HasPrefix(string(b), strconv.Itoa(os.Getpid())+"\n") {
		t.Fatal("非父进程标记不应借用启动锁")
	}
}

func TestAcquireStartLockWithStaleLockAndKnownDeadEndpoint(t *testing.T) {
	ep := filepath.Join(t.TempDir(), "stale.port")
	dead := "127.0.0.1:62615"
	writePortFile(t, ep, dead, "old")
	lock := startLockPath(ep)
	if err := os.WriteFile(lock, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-staleLockBudget - time.Minute)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	release, up, err := acquireStartLockExcept(ep, dead)
	if err != nil || up || release == nil {
		t.Fatalf("残留的死地址不应阻止接管陈锁: alreadyUp=%v err=%v", up, err)
	}
	release()
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatal("陈锁接管后释放失败:", err)
	}
}
