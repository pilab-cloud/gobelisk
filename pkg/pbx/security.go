package pbx

import (
	"net"

	"github.com/devopshaven/gobelisk/pkg/config"
)

// Source ACLs (GOBELISK-62): when networks are configured, a request from an
// address outside them is rejected. Configuration is deliberately fail-open:
// an empty ACL allows everything, so an upgrade never locks a working PBX out.

// sourceAllowed reports whether addr matches any of cidrs. An empty list means
// the ACL does not apply.
func sourceAllowed(addr *net.UDPAddr, cidrs []string) bool {
	if len(cidrs) == 0 {
		return true
	}
	if addr == nil || addr.IP == nil {
		return false
	}
	nets, err := config.ParseNetworks(cidrs)
	if err != nil {
		// Load validates ACLs, so this is a runtime-mutated config. Fail open
		// rather than silently dropping every call.
		return true
	}
	ip := addr.IP
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// registrationNetworks returns the ACL for an extension: its own entry wins,
// otherwise the global allowed networks apply.
func (s *Server) registrationNetworks(ext string) []string {
	cfg := s.config()
	if cfg == nil {
		return nil
	}
	if nets, ok := cfg.Security.ExtensionNetworks[ext]; ok {
		return nets
	}
	return cfg.Security.AllowedNetworks
}

// callNetworks returns the ACL for an INVITE from addr: a call arriving on a
// provisioned trunk uses that trunk's ACL, a registered extension uses the
// global ACL, and anything else falls back to the global networks.
func (s *Server) callNetworks(addr *net.UDPAddr) []string {
	cfg := s.config()
	if cfg == nil {
		return nil
	}
	if tr := s.trunkByAddr(addr); tr != nil {
		if nets, ok := cfg.Security.TrunkNetworks[tr.cfg.Name]; ok {
			return nets
		}
		return cfg.Security.AllowedNetworks
	}
	return cfg.Security.AllowedNetworks
}

// aclDenied answers the request with 403 and logs why. It returns true when the
// request was rejected.
func (s *Server) aclDenied(m sipMsg, scope, who string, nets []string) bool {
	if sourceAllowed(m.addr, nets) {
		return false
	}
	s.log.Warn().
		Str("scope", scope).
		Str("who", who).
		Str("source", m.addr.String()).
		Strs("allowed", nets).
		Msg("request rejected by source ACL")
	m.respond(buildResponse(m.msg, 403, "Forbidden", nil, ""))
	return true
}
