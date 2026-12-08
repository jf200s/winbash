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
// 这里用**合成对象**驱动**生产的** svcProjection / svcRunningFilter，而不是依赖本机上
// 恰好存在那个服务：换台机器这些测试也必须成立。也不复制脚本字符串——那会与生产实现
// 漂移，改坏了测试照样绿。
func TestSvcProjectionSurvivesNullEnumValues(t *testing.T) {
	conn := startTestPwsh(t)

	// 第二个对象是**正向对照**。没有它，把 else 分支也改成 'Unknown'（或反转 $null 判断）
	// 会让全部测试照样绿，而生产上会把每个服务的 StartType 都印成 Unknown——
	// 兜底把真值吃掉了也没人发现（独立评审的变异实测坐实了这个缺口）。
	script := "@([pscustomobject]@{Name='NullSvc';Status=$null;StartType=$null}, " +
		"[pscustomobject]@{Name='RealSvc';Status='Running';StartType='Manual'})" + svcProjection
	records, err := runRecords(context.Background(), conn, script)
	if err != nil {
		t.Fatalf("null 枚举值让投影整体失败: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("want 2 records, got %d: %#v", len(records), records)
	}

	if got := records[0]["Name"]; got != "NullSvc" {
		t.Fatalf("records[0].Name = %#v, want NullSvc（顺序变了，下面的断言不可信）", got)
	}
	if got := records[0]["StartType"]; got != "Unknown" {
		t.Fatalf("null StartType = %#v, want %q", got, "Unknown")
	}
	if got := records[0]["Status"]; got != "Unknown" {
		t.Fatalf("null Status = %#v, want %q", got, "Unknown")
	}

	// 正向对照：非 null 的值必须原样透出。
	if got := records[1]["StartType"]; got != "Manual" {
		t.Fatalf("非 null StartType = %#v, want %q（兜底把真值吃掉了）", got, "Manual")
	}
	if got := records[1]["Status"]; got != "Running" {
		t.Fatalf("非 null Status = %#v, want %q（兜底把真值吃掉了）", got, "Running")
	}
}

// `--running` / `--stopped` 的过滤同样对 Status 调 .ToString()，null 时是同一形状的崩溃。
// 投影修了、过滤不修，就只是把洞挪了个位置。
//
// 这条同时钉住一个语义边界：null Status 渲染成 `Unknown` 后**既不等于 Running 也不等于
// Stopped**，所以这类服务出现在无过滤的 `svc list` 里、但两个过滤桶里都不出现。
// 未知不等于运行/停止——这是有意选的，不是漏网。
func TestSvcStatusFilterSurvivesNullStatus(t *testing.T) {
	conn := startTestPwsh(t)

	script := "@([pscustomobject]@{Name='NullSvc';Status=$null;StartType=$null}, " +
		"[pscustomobject]@{Name='RealSvc';Status='Running';StartType='Manual'})" + svcRunningFilter
	records, err := runRecords(context.Background(), conn, script)
	if err != nil {
		t.Fatalf("null Status 让过滤整体失败: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("want 1 record（只有 Running 那个）, got %d: %#v", len(records), records)
	}
	if got := records[0]["Name"]; got != "RealSvc" {
		t.Fatalf("过滤结果 = %#v, want RealSvc（null Status 不该落进 --running 桶）", got)
	}
}
