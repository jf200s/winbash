package client

import (
	"fmt"
	"strings"

	"winbash/internal/ipc"
)

// ForgetSession 只释放显式指定的空闲具名会话。和 Stop 一样,管理操作不能拉起 daemon。
func ForgetSession(endpoint, name string) error {
	if name == "" {
		return fmt.Errorf("client: 不能释放默认会话")
	}
	if err := ipc.ValidateSessionName(name); err != nil {
		return fmt.Errorf("client: %w", err)
	}
	if inSession() {
		return fmt.Errorf("client: 请在 winbash 会话外执行 --forget-session")
	}
	resp, err := oneShot(endpoint, ipc.Request{Op: "forget-session", Session: name}, true, manageTimeout, 0)
	if err != nil {
		if isTimeout(err) {
			return fmt.Errorf("client: --forget-session 超时,请先用 --status 确认会话状态: %w", err)
		}
		return err
	}
	if !resp.OK {
		return fmt.Errorf("client: --forget-session 失败: %s", strings.Join(resp.Errors, "; "))
	}
	// 更早的 daemon 可能把未知 op 当作空脚本;不能把空响应误报为释放成功。
	if string(resp.Out) != name {
		return fmt.Errorf("client: 未收到释放会话 %q 的确认,请核对 daemon 版本与 --status", name)
	}
	return nil
}
