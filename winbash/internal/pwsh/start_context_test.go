package pwsh

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestStartContextRejectsAlreadyExpiredContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if conn, err := StartContext(ctx); conn != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("StartContext(canceled) = (%v, %v), want context.Canceled", conn, err)
	}
	deadlineCtx, cancelDeadline := context.WithTimeout(context.Background(), -time.Millisecond)
	defer cancelDeadline()
	if conn, err := StartContext(deadlineCtx); conn != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StartContext(expired) = (%v, %v), want context.DeadlineExceeded", conn, err)
	}
}

func TestStartContextHonorsDeadlineAndNextStartSucceeds(t *testing.T) {
	pwshPath := findPwsh()
	if _, err := os.Stat(pwshPath); err != nil {
		t.Skipf("pwsh not available at %q: %v", pwshPath, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	conn, err := StartContext(ctx)
	if err == nil {
		_ = conn.Close()
		t.Skip("pwsh handshake completed within 50ms; cannot exercise slow handshake on this host")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StartContext deadline error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("cancelled handshake took %v; deadline was not honored", elapsed)
	}

	next, err := Start()
	if err != nil {
		t.Fatalf("next Start after cancelled handshake failed: %v", err)
	}
	_ = next.Close()
}
