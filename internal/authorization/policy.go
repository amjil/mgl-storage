package authorization

import (
	"errors"
	"strings"

	"mgl-storage/internal/auth"
	"mgl-storage/internal/model"
)

var (
	ErrForbidden         = errors.New("forbidden")
	ErrInvalidApp        = errors.New("invalid or unauthorized app")
	ErrInvalidVisibility = errors.New("invalid visibility")
)

var validApps = map[string]struct{}{
	"xamt":    {},
	"zangila": {},
	"nomio":   {},
	"notes":   {},
	"dict":    {},
}

// Apps permitted by server-side policy to publish public images.
var publicImageApps = map[string]struct{}{
	"xamt":    {},
	"zangila": {},
	"nomio":   {},
	"dict":    {},
}

type Policy struct{}

func NewPolicy() *Policy {
	return &Policy{}
}

func (p *Policy) IsValidApp(appName string) bool {
	_, ok := validApps[strings.ToLower(strings.TrimSpace(appName))]
	return ok
}

// ResolveApp determines the authorized app_name from the verified identity and optional client hint.
func (p *Policy) ResolveApp(id *auth.Identity, requestedApp string) (string, error) {
	if id == nil {
		return "", ErrForbidden
	}

	reqApp := strings.ToLower(strings.TrimSpace(requestedApp))

	// Auto-select when the client omits X-App-Name and the token maps to a single valid app.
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

// ResolveImageVisibility enforces server-side visibility rules for image uploads.
func (p *Policy) ResolveImageVisibility(id *auth.Identity, appName string, requested string) (string, error) {
	if id == nil {
		return "", ErrForbidden
	}

	vis := strings.ToLower(strings.TrimSpace(requested))
	if vis == "" || vis == model.VisibilityPrivate {
		return model.VisibilityPrivate, nil
	}
	if vis != model.VisibilityPublic {
		return "", ErrInvalidVisibility
	}

	if id.IsAdmin {
		return model.VisibilityPublic, nil
	}
	if _, ok := publicImageApps[appName]; ok {
		return model.VisibilityPublic, nil
	}
	return "", ErrForbidden
}

func (p *Policy) CanReadFile(id *auth.Identity, appName string, f *model.File) error {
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

// CanReadImage checks read access to an active image; public images allow anonymous access.
func (p *Policy) CanReadImage(id *auth.Identity, appName string, img *model.Image) error {
	if img == nil {
		return ErrForbidden
	}
	if img.Visibility == model.VisibilityPublic {
		return nil
	}
	if id == nil {
		return auth.ErrUnauthenticated
	}
	if img.AppName != appName {
		return ErrForbidden
	}
	if img.OwnerID == id.UserID || id.IsAdmin {
		return nil
	}
	return ErrForbidden
}

func (p *Policy) CanDeleteImage(id *auth.Identity, appName string, img *model.Image) error {
	if id == nil || img == nil {
		return ErrForbidden
	}
	if img.AppName != appName {
		return ErrForbidden
	}
	if img.OwnerID == id.UserID || id.IsAdmin {
		return nil
	}
	return ErrForbidden
}
