package cmd

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/rules"
	"github.com/devopshaven/gobelisk/pkg/sip"
	"github.com/spf13/cobra"
)

type cliRuleState struct {
	registered map[string]bool
	busy       map[string]bool
	dnd        map[string]bool
	trunk      string
}

func (s cliRuleState) IsRegistered(ext string) bool    { return s.registered[ext] }
func (s cliRuleState) IsBusy(ext string) bool          { return s.busy[ext] }
func (s cliRuleState) IsDND(ext string) bool           { return s.dnd[ext] }
func (s cliRuleState) TrunkByAddr(*net.UDPAddr) string { return s.trunk }

type ruleTestOpts struct {
	file       string
	hook       string
	named      string
	method     string
	from       string
	to         string
	src        string
	trunk      string
	inbound    bool
	statusCode int
	statusDesc string
	headers    []string
	registered []string
	busy       []string
	dnd        []string
	jsonOut    bool
}

var (
	rulesValidateFile string
	ruleOpts          ruleTestOpts
)

var rulesCmd = &cobra.Command{
	Use:   "rules",
	Short: "validate and dry-run programmable SIP rules",
}

var rulesValidateCmd = &cobra.Command{
	Use:   "validate",
	Short: "compile and validate rules in a config file",
	RunE: func(cmd *cobra.Command, args []string) error {
		path := rulesValidateFile
		if path == "" {
			path = cfgFile
		}
		cfg, err := config.Load(path)
		if err != nil {
			return err
		}
		if _, err := rules.Compile(cfg.Rules); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "ok (on_request=%d, on_register=%d, on_route=%d, on_response=%d, on_call_end=%d, named=%d)\n",
			len(cfg.Rules.OnRequest),
			len(cfg.Rules.OnRegister),
			len(cfg.Rules.OnRoute),
			len(cfg.Rules.OnResponse),
			len(cfg.Rules.OnCallEnd),
			len(cfg.Rules.Named),
		)
		return nil
	},
}

var rulesTestCmd = &cobra.Command{
	Use:   "test",
	Short: "dry-run SIP rules against a synthetic request",
	RunE: func(cmd *cobra.Command, args []string) error {
		dec, err := runRuleDryRun(ruleOpts)
		if err != nil {
			return err
		}
		if ruleOpts.jsonOut {
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(dec)
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "matched: %v\n", dec.MatchedRules)
		if dec.Replied {
			fmt.Fprintf(out, "reply: %d %s headers=%v\n", dec.ReplyCode, dec.ReplyReason, dec.ReplyHeaders)
		}
		if dec.Destination != "" {
			fmt.Fprintf(out, "destination: %s\n", dec.Destination)
		}
		if dec.CallerID != "" {
			fmt.Fprintf(out, "caller_id: %s\n", dec.CallerID)
		}
		if len(dec.SetHeaders) > 0 {
			fmt.Fprintf(out, "set_headers: %v\n", dec.SetHeaders)
		}
		if len(dec.RemoveHeaders) > 0 {
			fmt.Fprintf(out, "remove_headers: %v\n", dec.RemoveHeaders)
		}
		if len(dec.LogMessages) > 0 {
			fmt.Fprintf(out, "logs: %v\n", dec.LogMessages)
		}
		if len(dec.Webhooks) > 0 {
			fmt.Fprintf(out, "webhooks: %d\n", len(dec.Webhooks))
		}
		return nil
	},
}

