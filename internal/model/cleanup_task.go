package model

import (
	"time"

	"github.com/google/uuid"
)

type CleanupTask struct {
	ID          uuid.UUID
	ObjectKey   string
	RetryCount  int
	NextRetryAt time.Time
	LastError   string
	CreatedAt   time.Time
}
