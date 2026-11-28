package config

import "testing"

func TestValidateSecurity(t *testing.T) {
	ok := Default()
	ok.Security.AllowedNetworks = []string{"10.0.0.0/8", "192.168.1.10"}
	ok.Security.ExtensionNetworks = map[string][]string{"100": {"127.0.0.0/8"}}
	ok.Security.TrunkNetworks = map[string][]string{"uplink": {"203.0.113.0/24"}}
	if err := ok.ValidateSecurity(); err != nil {
		t.Errorf("ValidateSecurity = %v, want nil", err)
	}

	for _, bad := range []*Config{
		{Security: SecurityConfig{AllowedNetworks: []string{"not-a-network"}}},
		{Security: SecurityConfig{ExtensionNetworks: map[string][]string{"100": {"10.0.0.0/33"}}}},
		{Security: SecurityConfig{TrunkNetworks: map[string][]string{"uplink": {"x"}}}},
	} {
		if err := bad.ValidateSecurity(); err == nil {
			t.Errorf("ValidateSecurity(%+v) = nil, want error", bad.Security)
		}
	}
}

func TestParseNetworksBareAddress(t *testing.T) {
	nets, err := ParseNetworks([]string{"192.0.2.5", "2001:db8::1"})
	if err != nil {
		t.Fatalf("ParseNetworks: %v", err)
	}
	if len(nets) != 2 {
		t.Fatalf("nets = %d, want 2", len(nets))
	}
	if ones, _ := nets[0].Mask.Size(); ones != 32 {
		t.Errorf("bare IPv4 mask = /%d, want /32", ones)
	}
	if ones, _ := nets[1].Mask.Size(); ones != 128 {
		t.Errorf("bare IPv6 mask = /%d, want /128", ones)
	}
}
