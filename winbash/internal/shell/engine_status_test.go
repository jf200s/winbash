package shell

import (
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"winbash/internal/pwsh"
)

func TestEngineSnapshotExcludesDeadEngine(t *testing.T) {
	s := NewSession()
	defer s.Close()
	first, err := s.getOrStartEngine(pwsh.Start)
	if errors.Is(err, exec.ErrNotFound) {
		t.Skipf("pwsh not available: %v", err)
	}
	if err != nil {
		t.Fatalf("start engine: %v", err)
	}
	snap := s.EngineSnapshot()
	if snap.State != EngineRunning || snap.PID != first.Pid() || snap.Err != "" {
		t.Fatalf("running snapshot = %+v", snap)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first engine: %v", err)
	}
	snap = s.EngineSnapshot()
	if snap.State != EngineNotStarted || snap.PID != 0 || strings.Contains(snap.String(), strconv.Itoa(first.Pid())) {
		t.Fatalf("dead engine leaked into snapshot: %+v (%s)", snap, snap)
	}

	next, err := s.psEngine(context.Background())
	if err != nil {
		t.Fatalf("next engine start: %v", err)
	}
	if next == first || next.Dead() {
		t.Fatalf("dead engine was not replaced: first=%p next=%p", first, next)
	}
	snap = s.EngineSnapshot()
	if snap.State != EngineRunning || snap.PID != next.Pid() {
		t.Fatalf("replacement snapshot = %+v", snap)
	}
}
