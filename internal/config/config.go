// Package config holds the minimal configuration types the provider layer
// needs plus the daemon's data directory. Trimmed from agent-as-a-service:
// anywhere only needs per-provider settings, not the full SaaS config tree.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// ProviderConfig configures a single agent backend (claude-code, codex, ...).
type ProviderConfig struct {
	Enabled bool              `yaml:"enabled"`
	Binary  string            `yaml:"binary"`
	Env     map[string]string `yaml:"env"`
}

// DefaultDir returns ~/.anywhere, the daemon's data directory.
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".anywhere"), nil
}

// Token loads the persistent pairing token (~/.anywhere/token), creating one on
// first use. The phone learns it by scanning the pairing QR; it is the auth
// secret for all phone-facing connections.
func Token() (string, error) {
	dir, err := DefaultDir()
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, "token")
	if b, err := os.ReadFile(p); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			return s, nil
		}
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(buf)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(p, []byte(tok), 0o600); err != nil {
		return "", err
	}
	return tok, nil
}

// LANIP returns the machine's primary private IPv4 (for the pairing QR), or
// 127.0.0.1 if none is found.
func LANIP() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "127.0.0.1"
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() {
			continue
		}
		if ip4 := ipnet.IP.To4(); ip4 != nil && ip4.IsPrivate() {
			return ip4.String()
		}
	}
	return "127.0.0.1"
}

// TailscaleIP returns the machine's Tailscale IPv4 (100.64.0.0/10 CGNAT range),
// which is reachable from any other device on the same tailnet — including over
// cellular — without port-forwarding. Returns "" if Tailscale isn't up.
func TailscaleIP() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if ip4 := ipnet.IP.To4(); ip4 != nil && ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return ip4.String()
		}
	}
	return ""
}

// LANIP6 returns the machine's primary LAN-reachable IPv6 — a ULA (fc00::/7)
// or global address — for the pairing QR, skipping loopback and link-local
// (fe80::, which a phone can't reach without a zone id). Returns "" if none.
func LANIP6() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	var fallback string
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipnet.IP
		if ip.To4() != nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			continue
		}
		// Prefer a ULA (fd00::/8) — that's what a same-LAN phone gets via SLAAC.
		if len(ip) == net.IPv6len && ip[0] == 0xfd {
			return ip.String()
		}
		if fallback == "" {
			fallback = ip.String()
		}
	}
	return fallback
}
