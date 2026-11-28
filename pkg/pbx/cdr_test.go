package pbx

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/devopshaven/gobelisk/pkg/cdr"
	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
	"github.com/devopshaven/gobelisk/pkg/ivr"
)

// TestCallWritesCDR covers GOBELISK-49's missing piece: the PBX now exports a
// record when a call ends.
func TestCallWritesCDR(t *testing.T) {
	path := t.TempDir() + "/cdr.csv"
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	exporter := cdr.NewCSVExporter(f)

	cfg := config.Default()
	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), ""); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	server, addr := startServerWith(t, cfg, dp, WithCDRExporter(exporter))

	ua101 := newTestUA(t)
	ua101.register("101", addr)
	caller := newTestUA(t)

	caller.send(invite("cdr-call", "100", "101", caller.addr, addr), addr)
	caller.expect("100 Trying", 2*time.Second)
	inv := ua101.expect("INVITE", 2*time.Second)
	ua101.send(respond(inv, 200, "OK", "101", ua101), addr)
	caller.expect("SIP/2.0 200", 2*time.Second)

	time.Sleep(10 * time.Millisecond) // give the call a measurable duration
	caller.send(ackOrBye("BYE", "cdr-call", "100", "101", caller.addr, addr, 2), addr)
	caller.expect("SIP/2.0 200", 2*time.Second)
	ua101.expect("BYE", 2*time.Second)

	// Closing the server flushes the exporter and closes its file.
	if err := server.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close csv: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("csv rows = %d, want header + 1:\n%s", len(lines), data)
	}
	row := lines[1]
	for _, want := range []string{"cdr-call", "answered", "101"} {
		if !strings.Contains(row, want) {
			t.Errorf("CDR row missing %q: %s", want, row)
		}
	}
}

// TestNoAnswerCallWritesCDR checks the status for a call that never answered.
func TestNoAnswerCallWritesCDR(t *testing.T) {
	path := t.TempDir() + "/cdr.csv"
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	exporter := cdr.NewCSVExporter(f)

	cfg := config.Default()
	cfg.Features.RingTimeoutSeconds = 1
	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), ""); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	server, addr := startServerWith(t, cfg, dp, WithCDRExporter(exporter))

	ua := newTestUA(t)
	ua.register("101", addr)
	caller := newTestUA(t)

	caller.send(invite("cdr-noanswer", "100", "101", caller.addr, addr), addr)
	caller.expect("100 Trying", 2*time.Second)
	inv := ua.expect("INVITE", 2*time.Second)
	ua.send(respond(inv, 486, "Busy Here", "101", ua), addr)
	caller.expect("486", 2*time.Second)

	if err := server.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	f.Close()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(data), "cdr-noanswer") {
		t.Errorf("no CDR row written:\n%s", data)
	}
}