func runRuleDryRun(opts ruleTestOpts) (rules.Decision, error) {
	path := opts.file
	if path == "" {
		path = cfgFile
	}
	if path != "" {
		if _, err := os.Stat(path); err != nil {
			return rules.Decision{}, err
		}
	}
	cfg, err := config.Load(path)
	if err != nil {
		return rules.Decision{}, err
	}
	eng, err := rules.Compile(cfg.Rules)
	if err != nil {
		return rules.Decision{}, err
	}

	hdrs := map[string]string{
		"From":    fmt.Sprintf("<sip:%s@gobelisk.local>;tag=sim1", opts.from),
		"To":      fmt.Sprintf("<sip:%s@gobelisk.local>", opts.to),
		"Call-ID": "dry-run-call",
	}
	var lines []sip.HeaderLine
	for k, v := range hdrs {
		lines = append(lines, sip.HeaderLine{Name: k, Value: v})
	}
	for _, kv := range opts.headers {
		parts := strings.SplitN(kv, "=", 2)
		if len(parts) != 2 {
			return rules.Decision{}, fmt.Errorf("invalid --header %q (want Key=Value)", kv)
		}
		k := strings.TrimSpace(parts[0])
		v := strings.TrimSpace(parts[1])
		hdrs[k] = v
		lines = append(lines, sip.HeaderLine{Name: k, Value: v})
	}

	var addr *net.UDPAddr
	if opts.src != "" {
		if !strings.Contains(opts.src, ":") {
			opts.src += ":5060"
		}
		resolved, err := net.ResolveUDPAddr("udp", opts.src)
		if err != nil {
			return rules.Decision{}, fmt.Errorf("invalid --src %q: %w", opts.src, err)
		}
		addr = resolved
	}

	state := cliRuleState{
		registered: toBoolMap(opts.registered),
		busy:       toBoolMap(opts.busy),
		dnd:        toBoolMap(opts.dnd),
		trunk:      opts.trunk,
	}

	msg := &sip.RawMessage{
		Method:      opts.method,
		Target:      fmt.Sprintf("sip:%s@gobelisk.local", opts.to),
		URI:         fmt.Sprintf("sip:%s@gobelisk.local", opts.to),
		StatusCode:  opts.statusCode,
		StatusDesc:  opts.statusDesc,
		Headers:     hdrs,
		HeaderLines: lines,
	}
	if opts.hook == string(rules.HookOnResponse) {
		msg.Method = ""
		if msg.StatusCode == 0 {
			msg.StatusCode = 200
			msg.StatusDesc = "OK"
		}
	}

	ctx := rules.NewContext(rules.ContextInput{
		Msg:        msg,
		Addr:       addr,
		Dialed:     opts.to,
		Inbound:    opts.inbound,
		StatusCode: msg.StatusCode,
		StatusDesc: msg.StatusDesc,
		From:       hdrs["From"],
		CallID:     hdrs["Call-ID"],
		Trunk:      opts.trunk,
		State:      state,
	})

	if opts.named != "" {
		dec, found, err := eng.EvalNamed(opts.named, ctx)
		if !found {
			return rules.Decision{}, fmt.Errorf("named rule %q not found", opts.named)
		}
		return dec, err
	}

	switch rules.Hook(opts.hook) {
	case rules.HookOnRequest:
		return eng.EvalOnRequest(ctx)
	case rules.HookOnRegister:
		return eng.EvalOnRegister(ctx)
	case rules.HookOnRoute, "":
		return eng.EvalOnRoute(ctx)
	case rules.HookOnResponse:
		return eng.EvalOnResponse(ctx)
	case rules.HookOnCallEnd:
		return eng.EvalOnCallEnd(ctx)
	default:
		return rules.Decision{}, fmt.Errorf("unknown --hook %q", opts.hook)
	}
}

func toBoolMap(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, it := range items {
		it = strings.TrimSpace(it)
		if it != "" {
			m[it] = true
		}
	}
	return m
}

func init() {
	rulesValidateCmd.Flags().StringVar(&rulesValidateFile, "file", "", "config file to validate (defaults to --config)")

	rulesTestCmd.Flags().StringVar(&ruleOpts.file, "file", "", "config file containing rules (defaults to --config)")
	rulesTestCmd.Flags().StringVar(&ruleOpts.hook, "hook", "on_route", "hook to evaluate (on_request|on_register|on_route|on_response|on_call_end)")
	rulesTestCmd.Flags().StringVar(&ruleOpts.named, "named", "", "named rule under rules.named to evaluate instead of a hook")
	rulesTestCmd.Flags().StringVar(&ruleOpts.method, "method", "INVITE", "SIP request method")
	rulesTestCmd.Flags().StringVar(&ruleOpts.from, "from", "100", "From user")
	rulesTestCmd.Flags().StringVar(&ruleOpts.to, "to", "200", "Dialed / Request-URI user")
	rulesTestCmd.Flags().StringVar(&ruleOpts.src, "src", "127.0.0.1:5060", "peer source IP[:port]")
	rulesTestCmd.Flags().StringVar(&ruleOpts.trunk, "trunk", "", "simulated matched trunk name")
	rulesTestCmd.Flags().BoolVar(&ruleOpts.inbound, "inbound", false, "mark as inbound trunk call")
	rulesTestCmd.Flags().IntVar(&ruleOpts.statusCode, "status", 0, "SIP response status code for on_response")
	rulesTestCmd.Flags().StringVar(&ruleOpts.statusDesc, "reason", "", "SIP response reason for on_response")
	rulesTestCmd.Flags().StringArrayVar(&ruleOpts.headers, "header", nil, "header in Key=Value form (repeatable)")
	rulesTestCmd.Flags().StringArrayVar(&ruleOpts.registered, "registered", nil, "extensions considered registered (repeatable)")
	rulesTestCmd.Flags().StringArrayVar(&ruleOpts.busy, "busy", nil, "extensions considered busy (repeatable)")
	rulesTestCmd.Flags().StringArrayVar(&ruleOpts.dnd, "dnd", nil, "extensions considered DND (repeatable)")
	rulesTestCmd.Flags().BoolVar(&ruleOpts.jsonOut, "json", false, "print decision as JSON")

	rulesCmd.AddCommand(rulesValidateCmd, rulesTestCmd)
	manageCmd.AddCommand(rulesCmd)
}
