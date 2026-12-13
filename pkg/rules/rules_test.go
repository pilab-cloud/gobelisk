package rules

import (
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/sip"
)

type mockState struct {
	registered map[string]bool
	busy       map[string]bool
	dnd        map[string]bool
	trunks     map[string]string
}

func (m *mockState) IsRegistered(ext string) bool { return m.registered[ext] }
func (m *mockState) IsBusy(ext string) bool       { return m.busy[ext] }
func (m *mockState) IsDND(ext string) bool        { return m.dnd[ext] }
func (m *mockState) TrunkByAddr(addr *net.UDPAddr) string {
	if addr == nil {
		return ""
	}
	return m.trunks[addr.String()]
}

func sampleInvite(fromUser, toUser, ua string, extra map[string]string) *sip.RawMessage {
	hdrs := map[string]string{
		"From":       fmt.Sprintf("<sip:%s@pbx.local>;tag=t1", fromUser),
		"To":         fmt.Sprintf("<sip:%s@pbx.local>", toUser),
		"Call-ID":    "call-123",
		"User-Agent": ua,
	}
	for k, v := range extra {
		hdrs[k] = v
	}
	return &sip.RawMessage{
		Method:  "INVITE",
		Target:  fmt.Sprintf("sip:%s@127.0.0.1:15060", toUser),
		URI:     fmt.Sprintf("sip:%s@127.0.0.1:15060", toUser),
		Headers: hdrs,
		Body:    "v=0\r\n",
	}
}

func TestCompileValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.RulesConfig
	}{
		{
			name: "bad syntax",
			cfg: config.RulesConfig{
				OnRequest: []config.RuleConfig{{Name: "bad", When: `Header("X"`}},
			},
		},
		{
			name: "non-bool when",
			cfg: config.RulesConfig{
				OnRequest: []config.RuleConfig{{Name: "str", When: `FromUser()`}},
			},
		},
		{
			name: "non-string destination_expr",
			cfg: config.RulesConfig{
				OnRoute: []config.RuleConfig{{Name: "num", DestinationExpr: `123`}},
			},
		},
		{
			name: "mutually exclusive destination",
			cfg: config.RulesConfig{
				OnRoute: []config.RuleConfig{{Name: "both", Destination: "100", DestinationExpr: `"200"`}},
			},
		},
		{
			name: "mutually exclusive caller_id",
			cfg: config.RulesConfig{
				OnRoute: []config.RuleConfig{{Name: "both", CallerID: "100", CallerIDExpr: `"200"`}},
			},
		},
		{
			name: "destination disallowed in on_request",
			cfg: config.RulesConfig{
				OnRequest: []config.RuleConfig{{Name: "bad", Destination: "100"}},
			},
		},
		{
			name: "caller_id disallowed in on_register",
			cfg: config.RulesConfig{
				OnRegister: []config.RuleConfig{{Name: "bad", CallerID: "100"}},
			},
		},
		{
			name: "duplicate set header key",
			cfg: config.RulesConfig{
				OnRoute: []config.RuleConfig{{
					Name:           "dup",
					SetHeaders:     map[string]string{"X-Tenant": "a"},
					SetHeaderExprs: map[string]string{"x-tenant": `"b"`},
				}},
			},
		},
		{
			name: "invalid reply code",
			cfg: config.RulesConfig{
				OnRequest: []config.RuleConfig{{Name: "badcode", Reply: &config.RuleReply{Code: 99}}},
			},
		},
		{
			name: "reply disallowed in on_call_end",
			cfg: config.RulesConfig{
				OnCallEnd: []config.RuleConfig{{Name: "badreply", Reply: &config.RuleReply{Code: 200}}},
			},
		},
		{
			name: "invalid webhook url",
			cfg: config.RulesConfig{
				OnCallEnd: []config.RuleConfig{{
					Name:    "badurl",
					Webhook: &config.RuleWebhook{URL: "ftp://invalid.local/hook"},
				}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Compile(tc.cfg); err == nil {
				t.Fatalf("Compile(%s) = nil error, want error", tc.name)
			}
		})
	}
}

