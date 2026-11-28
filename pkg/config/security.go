package config

import (
	"fmt"
	"net"
	"strings"
)

// ParseNetworks turns ACL entries into networks. A bare address is accepted as
// a single-host network.
func ParseNetworks(cidrs []string) ([]*net.IPNet, error) {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if !strings.Contains(c, "/") {
			ip := net.ParseIP(c)
			if ip == nil {
				return nil, fmt.Errorf("invalid address %q", c)
			}
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			c = fmt.Sprintf("%s/%d", ip.String(), bits)
		}
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			return nil, fmt.Errorf("invalid network %q: %w", c, err)
		}
		out = append(out, n)
	}
	return out, nil
}

// ValidateSecurity checks that every configured ACL entry parses. A malformed
// ACL is a config error, not something to discover at call time.
func (c *Config) ValidateSecurity() error {
	check := func(scope string, nets []string) error {
		if _, err := ParseNetworks(nets); err != nil {
			return fmt.Errorf("%s: %w", scope, err)
		}
		return nil
	}
	if err := check("security.allowed_networks", c.Security.AllowedNetworks); err != nil {
		return err
	}
	for ext, nets := range c.Security.ExtensionNetworks {
		if err := check("security.extension_networks."+ext, nets); err != nil {
			return err
		}
	}
	for trunk, nets := range c.Security.TrunkNetworks {
		if err := check("security.trunk_networks."+trunk, nets); err != nil {
			return err
		}
	}
	return nil
}
