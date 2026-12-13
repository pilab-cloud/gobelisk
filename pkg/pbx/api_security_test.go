package pbx

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
	"github.com/devopshaven/gobelisk/pkg/sip/auth"
)

type failingAuth struct {
	calls atomic.Int32
}

func (f *failingAuth) AuthHeader() string {
	return `Digest realm="gobelisk", nonce="abc", algorithm=MD5`
}

func (f *failingAuth) Authenticate(hdr string) error {
	f.calls.Add(1)
	if strings.Contains(hdr, "good-token") {
		return nil
	}
	return errors.New("bad credentials")
}

func registerWithAuth(ext string, ua *testUA, server *net.UDPAddr, authHdr string) string {
	return fmt.Sprintf("REGISTER sip:%s SIP/2.0\r\n"+
		"Via: SIP/2.0/UDP %s;branch=z9hG4bKreg%d\r\n"+
		"From: <sip:%s@%s>;tag=reg\r\n"+
		"To: <sip:%s@%s>\r\n"+
		"Call-ID: reg-%s-%d\r\n"+
		"CSeq: 1 REGISTER\r\n"+
		"Contact: <sip:%s@%s>\r\n"+
		"Authorization: %s\r\n"+
		"Content-Length: 0\r\n\r\n",
		server, ua.addr, time.Now().UnixNano(), ext, server, ext, server, ext, time.Now().UnixNano(), ext, ua.addr, authHdr)
}

func TestBruteForceBanSRTPAndAuditLog(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	cfg := config.Default()
	cfg.Security.BruteForce = config.BruteForceConfig{
		Enabled:       true,
		MaxAttempts:   3,
		WindowSeconds: 60,
		BanSeconds:    60,
	}
	cfg.Security.EnforceSRTP = true
	cfg.Security.AuditLogPath = auditPath

	fa := &failingAuth{}
	dp := dialplan.New()
	_, server := startServerWith(t, cfg, dp, WithAuthenticator(auth.Authenticator(fa)))

	// Plain RTP/AVP INVITE rejected with 488 when EnforceSRTP is enabled.
	ua2 := newTestUA(t)
	ua2.send(inviteWithSDP("srtp-1", "100", "200", ua2.addr, server, sdpBody("127.0.0.1", 4000)), server)
	ua2.expect("SIP/2.0 488", 2*time.Second)

	// Valid RTP/SAVP offer proceeds past SRTP check cleanly (404 since 200 unregistered).
	savpSDP := strings.ReplaceAll(sdpBody("127.0.0.1", 4000), "RTP/AVP", "RTP/SAVP") + "a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:d0RmdmcmVCspeEc3QGZiNWpVLFJhQX1cfHAwJSoj\r\n"
	ua2.send(inviteWithSDP("srtp-2", "100", "200", ua2.addr, server, savpSDP), server)
	ua2.expect("SIP/2.0 404", 2*time.Second)

	// Brute-force check: 3 failed REGISTERs trigger IP ban; 4th short-circuits auth.
	attacker := newTestUA(t)
	for i := 0; i < 3; i++ {
		attacker.send(registerWithAuth("101", attacker, server, `Digest username="101", response="wrong"`), server)
		attacker.expect("SIP/2.0 403", 2*time.Second)
	}
	before := fa.calls.Load()
	attacker.send(registerWithAuth("101", attacker, server, `Digest username="101", response="good-token"`), server)
	attacker.expect("SIP/2.0 403", 2*time.Second)
	if after := fa.calls.Load(); after != before {
		t.Fatalf("expected banned IP to short-circuit auth check (calls before=%d after=%d)", before, after)
	}

	// Audit log recorded auth failures, ban, block, and SRTP rejection.
	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("ReadFile audit log: %v", err)
	}
	text := string(raw)
	for _, want := range []string{"auth_failed", "brute_force_banned", "brute_force_blocked", "srtp_rejected"} {
		if !strings.Contains(text, want) {
			t.Errorf("audit log missing event %q:\n%s", want, text)
		}
	}
}

func TestRESTManagementAndXMLProvisioningAPI(t *testing.T) {
	cdrPath := filepath.Join(t.TempDir(), "cdr.csv")
	if err := os.WriteFile(cdrPath, []byte(
		"call_id,from,to,direction,status,trunk,extension,start_time,answer_time,end_time,duration_ms,billable_ms,hangup_cause\n"+
			"c-1,100,101,internal,answered,,101,2026-01-01T00:00:00Z,2026-01-01T00:00:01Z,2026-01-01T00:00:11Z,11000,10000,200 OK\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Server.GRPCBearerToken = "mgmt-secret"
	cfg.Auth.Users = map[string]string{"101": "s3cr3t&pw"}
	cfg.Provisioning = config.ProvisioningConfig{
		Enabled:    true,
		ServerHost: "pbx.example.com",
		SIPPort:    5060,
		AuthToken:  "prov-secret",
	}
	cfg.CDR = config.CDRConfig{Exporter: "csv", Path: cdrPath}
	cfg.Queues = []config.QueueConfig{{Name: "sales", Members: []string{"101"}}}

	srv, _ := startServerWith(t, cfg, dialplan.New())
	ts := httptest.NewServer(srv.APIHandler())
	defer ts.Close()

	// 1. Unauthorized requests to REST API and provisioning are rejected.
	resp, err := http.Get(ts.URL + "/api/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status unauth = %d, want 401", resp.StatusCode)
	}

	resp, err = http.Get(ts.URL + "/provision/101.xml")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("provision unauth = %d, want 401", resp.StatusCode)
	}

	// 2. Authorized XML provisioning renders valid escaped XML profile.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/provision/101.xml", nil)
	req.Header.Set("Authorization", "Bearer prov-secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	xmlBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("provision status = %d, want 200", resp.StatusCode)
	}
	var doc provisionDocXML
	if err := xml.Unmarshal(xmlBytes, &doc); err != nil {
		t.Fatalf("invalid provisioning XML: %v\n%s", err, string(xmlBytes))
	}
	if doc.Account.Extension != "101" || doc.Account.AuthPassword != "s3cr3t&pw" || doc.Account.SIPServer != "pbx.example.com" {
		t.Errorf("unexpected provision doc: %+v", doc)
	}

	// 3. REST /api/v1/status, /api/v1/extensions, /api/v1/queues, /api/v1/cdr.
	getAuthJSON := func(path string, target any) {
		r, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		r.Header.Set("Authorization", "Bearer mgmt-secret")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", path, res.StatusCode)
		}
		if err := json.NewDecoder(res.Body).Decode(target); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}

	var status map[string]any
	getAuthJSON("/api/v1/status", &status)
	if status["host"] == "" {
		t.Errorf("missing host in status: %v", status)
	}

	var exts []map[string]any
	getAuthJSON("/api/v1/extensions", &exts)
	if len(exts) != 1 || exts[0]["extension"] != "101" {
		t.Errorf("unexpected extensions: %v", exts)
	}

	var queues []map[string]any
	getAuthJSON("/api/v1/queues", &queues)
	if len(queues) != 1 || queues[0]["name"] != "sales" {
		t.Errorf("unexpected queues: %v", queues)
	}

	var cdrs []map[string]any
	getAuthJSON("/api/v1/cdr?from=100", &cdrs)
	if len(cdrs) != 1 || cdrs[0]["call_id"] != "c-1" {
		t.Errorf("unexpected cdrs: %v", cdrs)
	}
}