func TestDisabledRuleIsSkipped(t *testing.T) {
	eng, err := Compile(config.RulesConfig{
		OnRequest: []config.RuleConfig{{
			Name:    "disabled-invalid",
			Enabled: config.Bool(false),
			When:    `not valid syntax (((`,
		}},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if eng.HasOnRequest() {
		t.Fatal("disabled rule should not activate on_request")
	}
}

func TestEvalOnRequestReplyAndHeaderMutations(t *testing.T) {
	eng, err := Compile(config.RulesConfig{
		OnRequest: []config.RuleConfig{
			{
				Name: "drop-scanner",
				When: `Header("User-Agent") contains "friendly-scanner"`,
				Reply: &config.RuleReply{
					Code:    403,
					Headers: map[string]string{"X-Blocked": "scanner"},
				},
			},
			{
				Name:           "normalize-headers",
				When:           `Method() == "INVITE"`,
				RemoveHeaders:  []string{"X-Internal"},
				SetHeaders:     map[string]string{"X-Edge": "bud1"},
				SetHeaderExprs: map[string]string{"X-Src": `SourceIP()`},
			},
			{
				Name:       "see-mutated-header",
				When:       `GetHeader("x-edge") == "bud1" && !HasHeader("X-Internal")`,
				SetHeaders: map[string]string{"X-Verified": "yes"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 5060}

	// Scanner request gets immediate 403 reply with default reason.
	res, err := eng.EvalOnRequest(NewContext(ContextInput{
		Msg:  sampleInvite("100", "200", "friendly-scanner", nil),
		Addr: addr,
	}))
	if err != nil {
		t.Fatalf("EvalOnRequest scanner: %v", err)
	}
	if !res.Replied || res.ReplyCode != 403 || res.ReplyReason != "Forbidden" {
		t.Fatalf("unexpected scanner reply: %+v", res)
	}
	if res.ReplyHeaders["X-Blocked"] != "scanner" {
		t.Fatalf("missing reply header: %+v", res.ReplyHeaders)
	}

	// Normal request mutates headers and passes through.
	res, err = eng.EvalOnRequest(NewContext(ContextInput{
		Msg:  sampleInvite("100", "200", "Linphone", map[string]string{"x-internal": "secret"}),
		Addr: addr,
	}))
	if err != nil {
		t.Fatalf("EvalOnRequest normal: %v", err)
	}
	if res.Replied {
		t.Fatalf("expected non-reply decision, got %+v", res)
	}
	if res.SetHeaders["X-Edge"] != "bud1" || res.SetHeaders["X-Src"] != "192.0.2.10" || res.SetHeaders["X-Verified"] != "yes" {
		t.Fatalf("unexpected SetHeaders: %+v", res.SetHeaders)
	}
	if len(res.RemoveHeaders) != 1 || res.RemoveHeaders[0] != "x-internal" {
		t.Fatalf("unexpected RemoveHeaders: %+v", res.RemoveHeaders)
	}
}

func TestEvalOnRouteContextHelpersAndChaining(t *testing.T) {
	fixedNow := time.Date(2026, 11, 27, 14, 30, 0, 0, time.Local) // Friday 14:30
	trunkAddr := &net.UDPAddr{IP: net.IPv4(10, 20, 30, 40), Port: 5060}

	state := &mockState{
		registered: map[string]bool{"100": true, "101": true},
		busy:       map[string]bool{"201": true},
		dnd:        map[string]bool{"200": true},
		trunks:     map[string]string{trunkAddr.String(): "uplink"},
	}

	eng, err := Compile(config.RulesConfig{
		OnRoute: []config.RuleConfig{
			{
				Name:           "tag-trunk",
				When:           `IsTrunk() && Trunk() == "uplink" && Inbound() && InCIDR("10.20.0.0/16")`,
				SetHeaders:     map[string]string{"X-Trunk": "uplink"},
				SetHeaderExprs: map[string]string{"X-Hour": `TimeHHMM()`},
			},
			{
				Name: "business-hours-dnd-fallback",
				When: `Weekday() == "fri" && Hour() == 14 && Minute() == 30 &&
					Dialed() == "200" && IsDND("200") && IsBusy("201") && IsRegistered("100") &&
					Header("X-Trunk") == "uplink" && TargetUser() == "3612345" && ToUser() == "3612345" &&
					RequestURI() != "" && Body() != "" && CallID() == "call-123" &&
					From() != "" && To() != "" && SourcePort() == 5060`,
				CallerIDExpr:    `"VIP-" + FromUser()`,
				DestinationExpr: `"100"`,
			},
			{
				Name:        "should-not-run-after-stop",
				Destination: "999",
			},
		},
	}, WithClock(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	res, err := eng.EvalOnRoute(NewContext(ContextInput{
		Msg:     sampleInvite("+3630111222", "3612345", "SBC", nil),
		Addr:    trunkAddr,
		Dialed:  "200",
		Inbound: true,
		State:   state,
	}))
	if err != nil {
		t.Fatalf("EvalOnRoute: %v", err)
	}
	if res.Destination != "100" {
		t.Fatalf("Destination = %q, want 100", res.Destination)
	}
	if res.CallerID != "VIP-+3630111222" {
		t.Fatalf("CallerID = %q, want VIP-+3630111222", res.CallerID)
	}
	if res.SetHeaders["X-Trunk"] != "uplink" || res.SetHeaders["X-Hour"] != "14:30" {
		t.Fatalf("SetHeaders = %+v", res.SetHeaders)
	}
	if len(res.MatchedRules) != 2 || res.MatchedRules[1] != "business-hours-dnd-fallback" {
		t.Fatalf("MatchedRules = %v, want 2 stopped rules", res.MatchedRules)
	}
}

func TestEvalConcurrentGoroutineSafety(t *testing.T) {
	eng, err := Compile(config.RulesConfig{
		OnRequest: []config.RuleConfig{{
			Name:       "tag-method",
			When:       `Method() == "INVITE"`,
			SetHeaders: map[string]string{"X-Rule": "ok"},
		}},
		OnRegister: []config.RuleConfig{{
			Name: "block-999",
			When: `Dialed() == "999"`,
			Reply: &config.RuleReply{
				Code:   403,
				Reason: "Forbidden",
			},
		}},
		OnRoute: []config.RuleConfig{{
			Name:            "route-vip",
			When:            `Header("X-VIP") == "1" && !IsDND("100")`,
			CallerIDExpr:    `"vip-" + FromUser()`,
			DestinationExpr: `"100"`,
		}},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	state := &mockState{
		registered: map[string]bool{"100": true},
		busy:       map[string]bool{},
		dnd:        map[string]bool{},
		trunks:     map[string]string{},
	}

	const workers = 32
	const iters = 150
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, byte(1+id%200)), Port: 5000 + id}
			for i := 0; i < iters; i++ {
				caller := fmt.Sprintf("ext%d-%d", id, i)
				msg := sampleInvite(caller, "200", "UA", map[string]string{"X-VIP": "1"})

				reqRes, err := eng.EvalOnRequest(NewContext(ContextInput{Msg: msg, Addr: addr, State: state}))
				if err != nil || reqRes.SetHeaders["X-Rule"] != "ok" {
					errs <- fmt.Errorf("on_request worker %d iter %d: res=%+v err=%v", id, i, reqRes, err)
					return
				}

				ext := "100"
				wantDeny := i%2 == 0
				if wantDeny {
					ext = "999"
				}
				regRes, err := eng.EvalOnRegister(NewContext(ContextInput{
					Msg:    &sip.RawMessage{Method: "REGISTER", Target: "sip:" + ext, Headers: map[string]string{}},
					Addr:   addr,
					Dialed: ext,
					State:  state,
				}))
				if err != nil || regRes.Replied != wantDeny {
					errs <- fmt.Errorf("on_register worker %d iter %d: res=%+v err=%v", id, i, regRes, err)
					return
				}

				routeRes, err := eng.EvalOnRoute(NewContext(ContextInput{
					Msg:    msg,
					Addr:   addr,
					Dialed: "200",
					State:  state,
				}))
				if err != nil || routeRes.Destination != "100" || routeRes.CallerID != "vip-"+caller {
					errs <- fmt.Errorf("on_route worker %d iter %d: res=%+v err=%v", id, i, routeRes, err)
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestMultiValueHeadersAndRawScanning(t *testing.T) {
	raw := []byte("INVITE sip:200@pbx.local SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP edge1.local;branch=b1\r\n" +
		"Via: SIP/2.0/UDP phone.local;branch=b2\r\n" +
		"From: <sip:100@pbx.local>;tag=1\r\n" +
		"Content-Length: 0\r\n\r\n")

	eng, err := Compile(config.RulesConfig{
		OnRequest: []config.RuleConfig{{
			Name:           "check-vias",
			When:           `len(Headers("Via")) == 2 && HeaderAt("Via", 1) contains "phone.local"`,
			SetHeaderExprs: map[string]string{"X-Hop0": `HeaderAt("Via", 0)`},
		}},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// Pass Raw only (Msg == nil) to verify zero-map lazy raw header scanning.
	res, err := eng.EvalOnRequest(NewContext(ContextInput{Raw: raw}))
	if err != nil {
		t.Fatalf("EvalOnRequest: %v", err)
	}
	if res.SetHeaders["X-Hop0"] != "SIP/2.0/UDP edge1.local;branch=b1" {
		t.Fatalf("unexpected SetHeaders: %+v", res.SetHeaders)
	}
}

func TestEvalOnResponseOnCallEndAndNamed(t *testing.T) {
	eng, err := Compile(config.RulesConfig{
		OnResponse: []config.RuleConfig{
			{
				Name:       "tag-200",
				When:       `IsSuccess() && Leg() == "caller" && StatusCode() == 200`,
				SetHeaders: map[string]string{"X-Proxy": "gobelisk"},
			},
			{
				Name: "rewrite-503",
				When: `StatusCode() == 503 && StatusDesc() != ""`,
				Reply: &config.RuleReply{
					Code:   480,
					Reason: "Temporarily Unavailable",
				},
			},
		},
		OnCallEnd: []config.RuleConfig{{
			Name: "webhook-answered",
			When: `Answered() && !Canceled() && Direction() == "inbound" && DurationSeconds() >= 1 && BillableSeconds() >= 0.5 && Queue() == "support"`,
			Log:  `"ended call " + CallID()`,
			Webhook: &config.RuleWebhook{
				URL:      "https://example.invalid/cdr",
				Method:   "post",
				Headers:  map[string]string{"X-Key": "secret"},
				BodyExpr: `CallID() + ":" + FromUser() + "->" + Dialed()`,
			},
		}},
		Named: map[string]config.RuleConfig{
			"vip": {
				When:         `FromUser() == "300"`,
				Destination:  "100",
				CallerIDExpr: `"VIP-" + FromUser()`,
			},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	respRes, err := eng.EvalOnResponse(NewContext(ContextInput{
		Msg: &sip.RawMessage{
			StatusCode: 200,
			StatusDesc: "OK",
			Headers:    map[string]string{},
		},
		Leg:        "caller",
		StatusCode: 200,
		StatusDesc: "OK",
	}))
	if err != nil || respRes.SetHeaders["X-Proxy"] != "gobelisk" {
		t.Fatalf("on_response 200: res=%+v err=%v", respRes, err)
	}

	overrideRes, err := eng.EvalOnResponse(NewContext(ContextInput{
		StatusCode: 503,
		StatusDesc: "Service Unavailable",
	}))
	if err != nil || !overrideRes.Replied || overrideRes.ReplyCode != 480 {
		t.Fatalf("on_response 503: res=%+v err=%v", overrideRes, err)
	}

	endRes, err := eng.EvalOnCallEnd(NewContext(ContextInput{
		CallID:           "c-1",
		From:             "<sip:100@pbx.local>;tag=1",
		Dialed:           "200",
		Inbound:          true,
		Direction:        "inbound",
		Queue:            "support",
		Answered:         true,
		Duration:         2 * time.Second,
		BillableDuration: time.Second,
	}))
	if err != nil {
		t.Fatalf("EvalOnCallEnd: %v", err)
	}
	if len(endRes.LogMessages) != 1 || endRes.LogMessages[0] != "ended call c-1" {
		t.Fatalf("LogMessages = %v", endRes.LogMessages)
	}
	if len(endRes.Webhooks) != 1 || endRes.Webhooks[0].Method != "POST" || endRes.Webhooks[0].Body != "c-1:100->200" {
		t.Fatalf("Webhooks = %+v", endRes.Webhooks)
	}

	namedRes, found, err := eng.EvalNamed("vip", NewContext(ContextInput{
		Msg: sampleInvite("300", "800", "UA", nil),
	}))
	if err != nil || !found || namedRes.Destination != "100" || namedRes.CallerID != "VIP-300" {
		t.Fatalf("EvalNamed: found=%v res=%+v err=%v", found, namedRes, err)
	}
}
