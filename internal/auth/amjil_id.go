package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	ErrUnauthenticated = errors.New("unauthenticated")
	ErrAuthUnavailable = errors.New("auth service unavailable")
)

type Identity struct {
	UserID      uuid.UUID
	AllowedApps []string
	IsAdmin     bool
}

type Verifier interface {
	Verify(ctx context.Context, token string) (*Identity, error)
}

type identityContextKey struct{}

func WithIdentity(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, identityContextKey{}, id)
}

func FromContext(ctx context.Context) (*Identity, bool) {
	id, ok := ctx.Value(identityContextKey{}).(*Identity)
	return id, ok && id != nil
}

type AmjilIDConfig struct {
	BaseURL      string
	JWKSURL      string
	ClientID     string
	ClientSecret string
	// ClientAppMap 将 OAuth client_id 映射为业务 app_name（xamt/nomio/...）。
	// mgl-id 标准 introspection 返回 client_id，不直接返回 apps。
	ClientAppMap map[string]string
	Timeout      time.Duration
}

type AmjilIDVerifier struct {
	cfg    AmjilIDConfig
	client *http.Client
}

func NewAmjilIDVerifier(cfg AmjilIDConfig) *AmjilIDVerifier {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &AmjilIDVerifier{
		cfg: cfg,
		client: &http.Client{
			Timeout: timeout,
		},
	}
}

// introspectResponse 对齐 mgl-id Boruta introspection 字段，并保留可选扩展字段以便后续演进。
// 已确认线上/本机协议（mgl-id）：
//   POST {base}/oauth/introspect
//   active, client_id, username, scope, sub, iss, exp, iat
type introspectResponse struct {
	Active   bool     `json:"active"`
	Sub      string   `json:"sub"`
	ClientID string   `json:"client_id"`
	Scope    string   `json:"scope"`
	Username string   `json:"username"`
	Iss      string   `json:"iss"`
	Exp      int64    `json:"exp"`
	Iat      int64    `json:"iat"`
	Apps     []string `json:"apps"`
	App      string   `json:"app"`
	IsAdmin  bool     `json:"is_admin"`
}

// Verify 调用 Amjil ID OAuth2 Token Introspection 校验 Access Token。
// Access Token 为不透明令牌，需 introspection；JWKS 仅用于 ID Token 验签，不适用于此路径。
func (v *AmjilIDVerifier) Verify(ctx context.Context, token string) (*Identity, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, ErrUnauthenticated
	}

	form := url.Values{}
	form.Set("token", token)

	endpoint := strings.TrimRight(v.cfg.BaseURL, "/") + "/oauth/introspect"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("%w: build request failed", ErrAuthUnavailable)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if v.cfg.ClientID != "" {
		req.SetBasicAuth(v.cfg.ClientID, v.cfg.ClientSecret)
	}

	resp, err := v.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAuthUnavailable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrUnauthenticated
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrAuthUnavailable, resp.StatusCode)
	}

	var payload introspectResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("%w: decode failed", ErrAuthUnavailable)
	}
	if !payload.Active || payload.Sub == "" {
		return nil, ErrUnauthenticated
	}

	userID, err := uuid.Parse(payload.Sub)
	if err != nil {
		return nil, ErrUnauthenticated
	}

	allowedApps := make([]string, 0, len(payload.Apps)+2)
	seen := make(map[string]struct{})
	addApp := func(app string) {
		app = strings.ToLower(strings.TrimSpace(app))
		if app == "" {
			return
		}
		if _, exists := seen[app]; !exists {
			seen[app] = struct{}{}
			allowedApps = append(allowedApps, app)
		}
	}
	for _, app := range payload.Apps {
		addApp(app)
	}
	addApp(payload.App)
	if mapped, ok := v.cfg.ClientAppMap[strings.TrimSpace(payload.ClientID)]; ok {
		addApp(mapped)
	}

	return &Identity{
		UserID:      userID,
		AllowedApps: allowedApps,
		IsAdmin:     payload.IsAdmin,
	}, nil
}
