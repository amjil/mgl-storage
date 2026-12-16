package grant

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	ResourceFile  = "file"
	ResourceImage = "image"
	Audience      = "mgl-storage"
)

var (
	ErrInvalidGrant  = errors.New("invalid or expired grant token")
	ErrGrantDisabled = errors.New("grant verification is not configured")
)

type Claims struct {
	Issuer       string    `json:"iss"`
	Audience     string    `json:"aud"`
	ResourceType string    `json:"res_type"`
	ObjectID     uuid.UUID `json:"obj_id"`
	ViewerID     uuid.UUID `json:"sub"`
	ExpiresAt    int64     `json:"exp"`
}

type Verifier struct {
	secret []byte
	nowFn  func() time.Time
}

func NewVerifier(secret string) *Verifier {
	return &Verifier{
		secret: []byte(strings.TrimSpace(secret)),
		nowFn:  func() time.Time { return time.Now().UTC() },
	}
}

func (v *Verifier) Enabled() bool {
	return v != nil && len(v.secret) > 0
}

// Verify validates signature, expiration, audience, resource type, and target object ID.
func (v *Verifier) Verify(token, expectedResourceType string, expectedObjectID uuid.UUID) (*Claims, error) {
	if !v.Enabled() {
		return nil, ErrGrantDisabled
	}

	payloadB64, sigB64, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || payloadB64 == "" || sigB64 == "" {
		return nil, ErrInvalidGrant
	}

	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return nil, ErrInvalidGrant
	}

	mac := hmac.New(sha256.New, v.secret)
	_, _ = mac.Write([]byte(payloadB64))
	wantSig := mac.Sum(nil)
	if !hmac.Equal(gotSig, wantSig) {
		return nil, ErrInvalidGrant
	}

	rawPayload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return nil, ErrInvalidGrant
	}

	var claims Claims
	if err := json.Unmarshal(rawPayload, &claims); err != nil {
		return nil, ErrInvalidGrant
	}

	if claims.Audience != Audience {
		return nil, ErrInvalidGrant
	}
	if claims.ExpiresAt <= v.nowFn().Unix() {
		return nil, ErrInvalidGrant
	}
	if claims.ResourceType != expectedResourceType || claims.ObjectID != expectedObjectID {
		return nil, ErrInvalidGrant
	}

	return &claims, nil
}

type grantContextKey struct{}

func WithClaims(ctx context.Context, c *Claims) context.Context {
	return context.WithValue(ctx, grantContextKey{}, c)
}

func FromContext(ctx context.Context) (*Claims, bool) {
	c, ok := ctx.Value(grantContextKey{}).(*Claims)
	return c, ok && c != nil
}
