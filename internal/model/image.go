package model

import (
	"time"

	"github.com/google/uuid"
)

type Image struct {
	ID         uuid.UUID  `json:"id"`
	OwnerID    uuid.UUID  `json:"-"`
	AppName    string     `json:"-"`
	Visibility string     `json:"visibility"`
	Status     string     `json:"-"`
	Width      int        `json:"width"`
	Height     int        `json:"height"`
	CreatedAt  time.Time  `json:"created_at"`
	DeletedAt  *time.Time `json:"-"`
}
