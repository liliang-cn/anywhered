// Package usage fetches account rate-limit utilization for the coding agents:
//   - Claude  (Anthropic OAuth usage API; Pro/Max logins)
//   - Codex   (ChatGPT/OpenAI usage API via the codex CLI's stored OAuth token)
//
// Both reuse the CLIs' own stored credentials, so they only work for OAuth
// (subscription) logins, not raw API-key users.
package usage

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// http11 forces HTTP/1.1 — chatgpt.com's edge 403s Go's default HTTP/2 client.
var http11 = &http.Client{
	Timeout:   12 * time.Second,
	Transport: &http.Transport{TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{}},
}

// Window is one rate-limit bucket. Utilization is 0–100 (percent used).
type Window struct {
	Utilization float64   `json:"utilization"`
	ResetsAt    time.Time `json:"resets_at"`
}

// Snapshot holds an agent's 5-hour + weekly windows.
type Snapshot struct {
	FiveHour  Window    `json:"five_hour"`
	SevenDay  Window    `json:"seven_day"`
	FetchedAt time.Time `json:"fetched_at"`
}

// Combined is the per-provider usage returned to clients.
type Combined struct {
	Claude *Snapshot `json:"claude,omitempty"`
	Codex  *Snapshot `json:"codex,omitempty"`
}

var (
	mu     sync.Mutex
	cached *Combined
	cuAt   time.Time
)

const cacheTTL = 60 * time.Second

// Get returns usage for all available agents, cached for 60s.
func Get() *Combined {
	mu.Lock()
	defer mu.Unlock()
	if cached != nil && time.Since(cuAt) < cacheTTL {
		return cached
	}
	c := &Combined{Claude: fetchClaude(), Codex: fetchCodex()}
	if c.Claude == nil && c.Codex == nil {
		return cached // keep any prior good data on total failure
	}
	cached, cuAt = c, time.Now()
	return c
}

func httpJSON(req *http.Request, out any) error {
	resp, err := (&http.Client{Timeout: 12 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return &httpError{resp.StatusCode}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type httpError struct{ code int }

func (e *httpError) Error() string { return "usage api http " + http.StatusText(e.code) }

// ---- Claude (Anthropic OAuth usage API) -----------------------------------

func fetchClaude() *Snapshot {
	token := claudeToken()
	if token == "" {
		return nil
	}
	req, _ := http.NewRequest("GET", "https://api.anthropic.com/api/oauth/usage", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("User-Agent", "claude-code/2.1")
	var raw struct {
		FiveHour windowJSON `json:"five_hour"`
		SevenDay windowJSON `json:"seven_day"`
	}
	if httpJSON(req, &raw) != nil {
		return nil
	}
	return &Snapshot{FiveHour: raw.FiveHour.toWindow(), SevenDay: raw.SevenDay.toWindow(), FetchedAt: time.Now()}
}

type windowJSON struct {
	Utilization float64 `json:"utilization"`
	ResetsAt    string  `json:"resets_at"`
}

func (w windowJSON) toWindow() Window {
	t, _ := time.Parse(time.RFC3339, w.ResetsAt)
	return Window{Utilization: w.Utilization, ResetsAt: t}
}

type creds struct {
	ClaudeAiOauth struct {
		AccessToken string `json:"accessToken"`
	} `json:"claudeAiOauth"`
}

func claudeToken() string {
	if out, err := exec.Command("security", "find-generic-password",
		"-s", "Claude Code-credentials", "-w").Output(); err == nil {
		var c creds
		if json.Unmarshal(out, &c) == nil && c.ClaudeAiOauth.AccessToken != "" {
			return c.ClaudeAiOauth.AccessToken
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(home, ".claude", ".credentials.json"))
	if err != nil {
		return ""
	}
	var c creds
	_ = json.Unmarshal(data, &c)
	return c.ClaudeAiOauth.AccessToken
}

// ---- Codex (ChatGPT/OpenAI usage API) -------------------------------------

const codexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"

func fetchCodex() *Snapshot {
	token, accountID := codexToken()
	if token == "" {
		return nil
	}
	req, _ := http.NewRequest("GET", "https://chatgpt.com/backend-api/codex/usage", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if accountID != "" {
		req.Header.Set("chatgpt-account-id", accountID)
	}
	// These exact headers (+ HTTP/1.1) are required or the edge returns 403.
	req.Header.Set("User-Agent", "codex_cli_rs/0.141.0")
	req.Header.Set("originator", "codex_cli_rs")
	req.Header.Set("Accept", "application/json")
	var raw struct {
		RateLimit struct {
			Primary   codexWindow `json:"primary_window"`
			Secondary codexWindow `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	resp, err := http11.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&raw) != nil {
		return nil
	}
	return &Snapshot{
		FiveHour:  raw.RateLimit.Primary.toWindow(),
		SevenDay:  raw.RateLimit.Secondary.toWindow(),
		FetchedAt: time.Now(),
	}
}

type codexWindow struct {
	UsedPercent float64 `json:"used_percent"`
	ResetAt     int64   `json:"reset_at"`
}

func (w codexWindow) toWindow() Window {
	var t time.Time
	if w.ResetAt > 0 {
		t = time.Unix(w.ResetAt, 0)
	}
	return Window{Utilization: w.UsedPercent, ResetsAt: t}
}

// codexToken refreshes the codex OAuth access token from the stored refresh
// token (the access token in auth.json is usually stale).
func codexToken() (token, accountID string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", ""
	}
	data, err := os.ReadFile(filepath.Join(home, ".codex", "auth.json"))
	if err != nil {
		return "", ""
	}
	var auth struct {
		Tokens struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			AccountID    string `json:"account_id"`
		} `json:"tokens"`
	}
	if json.Unmarshal(data, &auth) != nil || auth.Tokens.RefreshToken == "" {
		return "", ""
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {auth.Tokens.RefreshToken},
		"client_id":     {codexClientID},
		"scope":         {"openid profile email"},
	}
	req, _ := http.NewRequest("POST", "https://auth.openai.com/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var refreshed struct {
		AccessToken string `json:"access_token"`
	}
	if httpJSON(req, &refreshed) == nil && refreshed.AccessToken != "" {
		return refreshed.AccessToken, auth.Tokens.AccountID
	}
	return auth.Tokens.AccessToken, auth.Tokens.AccountID // fall back to stored
}
