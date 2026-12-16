package winmgmt

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"winbash/internal/errs"
)

// --json 是整次调用的选项。即使外层已经启用 JSON,也不能静默吞掉
// 子命令中同名的参数。传 nil 保证用法错在调用 PowerShell 之前返回。
func TestRejectCommandLevelJSON(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"sys", []string{"mem", "--json"}},
		{"ps", []string{"--json"}},
		{"svc", []string{"list", "--json"}},
		{"reg", []string{"get", `HKCU\Software`, "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, jsonOut := range []bool{false, true} {
				var out, errw bytes.Buffer
				code := Registry[tc.name](context.Background(), nil, tc.args, jsonOut, &out, &errw)
				if code != errs.ExitUsage || out.Len() != 0 || !strings.Contains(errw.String(), "--json") {
					t.Errorf("jsonOut=%t: code=%d stdout=%q stderr=%q; want usage error naming --json and empty stdout", jsonOut, code, out.String(), errw.String())
				}
			}
		})
	}
}
