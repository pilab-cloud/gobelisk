package pbx

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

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
	src := ""
	if m.addr != nil {
		src = m.addr.String()
	}
	s.log.Warn().
		Str("scope", scope).
		Str("who", who).
		Str("source", src).
		Strs("allowed", nets).
		Msg("request rejected by source ACL")
	s.auditEvent("acl_denied", who, src, "scope="+scope)
	m.respond(buildResponse(m.msg, 403, "Forbidden", nil, ""))
	return true
}

func sourceIP(addr *net.UDPAddr) string {
	if addr == nil || addr.IP == nil {
		return ""
	}
	return addr.IP.String()
}

// checkBanned rejects requests from temporarily banned IPs when brute-force
// protection is enabled (GOBELISK-62).
func (s *Server) checkBanned(m sipMsg) bool {
	cfg := s.config()
	if cfg == nil || !cfg.Security.BruteForce.Enabled {
		return false
	}
	ip := sourceIP(m.addr)
	if ip == "" {
		return false
	}
	now := time.Now()
	s.secMu.Lock()
	until, banned := s.bannedUntil[ip]
	if banned && now.After(until) {
		delete(s.bannedUntil, ip)
		banned = false
	}
	s.secMu.Unlock()
	if !banned {
		return false
	}
	s.auditEvent("brute_force_blocked", userFromURI(getHeader(m.msg, "From")), ip, m.msg.Method)
	m.respond(buildResponse(m.msg, 403, "Forbidden", nil, ""))
	return true
}

// recordAuthFailure tracks failed SIP authentication attempts and bans the
// source IP once failures exceed MaxAttempts inside WindowSeconds.
func (s *Server) recordAuthFailure(m sipMsg, method, actor string) {
	ip := sourceIP(m.addr)
	s.auditEvent("auth_failed", actor, ip, "method="+method)

	cfg := s.config()
	if cfg == nil || !cfg.Security.BruteForce.Enabled || ip == "" {
		return
	}
	maxAttempts := cfg.Security.BruteForce.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	winSec := cfg.Security.BruteForce.WindowSeconds
	if winSec <= 0 {
		winSec = 60
	}
	banSec := cfg.Security.BruteForce.BanSeconds
	if banSec <= 0 {
		banSec = 300
	}

	now := time.Now()
	cutoff := now.Add(-time.Duration(winSec) * time.Second)

	s.secMu.Lock()
	if s.authFailures == nil {
		s.authFailures = make(map[string][]time.Time)
	}
	if s.bannedUntil == nil {
		s.bannedUntil = make(map[string]time.Time)
	}
	hist := s.authFailures[ip]
	kept := hist[:0]
	for _, ts := range hist {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	s.authFailures[ip] = kept
	shouldBan := len(kept) >= maxAttempts
	if shouldBan {
		s.bannedUntil[ip] = now.Add(time.Duration(banSec) * time.Second)
		delete(s.authFailures, ip)
	}
	s.secMu.Unlock()

	if shouldBan {
		s.log.Warn().Str("ip", ip).Str("actor", actor).Int("ban_seconds", banSec).Msg("source IP banned due to auth failures")
		s.auditEvent("brute_force_banned", actor, ip, "attempts_exceeded")
	}
}

func (s *Server) clearAuthFailures(m sipMsg) {
	ip := sourceIP(m.addr)
	if ip == "" {
		return
	}
	s.secMu.Lock()
	if s.authFailures != nil {
		delete(s.authFailures, ip)
	}
	s.secMu.Unlock()
}

// checkSRTP validates that an INVITE offering audio includes SRTP when
// security.enforce_srtp is enabled (GOBELISK-62).
func (s *Server) checkSRTP(m sipMsg) bool {
	cfg := s.config()
	if cfg == nil || !cfg.Security.EnforceSRTP || m.msg == nil {
		return true
	}
	body := m.msg.Body
	if !strings.Contains(body, "m=audio") {
		return true
	}
	hasSAVP := strings.Contains(body, "RTP/SAVP") || strings.Contains(body, "UDP/TLS/RTP/SAVP")
	hasCrypto := strings.Contains(body, "a=crypto:")
	if hasSAVP || hasCrypto {
		return true
	}
	from := userFromURI(getHeader(m.msg, "From"))
	s.auditEvent("srtp_rejected", from, sourceIP(m.addr), "plain RTP offer rejected")
	s.log.Warn().Str("from", from).Str("source", sourceIP(m.addr)).Msg("INVITE rejected: SRTP required")
	m.respond(buildResponse(m.msg, 488, "Not Acceptable Here", nil, ""))
	return false
}

type auditEntry struct {
	Timestamp string `json:"timestamp"`
	Event     string `json:"event"`
	Actor     string `json:"actor,omitempty"`
	Source    string `json:"source,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// auditEvent appends a structured JSON line to security.audit_log_path when
// configured (GOBELISK-62).
func (s *Server) auditEvent(event, actor, source, detail string) {
	cfg := s.config()
	if cfg == nil || strings.TrimSpace(cfg.Security.AuditLogPath) == "" {
		return
	}
	path := cfg.Security.AuditLogPath
	rec := auditEntry{
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Event:     event,
		Actor:     actor,
		Source:    source,
		Detail:    detail,
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	line = append(line, '\n')

	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0755)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		s.log.Warn().Err(err).Str("path", path).Msg("failed to write security audit log")
		return
	}
	defer f.Close()
	_, _ = f.Write(line)
}
