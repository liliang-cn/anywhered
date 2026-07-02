package push

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var (
	errNotPEM = errors.New("apns key is not PEM")
	errNotEC  = errors.New("apns key is not an EC private key")
)

type apnsError struct {
	status int
	body   string
}

func (e *apnsError) Error() string {
	return fmt.Sprintf("apns status %d: %s", e.status, e.body)
}

func b64url(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// bearer returns a cached APNs provider JWT, minting a fresh one every ~50 min
// (Apple requires rotation within an hour). ES256 over {header}.{claims}.
func (s *Sender) bearer() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jwt != "" && time.Since(s.jwtIssued) < 50*time.Minute {
		return s.jwt, nil
	}
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": s.apns.keyID, "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{"iss": s.apns.teamID, "iat": time.Now().Unix()})
	signingInput := b64url(header) + "." + b64url(claims)

	digest := sha256.Sum256([]byte(signingInput))
	r, ss, err := ecdsa.Sign(rand.Reader, s.apns.key, digest[:])
	if err != nil {
		return "", err
	}
	// ES256 signature is r||s, each left-padded to 32 bytes.
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	ss.FillBytes(sig[32:])

	jwt := signingInput + "." + b64url(sig)
	s.jwt = jwt
	s.jwtIssued = time.Now()
	return jwt, nil
}
