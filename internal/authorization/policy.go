package authorization

import (
	"errors"
	"strings"

	"mgl-storage/internal/auth"
	"mgl-storage/internal/model"
)

var (
	ErrForbidden  = errors.New("forbidden")
	ErrInvalidApp = errors.New("invalid or unauthorized app")
)

var validApps = map[string]struct{}{
	"xamt":  {},
	"nomio": {},
	"notes": {},
	"dict":  {},
}

type Policy struct{}

func NewPolicy() *Policy {
	return &Policy{}
}

// ResolveApp 根据服务端已认证的 Identity 与可选的客户端提示确定合法 app_name。
func (p *Policy) ResolveApp(id *auth.Identity, requestedApp string) (string, error) {
	if id == nil {
		return "", ErrForbidden
	}

	reqApp := strings.ToLower(strings.TrimSpace(requestedApp))

	// 客户端未显式指定时，仅当 Token 绑定唯一合法应用时自动采用
	if reqApp == "" {
		if len(id.AllowedApps) == 1 {
			candidate := strings.ToLower(strings.TrimSpace(id.AllowedApps[0]))
			if _, ok := validApps[candidate]; ok {
				return candidate, nil
			}
		}
		return "", ErrInvalidApp
	}

	if _, ok := validApps[reqApp]; !ok {
		return "", ErrInvalidApp
	}

	for _, allowed := range id.AllowedApps {
		if strings.EqualFold(allowed, reqApp) {
			return reqApp, nil
		}
	}
	return "", ErrForbidden
}

func (p *Policy) CanReadFile(id *auth.Identity, appName string, f *model.File) error {
	if id == nil || f == nil {
		return ErrForbidden
	}
	// Phase 1 普通文件固定为 private，且严格按 app_name 隔离
	if f.AppName != appName {
		return ErrForbidden
	}
	if f.OwnerID == id.UserID || id.IsAdmin {
		return nil
	}
	return ErrForbidden
}

func (p *Policy) CanDeleteFile(id *auth.Identity, appName string, f *model.File) error {
	if id == nil || f == nil {
		return ErrForbidden
	}
	if f.AppName != appName {
		return ErrForbidden
	}
	if f.OwnerID == id.UserID || id.IsAdmin {
		return nil
	}
	return ErrForbidden
}
