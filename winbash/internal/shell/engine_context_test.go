package shell

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"winbash/internal/pwsh"
)

func TestEngineStartWrappedCancellationNotCached(t *testing.T) {
	s := NewSession()
	defer s.Close()
	calls := 0
	_, err := s.getOrStartEngine(func() (*pwsh.Conn, error) {
		calls++
		return nil, fmt.Errorf("pwsh: 握手失败: %w", context.DeadlineExceeded)
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wrapped cancellation error = %v", err)
	}
	if calls != 1 || s.engineErr != nil {
		t.Fatalf("wrapped cancellation was cached: calls=%d engineErr=%v", calls, s.engineErr)
	}

	_, err = s.getOrStartEngine(func() (*pwsh.Conn, error) {
		calls++
		return nil, errors.New("boom")
	})
	if err == nil || calls != 2 {
		t.Fatalf("retry did not rerun start: calls=%d err=%v", calls, err)
	}
	if s.engineErr == nil {
		t.Fatal("non-cancellation startup failure should still be cached")
	}
}

func TestPsEngineUsesRequestContextForColdStart(t *testing.T) {
	s := NewSession()
	defer s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if conn, err := s.psEngine(ctx); conn != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("psEngine(canceled) = (%v, %v), want context.Canceled", conn, err)
	}
	if s.engineErr != nil {
		t.Fatalf("request cancellation poisoned engine cache: %v", s.engineErr)
	}

	deadlineCtx, cancelDeadline := context.WithTimeout(context.Background(), -1)
	defer cancelDeadline()
	if conn, err := s.psEngine(deadlineCtx); conn != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("psEngine(expired) = (%v, %v), want context.DeadlineExceeded", conn, err)
	}
	if s.engineErr != nil {
		t.Fatalf("deadline cancellation poisoned engine cache: %v", s.engineErr)
	}
}
