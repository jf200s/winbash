package winmgmt

import (
	"context"
	"testing"
)

// Get-Service 在少数服务上会给 **null 枚举值**（本机实测：287 个服务里 McmSvc 的
// StartType 为 null）。投影里直接 `.ToString()` 会让整条命令抛
// 「不能对值为 Null 的表达式调用方法」并整体失败 —— stdout 一个字节都没有、退出码 1，
// 调用方无从分辨「没有服务」与「查询崩了」。
//
// 这里用**合成对象**驱动**生产的** svcProjection，而不是依赖本机上恰好存在那个服务：
// 换台机器这条测试也必须成立。也不复制投影字符串——那会与生产实现漂移，改坏了测试照样绿。
func TestSvcProjectionSurvivesNullEnumValues(t *testing.T) {
	conn := startTestPwsh(t)

	script := "@([pscustomobject]@{Name='NullSvc';Status=$null;StartType=$null})" + svcProjection
	records, err := runRecords(context.Background(), conn, script)
	if err != nil {
		t.Fatalf("null 枚举值让投影整体失败: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("want 1 record, got %d: %#v", len(records), records)
	}
	if got := records[0]["StartType"]; got != "Unknown" {
		t.Fatalf("StartType = %#v, want %q", got, "Unknown")
	}
	if got := records[0]["Status"]; got != "Unknown" {
		t.Fatalf("Status = %#v, want %q", got, "Unknown")
	}
}

// `--running` / `--stopped` 的过滤同样对 Status 调 .ToString()，null 时是同一形状的崩溃。
// 投影修了、过滤不修，就只是把洞挪了个位置。
func TestSvcStatusFilterSurvivesNullStatus(t *testing.T) {
	conn := startTestPwsh(t)

	script := "@([pscustomobject]@{Name='NullSvc';Status=$null;StartType=$null})" +
		" | Where-Object { " + svcStatusExpr + " -eq 'Running' }"
	if _, err := runRecords(context.Background(), conn, script); err != nil {
		t.Fatalf("null Status 让过滤整体失败: %v", err)
	}
}
