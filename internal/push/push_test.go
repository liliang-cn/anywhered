package push

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDeviceStorePersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push-devices.json")
	s, err := LoadDeviceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Add("tokA")
	_ = s.Add("tokB")
	_ = s.Remove("tokA")

	s2, err := LoadDeviceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	list := s2.List()
	if len(list) != 1 || list[0] != "tokB" {
		t.Fatalf("unexpected persisted tokens: %v", list)
	}
}

func TestNotifyNoopWithoutAPNS(t *testing.T) {
	s, err := NewFromEnv(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = s.AddToken("tok")
	s.Notify("title", "body", nil) // must not panic / must be a no-op
}

func TestBuildPayload(t *testing.T) {
	raw := buildPayload("标题", "正文", map[string]string{"run_id": "r1"})
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	aps, _ := m["aps"].(map[string]any)
	alert, _ := aps["alert"].(map[string]any)
	if alert["title"] != "标题" || alert["body"] != "正文" {
		t.Fatalf("bad alert: %v", aps)
	}
	if m["run_id"] != "r1" {
		t.Fatalf("custom data missing: %v", m)
	}
}

func TestBearerProducesES256JWT(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	s := &Sender{apns: &apnsConfig{key: key, keyID: "KID123", teamID: "TEAM123"}}
	jwt, err := s.bearer()
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt should have 3 parts, got %d", len(parts))
	}
	hdr, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	var h map[string]string
	_ = json.Unmarshal(hdr, &h)
	if h["alg"] != "ES256" || h["kid"] != "KID123" {
		t.Fatalf("bad header: %v", h)
	}
	// signature is r||s = 64 bytes
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		t.Fatalf("bad signature len=%d err=%v", len(sig), err)
	}
	// cached on second call
	jwt2, _ := s.bearer()
	if jwt2 != jwt {
		t.Fatal("bearer should cache within the rotation window")
	}
	_ = time.Now
}
