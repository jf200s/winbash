package daemon

import (
	"fmt"
	"time"
)

// forgetSession 只摘下一个空闲的具名会话。摘表、禁止新投递、转移清理责任
// 在同一把锁里完成;即使有人已经从 pickSession 取到旧指针,submit 也会拒绝。
func (d *daemon) forgetSession(name string) error {
	if name == "" {
		return fmt.Errorf("不能释放默认会话")
	}

	d.mu.Lock()
	select {
	case <-d.done:
		d.mu.Unlock()
		return fmt.Errorf("daemon 正在退出")
	default:
	}
	if d.stopping {
		d.mu.Unlock()
		return fmt.Errorf("daemon 正在退出")
	}
	e := d.sessions[name]
	if e == nil {
		d.mu.Unlock()
		return fmt.Errorf("会话 %q 不存在,请用 --status 查看", name)
	}
	if e.inFlight != 0 {
		d.mu.Unlock()
		return fmt.Errorf("会话 %q 仍有运行或排队的请求,请在空闲后再释放", name)
	}
	d.retiring.Add(1)
	defer d.retiring.Done()
	delete(d.sessions, name)
	e.stopped = true
	close(e.retire)
	d.lastUsed = time.Now()
	d.mu.Unlock()

	// worker 退出以后才关 Session。不持有全局锁等待 pwsh 退出,其他会话照常使用。
	<-e.workerDone
	if err := e.sess.Close(); err != nil {
		return fmt.Errorf("会话 %q 已移除,但释放资源时出错: %w", name, err)
	}
	return nil
}
