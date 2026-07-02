// Package push delivers APNs notifications so the operator's phone is alerted
// when a run finishes or an agent needs approval, even with the app
// backgrounded. Token-based auth (ES256 JWT signed with a .p8 key) over
// HTTP/2, no third-party deps.
//
// The device-token registry always works. Actual sending is gated on APNs
// config (ANYWHERE_APNS_* env): without it, Notify is a no-op so the daemon
// runs fine before the iOS app / Apple credentials exist.
package push

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type apnsConfig struct {
	key      *ecdsa.PrivateKey
	keyID    string
	teamID   string
	bundleID string
	host     string
}

// Sender owns the device-token registry and (optionally) the APNs sender.
type Sender struct {
	store  *DeviceStore
	apns   *apnsConfig // nil = sending disabled
	client *http.Client

	mu        sync.Mutex
	jwt       string
	jwtIssued time.Time
}

// NewFromEnv always returns a usable Sender (token registry works). APNs
// sending is enabled only when ANYWHERE_APNS_KEY_PATH/KEY_ID/TEAM_ID/BUNDLE_ID
// are all set; otherwise Notify is a no-op.
func NewFromEnv(dir string) (*Sender, error) {
	ds, err := LoadDeviceStore(filepath.Join(dir, "push-devices.json"))
	if err != nil {
		return nil, err
	}
	s := &Sender{store: ds, client: &http.Client{Timeout: 10 * time.Second}}
	if a := loadAPNSFromEnv(); a != nil {
		s.apns = a
		slog.Info("push: apns sending enabled", "bundle", a.bundleID)
	}
	return s, nil
}

func loadAPNSFromEnv() *apnsConfig {
	keyPath := os.Getenv("ANYWHERE_APNS_KEY_PATH")
	keyID := os.Getenv("ANYWHERE_APNS_KEY_ID")
	teamID := os.Getenv("ANYWHERE_APNS_TEAM_ID")
	bundleID := os.Getenv("ANYWHERE_APNS_BUNDLE_ID")
	if keyPath == "" || keyID == "" || teamID == "" || bundleID == "" {
		return nil
	}
	key, err := loadP8(keyPath)
	if err != nil {
		slog.Warn("push: apns key load failed; sending disabled", "err", err)
		return nil
	}
	host := "https://api.push.apple.com"
	if strings.EqualFold(os.Getenv("ANYWHERE_APNS_SANDBOX"), "true") {
		host = "https://api.sandbox.push.apple.com"
	}
	return &apnsConfig{key: key, keyID: keyID, teamID: teamID, bundleID: bundleID, host: host}
}

func loadP8(path string) (*ecdsa.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errNotPEM
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errNotEC
	}
	return key, nil
}

// AddToken registers a device's APNs token (from the app at startup).
func (s *Sender) AddToken(token string) error {
	if s == nil || token == "" {
		return nil
	}
	return s.store.Add(token)
}

// Tokens returns the registered device tokens (nil-safe).
func (s *Sender) Tokens() []string {
	if s == nil {
		return nil
	}
	return s.store.List()
}

// Notify sends an alert to every registered device. Non-blocking and nil-safe;
// a no-op when APNs is not configured. Dead tokens (410/BadDeviceToken) are
// pruned.
func (s *Sender) Notify(title, body string, data map[string]string) {
	if s == nil || s.apns == nil {
		return
	}
	tokens := s.store.List()
	if len(tokens) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, t := range tokens {
			if dead, err := s.send(ctx, t, title, body, data); err != nil {
				slog.Warn("push: send failed", "err", err)
			} else if dead {
				_ = s.store.Remove(t)
			}
		}
	}()
}

// send delivers one alert; returns dead=true if APNs reports the token is gone.
func (s *Sender) send(ctx context.Context, token, title, body string, data map[string]string) (bool, error) {
	payload := buildPayload(title, body, data)
	jwt, err := s.bearer()
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.apns.host+"/3/device/"+token, bytes.NewReader(payload))
	if err != nil {
		return false, err
	}
	req.Header.Set("authorization", "bearer "+jwt)
	req.Header.Set("apns-topic", s.apns.bundleID)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("content-type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return false, nil
	}
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	dead := resp.StatusCode == http.StatusGone || bytes.Contains(rb, []byte("BadDeviceToken"))
	return dead, &apnsError{status: resp.StatusCode, body: string(rb)}
}

// buildPayload assembles the APNs JSON body. Exported-ish for testing.
func buildPayload(title, body string, data map[string]string) []byte {
	aps := map[string]any{
		"alert": map[string]string{"title": title, "body": body},
		"sound": "default",
	}
	payload := map[string]any{"aps": aps}
	for k, v := range data {
		payload[k] = v
	}
	buf, _ := json.Marshal(payload)
	return buf
}
