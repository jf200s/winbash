package shell

import (
	"context"
	"strings"
	"testing"
	"time"
)

// 一次直接主机写入仍可能破坏帧；这不能拖垮同一会话后续所有 ② 层命令。
// Write-Host 已经由信息流接管，不能再用它模拟帧失步。
func TestLayerTwoRecoversAfterEngineFailure(t *testing.T) {
	s := NewSession()
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	out, exit, errs := s.Run(ctx, `pwsh -c 'Write-Host ready'`, false)
	if exit != 0 || strings.TrimSpace(out) != "ready" || len(errs) != 0 {
		t.Fatalf("Write-Host: exit=%d out=%q errs=%v", exit, out, errs)
	}

	// 直接主机写入不经过信息流，不能当成普通输出或静默成功。
	_, exit, errs = s.Run(ctx, `pwsh -c '$Host.UI.WriteLine("POLLUTION")'`, false)
	if exit == 0 || !strings.Contains(strings.Join(errs, "\n"), "帧已失步") {
		t.Fatalf("直接主机写入: exit=%d errs=%v", exit, errs)
	}

	out, exit, errs = s.Run(ctx, `pwsh -c 'Write-Output recovered'`, false)
	if exit != 0 || strings.TrimSpace(out) != "recovered" || len(errs) != 0 {
		t.Fatalf("失步后重建失败: exit=%d out=%q errs=%v", exit, out, errs)
	}
}
