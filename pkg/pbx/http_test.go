package pbx

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devopshaven/gobelisk/pkg/config"
)

func TestRecordingDownload(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "call-a.wav"), []byte("RIFFdata"), 0o640); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Recording.Dir = dir
	s := NewServer(WithConfig(cfg))

	rec := httptest.NewRecorder()
	s.handleRecording(rec, httptest.NewRequest("GET", "/recordings/call-a.wav", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != "RIFFdata" {
		t.Errorf("body = %q", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "audio/wav" {
		t.Errorf("content type = %q", got)
	}

	// Path traversal and non-WAV names are refused.
	for _, path := range []string{
		"/recordings/../../etc/passwd",
		"/recordings/sub/call.wav",
		"/recordings/call.txt",
		"/recordings/missing.wav",
	} {
		rec := httptest.NewRecorder()
		s.handleRecording(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 404 {
			t.Errorf("%s: status = %d, want 404", path, rec.Code)
		}
	}
}

func TestRecordingListing(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a-a.wav", "a-b.wav", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.Recording.Dir = dir
	s := NewServer(WithConfig(cfg))

	rec := httptest.NewRecorder()
	s.handleRecording(rec, httptest.NewRequest("GET", "/recordings/", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "a-a.wav") || !strings.Contains(body, "a-b.wav") {
		t.Errorf("listing = %q", body)
	}
	if strings.Contains(body, "notes.txt") {
		t.Errorf("listing includes a non-WAV file: %q", body)
	}
}

func TestRPCServesQueueStats(t *testing.T) {
	s := NewServer(WithConfig(config.Default()))
	s.queueStats.offer("support")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"queues.stats"}`))
	s.handleRPC(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	var resp struct {
		Result map[string]map[string]interface{} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if resp.Result["support"]["offered"].(float64) != 1 {
		t.Errorf("offered = %v", resp.Result["support"]["offered"])
	}
}
