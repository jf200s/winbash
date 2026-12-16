package pwsh

import (
	"context"
	"testing"
	"time"
)

// 一条真实连接上先混合两种输出，再读回变量；重启一份新引擎不能蒙混过关。
func TestWriteHostKeepsFramesAndState(t *testing.T) {
	c := startConn(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, tc := range []struct{ script, want string }{
		{"$wbHostMarker = 41; Write-Host '你好' -ForegroundColor Green", `"你好"`},
		{"Write-Output ($wbHostMarker + 1)", "42"},
		{"Write-Output 3; Write-Host a,b -Separator ':'; [ordered]@{Id=7}", `[3,"a:b",{"Id":7}]`},
		{"Write-Host hidden 6>$null; Write-Host quiet -InformationAction Ignore; Write-Output shown", `"shown"`},
		{"Write-Information debug; Write-Output 7", "7"},
		{"Write-Host -NoNewline X; Write-Host Y", `["X","Y"]`},
		{"Write-Output -NoEnumerate @([ordered]@{Id=1})", `[{"Id":1}]`},
	} {
		got, err := c.Run(ctx, tc.script)
		if err != nil || got != tc.want {
			t.Fatalf("%s: got %q, err=%v; want %q", tc.script, got, err, tc.want)
		}
	}
	if _, err := c.Run(ctx, "Write-Host before; throw 'expected'"); err == nil || c.Dead() {
		t.Fatalf("错误应当照常上报而不损坏会话: err=%v dead=%v", err, c.Dead())
	}
}
