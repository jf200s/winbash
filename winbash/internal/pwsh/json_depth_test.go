package pwsh

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestPwshJsonDepthWarnings(t *testing.T) {
	c := startConn(t)
	ctx := context.Background()

	out, err := c.Run(ctx, `[pscustomobject]@{ a = 1; b = [pscustomobject]@{ c = 2 } }`)
	if err != nil {
		t.Fatalf("shallow object failed: %v", err)
	}
	var shallow map[string]any
	if err := json.Unmarshal([]byte(out), &shallow); err != nil || shallow["a"] == nil {
		t.Fatalf("shallow output invalid: %q (%v)", out, err)
	}

	if out, err := c.Run(ctx, `Write-Warning 'user warning'; 42`); err != nil || strings.TrimSpace(out) != "42" {
		t.Fatalf("user warning must not fail: out=%q err=%v", out, err)
	}

	deep := `$x = 1; for ($i = 0; $i -lt 12; $i++) { $x = [pscustomobject]@{ a = $x } }; $x`
	if _, err := c.Run(ctx, deep); err == nil || !strings.Contains(err.Error(), "深度上限") {
		t.Fatalf("deep object error = %v, want depth-limit error", err)
	}

	mixed := `$x = 1; for ($i = 0; $i -lt 12; $i++) { $x = [pscustomobject]@{ a = $x } }; @(1, $x)`
	if _, err := c.Run(ctx, mixed); err == nil || !strings.Contains(err.Error(), "深度上限") {
		t.Fatalf("mixed array error = %v, want depth-limit error", err)
	}

	out, err = c.Run(ctx, `6 * 7`)
	if err != nil || strings.TrimSpace(out) != "42" {
		t.Fatalf("engine unusable after depth error: out=%q err=%v", out, err)
	}
}
