package grant

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func signTestClaims(t *testing.T, secret string, c Claims) string {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payloadB64 + "." + sigB64
}

func TestVerifier_Verify(t *testing.T) {
	t.Parallel()

	const secret = "super-secret-grant-key-at-least-32-bytes"
	fixedNow := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	objID := uuid.New()
	viewerID := uuid.New()

	v := NewVerifier(secret)
	v.nowFn = func() time.Time { return fixedNow }

	validClaims := Claims{
		Issuer:       "mgl-messaging",
		Audience:     Audience,
		ResourceType: ResourceImage,
		ObjectID:     objID,
		ViewerID:     viewerID,
		ExpiresAt:    fixedNow.Add(120 * time.Second).Unix(),
	}
	validToken := signTestClaims(t, secret, validClaims)

	// 1. Valid token succeeds and returns matching claims.
	got, err := v.Verify(validToken, ResourceImage, objID)
	if err != nil {
		t.Fatalf("expected valid grant, got error: %v", err)
	}
	if got.ViewerID != viewerID || got.ObjectID != objID {
		t.Fatalf("unexpected claims: %+v", got)
	}

	// 2. Boundary and tamper cases must all fail with ErrInvalidGrant.
	cases := []struct {
		name     string
		token    string
		wantType string
		wantID   uuid.UUID
	}{
		{
			name:     "wrong resource type",
			token:    validToken,
			wantType: ResourceFile,
			wantID:   objID,
		},
		{
			name:     "wrong object id (IDOR attempt)",
			token:    validToken,
			wantType: ResourceImage,
			wantID:   uuid.New(),
		},
		{
			name:     "wrong signing secret",
			token:    signTestClaims(t, "wrong-secret", validClaims),
			wantType: ResourceImage,
			wantID:   objID,
		},
		{
			name: "expired token (exp == now)",
			token: signTestClaims(t, secret, Claims{
				Issuer:       "mgl-messaging",
				Audience:     Audience,
				ResourceType: ResourceImage,
				ObjectID:     objID,
				ViewerID:     viewerID,
				ExpiresAt:    fixedNow.Unix(),
			}),
			wantType: ResourceImage,
			wantID:   objID,
		},
		{
			name: "wrong audience",
			token: signTestClaims(t, secret, Claims{
				Issuer:       "mgl-messaging",
				Audience:     "other-service",
				ResourceType: ResourceImage,
				ObjectID:     objID,
				ViewerID:     viewerID,
				ExpiresAt:    fixedNow.Add(60 * time.Second).Unix(),
			}),
			wantType: ResourceImage,
			wantID:   objID,
		},
		{
			name:     "malformed token without dot",
			token:    "not-a-valid-token",
			wantType: ResourceImage,
			wantID:   objID,
		},
		{
			name:     "tampered payload bytes",
			token:    "e30." + validToken[len(validToken)-43:],
			wantType: ResourceImage,
			wantID:   objID,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := v.Verify(tc.token, tc.wantType, tc.wantID); !errors.Is(err, ErrInvalidGrant) {
				t.Fatalf("want ErrInvalidGrant, got %v", err)
			}
		})
	}

	// 3. Disabled verifier refuses all tokens.
	disabled := NewVerifier("")
	if _, err := disabled.Verify(validToken, ResourceImage, objID); !errors.Is(err, ErrGrantDisabled) {
		t.Fatalf("want ErrGrantDisabled, got %v", err)
	}
}
