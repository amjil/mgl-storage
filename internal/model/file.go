package model

import (
	"time"

	"github.com/google/uuid"
)

const (
	VisibilityPrivate = "private"
	VisibilityPublic  = "public"

	StatusActive       = "active"
	StatusDeleting     = "deleting"
	StatusDeleteFailed = "delete_failed"
	StatusDeleted      = "deleted"
)

type File struct {
	ID           uuid.UUID  `json:"id"`
	OwnerID      uuid.UUID  `json:"-"`
	AppName      string     `json:"-"`
	ObjectKey    string     `json:"-"`
	OriginalName string     `json:"original_name"`
	MimeType     string     `json:"mime_type"`
	FileSize     int64      `json:"file_size"`
	SHA256       string     `json:"sha256"`
	Visibility   string     `json:"visibility"`
	Status       string     `json:"-"`
	CreatedAt    time.Time  `json:"created_at"`
	DeletedAt    *time.Time `json:"-"`
}
