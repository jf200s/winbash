package winmgmt

import (
	"encoding/json"
	"strings"
	"testing"
)

// 直接喂 pwsh 会返回的 JSON，不写注册表。只断言 Data 是数字不够：
// 先解成 float64 再输出仍然是数字，但超过 2^53 后可能已经改了值。
func TestRecordIntegerPrecision(t *testing.T) {
	for _, n := range []string{
		"10", "9007199254740991", "9007199254740992", "9007199254740993",
		"9223372036854775807", "-9223372036854775808", "18446744073709551615",
	} {
		obj := `{"Name":"n","Type":"QWord","Data":` + n + `}`
		for _, raw := range []string{obj, "[" + obj + "]"} {
			records, err := decodeRecords(raw)
			if err != nil {
				t.Fatalf("decodeRecords(%s): %v", raw, err)
			}
			var out strings.Builder
			if err := renderRecords(records, regValueColumns, false, true, &out); err != nil {
				t.Fatal(err)
			}
			// RawMessage 同时检查十进制原值和数字类型，不能用引号包成字符串。
			var rows []struct{ Data json.RawMessage }
			if err := json.Unmarshal([]byte(out.String()), &rows); err != nil || len(rows) != 1 || string(rows[0].Data) != n {
				t.Errorf("%s → JSON %q, want Data = %s (err=%v)", raw, out.String(), n, err)
			}
			out.Reset()
			if err := renderRecords(records, regValueColumns, false, false, &out); err != nil {
				t.Fatal(err)
			}
			if want := "n\tQWord\t" + n + "\n"; out.String() != want {
				t.Errorf("%s → TSV %q, want %q", raw, out.String(), want)
			}
		}
	}
}

func TestRecordDecimalTSV(t *testing.T) {
	records, err := decodeRecords(`[{"n":1e-06},{"n":1.0},{"n":-2.125}]`)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := renderRecords(records, []string{"n"}, false, false, &out); err != nil {
		t.Fatal(err)
	}
	if want := "0.000001\n1\n-2.125\n"; out.String() != want {
		t.Fatalf("TSV %q, want %q", out.String(), want)
	}
}

func TestRecordSingleDocument(t *testing.T) {
	for _, raw := range []string{"{}{}", "[] null", "{} garbage", "[{}]!", "[1]", "true"} {
		if _, err := decodeRecords(raw); err == nil {
			t.Errorf("decodeRecords(%q) should fail", raw)
		}
	}
	for _, raw := range []string{"", " null ", " []\n"} {
		if rows, err := decodeRecords(raw); err != nil || len(rows) != 0 {
			t.Errorf("decodeRecords(%q) = %v, %v; want no records", raw, rows, err)
		}
	}
}
