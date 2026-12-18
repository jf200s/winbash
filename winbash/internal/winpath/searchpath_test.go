package winpath

import "testing"

func TestSplitPreservesQuotedSemicolon(t *testing.T) {
	got := Split(`"C:\Tools;Dev";C:\Windows`)
	want := []string{`C:\Tools;Dev`, `C:\Windows`}
	assertEntries(t, got, want)
}

func TestSplitPreservesEmptyEntries(t *testing.T) {
	got := Split(`C:\A;;C:\B;`)
	want := []string{`C:\A`, ``, `C:\B`, ``}
	assertEntries(t, got, want)
}

func TestSplitStripsQuotesAroundRegularEntries(t *testing.T) {
	got := Split(`"C:\Program Files\Git";"C:\Tools;Dev"\bin;`)
	want := []string{`C:\Program Files\Git`, `C:\Tools;Dev\bin`, ``}
	assertEntries(t, got, want)
}

func assertEntries(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("Split returned %d entries %q, want %d %q", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entry %d = %q, want %q (all=%q)", i, got[i], want[i], got)
		}
	}
}
