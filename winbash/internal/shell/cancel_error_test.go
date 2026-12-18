package shell

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestExternalCommandTimeoutReportsContext(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("ping not available")
	}
	s := NewSession()
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	_, exit, errsOut := s.Run(ctx, `ping -n 10 127.0.0.1`, false)
	if exit == 0 {
		t.Fatal("timed-out external command unexpectedly succeeded")
	}
	joined := strings.Join(errsOut, "\n")
	if !strings.Contains(joined, context.DeadlineExceeded.Error()) {
		t.Fatalf("timeout is indistinguishable from command exit 1: exit=%d errs=%q", exit, joined)
	}
}
