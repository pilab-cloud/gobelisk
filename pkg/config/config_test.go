package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDefaultFeatures(t *testing.T) {
	c := Default()
	if !c.CallWaitingEnabled("100") {
		t.Error("call waiting should be enabled by default")
	}
	if got, want := c.RingTimeout(), 20*time.Second; got != want {
		t.Errorf("RingTimeout() = %v, want %v", got, want)
	}
}

func TestCallWaitingPerExtensionOverride(t *testing.T) {
	c := Default()
	c.Features.CallWaiting = false
	c.Features.CallWaitingExtensions = map[string]bool{"100": true, "101": false}

	if !c.CallWaitingEnabled("100") {
		t.Error("extension 100 should have call waiting enabled")
	}
	if c.CallWaitingEnabled("101") {
		t.Error("extension 101 should have call waiting disabled")
	}
	if c.CallWaitingEnabled("102") {
		t.Error("extension 102 should fall back to the disabled global default")
	}
}

func TestRingTimeoutOverride(t *testing.T) {
	c := Default()
	c.Features.RingTimeoutSeconds = 5
	if got, want := c.RingTimeout(), 5*time.Second; got != want {
		t.Errorf("RingTimeout() = %v, want %v", got, want)
	}

	c.Features.RingTimeoutSeconds = 0
	if got, want := c.RingTimeout(), 20*time.Second; got != want {
		t.Errorf("zero RingTimeout() = %v, want default %v", got, want)
	}
}

func TestLoadFeatureConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yaml := "features:\n" +
		"  call_waiting: false\n" +
		"  call_waiting_extensions:\n" +
		"    \"100\": true\n" +
		"  ring_timeout_seconds: 8\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.CallWaitingEnabled("200") {
		t.Error("global call waiting should be disabled")
	}
	if !c.CallWaitingEnabled("100") {
		t.Error("extension 100 override should enable call waiting")
	}
	if got, want := c.RingTimeout(), 8*time.Second; got != want {
		t.Errorf("RingTimeout() = %v, want %v", got, want)
	}
}

func TestLoadGobeliskYAML(t *testing.T) {
	// Verify that the root gobelisk.yaml loads cleanly.
	if _, err := Load("../../gobelisk.yaml"); err != nil {
		t.Fatalf("failed to load root gobelisk.yaml: %v", err)
	}
}

func TestLoadSpeechConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	data := "speech:\n" +
		"  engine: whisper-piper\n" +
		"  options:\n" +
		"    asr:\n" +
		"      language: hu\n" +
		"      timeout_seconds: 12\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Speech.Engine != "whisper-piper" {
		t.Errorf("Speech.Engine = %q, want whisper-piper", c.Speech.Engine)
	}
	asr, ok := c.Speech.Options["asr"].(map[string]any)
	if !ok {
		t.Fatalf("Speech.Options[asr] = %T, want map[string]any", c.Speech.Options["asr"])
	}
	if asr["language"] != "hu" {
		t.Errorf("asr.language = %v, want hu", asr["language"])
	}
	if asr["timeout_seconds"] != 12 {
		t.Errorf("asr.timeout_seconds = %v, want 12", asr["timeout_seconds"])
	}
}

func TestQueueDefaultsAndLookup(t *testing.T) {
	c := Default()
	c.Queues = []QueueConfig{{
		Name:     "support",
		Members:  []string{"200", "201"},
		Strategy: "nonsense",
	}}

	q := c.Queue("support")
	if q == nil {
		t.Fatal("Queue(support) = nil")
	}
	if got := q.QueueStrategy(); got != "round-robin" {
		t.Errorf("QueueStrategy = %q, want round-robin", got)
	}
	if got := q.QueueMaxWait(); got != 120*time.Second {
		t.Errorf("QueueMaxWait = %v, want 2m", got)
	}
	if got := q.QueueRetry(); got != 10*time.Second {
		t.Errorf("QueueRetry = %v, want 10s", got)
	}
	if got := q.QueueRingTimeout(20 * time.Second); got != 20*time.Second {
		t.Errorf("QueueRingTimeout fallback = %v, want 20s", got)
	}

	q.RingTimeoutSeconds = 5
	q.MaxWaitSeconds = 30
	q.RetrySeconds = 3
	q.Strategy = "random"
	if q.QueueRingTimeout(time.Second) != 5*time.Second ||
		q.QueueMaxWait() != 30*time.Second ||
		q.QueueRetry() != 3*time.Second ||
		q.QueueStrategy() != "random" {
		t.Errorf("configured queue helpers ignored the settings: %+v", q)
	}

	if c.Queue("missing") != nil {
		t.Error("Queue(missing) != nil")
	}
}

func TestLoadRulesConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	data := "rules:\n" +
		"  on_request:\n" +
		"    - name: block-scanner\n" +
		"      when: 'Header(\"User-Agent\") contains \"scanner\"'\n" +
		"      reply:\n" +
		"        code: 403\n" +
		"        reason: Forbidden\n" +
		"  on_route:\n" +
		"    - name: vip\n" +
		"      when: 'Dialed() == \"500\"'\n" +
		"      caller_id_expr: '\"VIP-\" + FromUser()'\n" +
		"      set_headers:\n" +
		"        Alert-Info: \"<http://pbx.local/vip.wav>\"\n" +
		"      destination: \"100\"\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(c.Rules.OnRequest) != 1 || c.Rules.OnRequest[0].Reply == nil || c.Rules.OnRequest[0].Reply.Code != 403 {
		t.Fatalf("unexpected OnRequest: %+v", c.Rules.OnRequest)
	}
	if len(c.Rules.OnRoute) != 1 || c.Rules.OnRoute[0].Destination != "100" || !c.Rules.OnRoute[0].ShouldStop() {
		t.Fatalf("unexpected OnRoute: %+v", c.Rules.OnRoute)
	}
}

func TestExpandExtensionTemplates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	data := `
extension_templates:
  - name: desk
    password_prefix: "pw-"
    call_waiting: false
    allowed_networks:
      - 10.0.0.0/8
    voicemail: true
bulk_extensions:
  - template: desk
    start: 201
    end: 203
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, ext := range []string{"201", "202", "203"} {
		if got := c.Auth.Users[ext]; got != "pw-"+ext {
			t.Errorf("Auth.Users[%s] = %q, want pw-%s", ext, got, ext)
		}
		if got, ok := c.Features.CallWaitingExtensions[ext]; !ok || got {
			t.Errorf("CallWaiting[%s] = (%v, %v), want (false, true)", ext, got, ok)
		}
		if nets := c.Security.ExtensionNetworks[ext]; len(nets) != 1 || nets[0] != "10.0.0.0/8" {
			t.Errorf("ExtensionNetworks[%s] = %v, want [10.0.0.0/8]", ext, nets)
		}
	}
}
