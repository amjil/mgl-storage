package events

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	busclient "github.com/amjil/mgl-event-bus/pkg/client"
	"github.com/amjil/mgl-event-bus/pkg/consumer"
	"github.com/amjil/mgl-event-bus/pkg/event"
	"github.com/amjil/mgl-event-bus/pkg/idempotency"
	"github.com/amjil/mgl-event-bus/pkg/outbox"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mgl-storage/internal/repository"
)

const (
	ServiceName               = "mgl-storage"
	SubjectObjectDeleted      = "mgl.storage.object.deleted"
	messagingRefsConsumerName = "mgl-storage_messaging_refs"
)

type attachmentRef struct {
	AttachmentID uuid.UUID `json:"attachment_id"`
	ResourceType string    `json:"resource_type"`
	ObjectID     uuid.UUID `json:"object_id"`
}

type messagingAttachmentEvent struct {
	MessageID   uuid.UUID       `json:"message_id"`
	Attachments []attachmentRef `json:"attachments"`
}

type Notifier interface {
	Notify()
}

type Publisher struct {
	store    *outbox.Store
	notifier Notifier
}

func NewPublisher(store *outbox.Store, notifier Notifier) *Publisher {
	return &Publisher{store: store, notifier: notifier}
}

// EnqueueObjectDeleted writes mgl.storage.object.deleted to outbox_events.
func (p *Publisher) EnqueueObjectDeleted(
	ctx context.Context,
	q outbox.DBTX,
	resourceType string,
	objectID, ownerID uuid.UUID,
	appName string,
) error {
	if p == nil || p.store == nil {
		return nil
	}
	evt, err := event.New(SubjectObjectDeleted, ServiceName, 1, map[string]any{
		"resource_type": resourceType,
		"object_id":     objectID,
		"owner_id":      ownerID,
		"app_name":      appName,
		"deleted_at":    time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return err
	}
	return p.store.Insert(ctx, q, evt)
}

func (p *Publisher) Notify() {
	if p != nil && p.notifier != nil {
		p.notifier.Notify()
	}
}

// RegisterConsumers subscribes mgl-storage to MGL_MESSAGING attachment lifecycle events.
func RegisterConsumers(
	ctx context.Context,
	bus *busclient.Client,
	pool *pgxpool.Pool,
	refRepo *repository.ObjectRefRepository,
	logger *slog.Logger,
) error {
	idemStore := idempotency.NewStore(pool)

	handler := idempotency.NewTransactionalHandler(
		idemStore,
		messagingRefsConsumerName,
		logger,
		func(ctx context.Context, tx pgx.Tx, evt event.Event) error {
			var data messagingAttachmentEvent
			if err := evt.UnmarshalData(&data); err != nil {
				return fmt.Errorf("%w: unmarshal messaging event: %v", consumer.ErrPermanent, err)
			}
			if len(data.Attachments) == 0 {
				return nil
			}

			for _, att := range data.Attachments {
				if att.AttachmentID == uuid.Nil || att.ObjectID == uuid.Nil {
					continue
				}
				if att.ResourceType != "file" && att.ResourceType != "image" {
					continue
				}

				switch evt.Type {
				case "mgl.messaging.message.created":
					if err := refRepo.AcquireTx(ctx, tx, "messaging", att.AttachmentID.String(), att.ResourceType, att.ObjectID); err != nil {
						return err
					}
				case "mgl.messaging.message.deleted":
					scheduled, err := refRepo.ReleaseAndScheduleCleanupTx(ctx, tx, "messaging", att.AttachmentID.String(), att.ResourceType, att.ObjectID)
					if err != nil {
						return err
					}
					if scheduled {
						logger.Info("object scheduled for cleanup after ref count reached zero",
							"resource_type", att.ResourceType,
							"object_id", att.ObjectID,
							"message_id", data.MessageID,
						)
					}
				}
			}
			return nil
		},
	)

	_, err := bus.SubscribeDurable(ctx, consumer.Config{
		Stream:      "MGL_MESSAGING",
		DurableName: messagingRefsConsumerName,
		FilterSubjects: []string{
			"mgl.messaging.message.created",
			"mgl.messaging.message.deleted",
		},
		Concurrency: 4,
	}, handler)
	return err
}

const identityDeletedConsumerName = "mgl-storage_identity_deleted"

type userDeletedEvent struct {
	UserID uuid.UUID `json:"user_id"`
}

// RegisterIdentityConsumer subscribes mgl-storage to mgl.identity.user.deleted for account purge cleanup.
func RegisterIdentityConsumer(
	ctx context.Context,
	bus *busclient.Client,
	pool *pgxpool.Pool,
	refRepo *repository.ObjectRefRepository,
	pub *Publisher,
	keepReferenced bool,
	logger *slog.Logger,
) error {
	idemStore := idempotency.NewStore(pool)

	handler := idempotency.NewTransactionalHandler(
		idemStore,
		identityDeletedConsumerName,
		logger,
		func(ctx context.Context, tx pgx.Tx, evt event.Event) error {
			var data userDeletedEvent
			if err := evt.UnmarshalData(&data); err != nil {
				return fmt.Errorf("%w: unmarshal user.deleted: %v", consumer.ErrPermanent, err)
			}
			if data.UserID == uuid.Nil {
				return fmt.Errorf("%w: missing user_id", consumer.ErrPermanent)
			}

			purged, err := refRepo.ScheduleUserPurgeTx(ctx, tx, data.UserID, keepReferenced)
			if err != nil {
				return err
			}

			// If referenced objects were also purged, notify downstream apps via Outbox.
			if !keepReferenced && pub != nil {
				for _, obj := range purged {
					if err := pub.EnqueueObjectDeleted(ctx, tx, obj.ResourceType, obj.ObjectID, data.UserID, obj.AppName); err != nil {
						return err
					}
				}
			}

			if len(purged) > 0 {
				logger.Info("scheduled user objects for cleanup after account purge",
					"user_id", data.UserID,
					"objects_count", len(purged),
					"keep_referenced", keepReferenced,
				)
			}
			return nil
		},
	)

	_, err := bus.SubscribeDurable(ctx, consumer.Config{
		Stream:         "MGL_IDENTITY",
		DurableName:    identityDeletedConsumerName,
		FilterSubjects: []string{"mgl.identity.user.deleted"},
		Concurrency:    2,
	}, handler)
	return err
}
