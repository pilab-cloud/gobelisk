package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRunRuleDryRun(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gobelisk.yaml")
	yaml := `
rules:
  on_route:
    - name: vip-to-100
      when: 'Dialed() == "500" && Header("X-VIP") == "true" && IsRegistered("100")'
      caller_id_expr: '"VIP-" + FromUser()'
      destination: "100"
  named:
    check_vip:
      when: 'FromUser() == "300"'
      destination: "101"
`
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	dec, err := runRuleDryRun(ruleTestOpts{
		file:       path,
		hook:       "on_route",
		method:     "INVITE",
		from:       "300",
		to:         "500",
		headers:    []string{"X-VIP=true"},
		registered: []string{"100"},
	})
	if err != nil {
		t.Fatalf("runRuleDryRun hook: %v", err)
	}
	if dec.Destination != "100" || dec.CallerID != "VIP-300" {
		t.Fatalf("unexpected hook decision: %+v", dec)
	}

	namedDec, err := runRuleDryRun(ruleTestOpts{
		file:  path,
		named: "check_vip",
		from:  "300",
		to:    "800",
	})
	if err != nil {
		t.Fatalf("runRuleDryRun named: %v", err)
	}
	if namedDec.Destination != "101" {
		t.Fatalf("unexpected named decision: %+v", namedDec)
	}
}
