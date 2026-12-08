package model

import (
	"time"

	"github.com/google/uuid"
)

const (
	VariantOriginal  = "original"
	VariantMedium    = "medium"
	VariantThumbnail = "thumbnail"
)

type ImageVariant struct {
	ID          uuid.UUID `json:"-"`
	ImageID     uuid.UUID `json:"-"`
	VariantType string    `json:"variant_type"`
	ObjectKey   string    `json:"-"`
	MimeType    string    `json:"mime_type"`
	FileSize    int64     `json:"file_size"`
	Width       int       `json:"width"`
	Height      int       `json:"height"`
	SHA256      string    `json:"-"`
	Status      string    `json:"-"`
	CreatedAt   time.Time `json:"created_at"`
}
