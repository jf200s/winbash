package daemon

import (
	"encoding/json"
	"net"
	"os"
	"testing"

	"winbash/internal/client"
)

func TestStatusJSONUsesStructuredSnapshot(t *testing.T) {
	d := newTestDaemon()
	defer d.stopStop()
	probe, peer := net.Pipe()
	defer probe.Close()
	defer peer.Close()

	e := newTestEntry(t, "default", nil)
	// A path containing '=' is valid and used to expose accidental parsing of
	// statusText's key=value compatibility format.
	e.busy = true
	e.snapDir = "/tmp/status=structured"
	d.sessions[""] = e
	d.running = 3

	raw, err := d.statusJSON(probe)
	if err != nil {
		t.Fatal(err)
	}
	var got statusJSONReport
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("status-json must be valid JSON: %v; raw=%s", err, raw)
	}
	if got.Schema != 1 || got.Protocol == 0 {
		t.Fatalf("unexpected contract header: %+v", got)
	}
	if got.PID != os.Getpid() {
		t.Fatalf("pid=%d, want %d", got.PID, os.Getpid())
	}
	if got.Cwd != e.snapDir {
		t.Fatalf("cwd=%q, want structured snapshot %q", got.Cwd, e.snapDir)
	}
	if got.Sessions != 1 || got.Running != 3 {
		t.Fatalf("session counters not sourced from daemon state: %+v", got)
	}
	if len(got.Dependencies) != 2 || got.NativeValidation["acceptance"] == "" {
		t.Fatalf("missing dependency/native validation contract: %+v", got)
	}
}

func TestStatusJSONClientRoundTrip(t *testing.T) {
	ep := startDaemon(t, DefaultReadTimeout)
	out, err := client.StatusJSON(ep)
	if err != nil {
		t.Fatal(err)
	}
	var got statusJSONReport
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("client returned non-JSON status: %v; raw=%q", err, out)
	}
	if got.Schema != 1 || got.PID <= 0 || got.Addr == "" {
		t.Fatalf("status-json round trip missing structured fields: %+v", got)
	}
}

func TestStatusJSONDoesNotStartDaemon(t *testing.T) {
	ep := uniqueEndpoint(t)
	if _, err := client.StatusJSON(ep); err == nil {
		t.Fatal("StatusJSON must fail when no daemon is running")
	}
	if _, err := os.Stat(ep); err == nil {
		t.Fatal("StatusJSON started a daemon (port file appeared)")
	}
}
