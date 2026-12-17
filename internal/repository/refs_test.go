package repository

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func setupStorageTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping PostgreSQL ref repository test")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	t.Cleanup(pool.Close)

	for _, mig := range []string{"001_init.sql", "002_refs_and_event_bus.sql"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "migrations", mig))
		if err != nil {
			t.Fatalf("read migration %s: %v", mig, err)
		}
		if _, err := pool.Exec(ctx, string(raw)); err != nil {
			t.Fatalf("apply migration %s: %v", mig, err)
		}
	}

	if _, err := pool.Exec(ctx, `
		TRUNCATE TABLE
			storage_cleanup_tasks,
			storage_object_refs,
			storage_image_variants,
			storage_images,
			storage_files
		CASCADE
	`); err != nil {
		t.Fatalf("truncate tables: %v", err)
	}
	return pool
}

func seedTestFile(t *testing.T, pool *pgxpool.Pool, ownerID uuid.UUID, appName string) (uuid.UUID, string) {
	t.Helper()
	id := uuid.New()
	key := appName + "/files/2026/12/17/" + id.String()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO storage_files (
			id, owner_id, app_name, object_key, original_name,
			mime_type, file_size, sha256, visibility, status
		) VALUES ($1, $2, $3, $4, 'doc.pdf', 'application/pdf', 100, 'hash', 'private', 'active')
	`, id, ownerID, appName, key)
	if err != nil {
		t.Fatalf("seed file: %v", err)
	}
	return id, key
}

func TestObjectRefRepository_OutOfOrderAndMultiRef(t *testing.T) {
	pool := setupStorageTestDB(t)
	ctx := context.Background()
	refRepo := NewObjectRefRepository()
	ownerID := uuid.New()

	// Case 1: Out-of-order (Release arrives before Acquire) must NOT resurrect the reference.
	fileOO, keyOO := seedTestFile(t, pool, ownerID, "xamt")
	refID := uuid.NewString()

	tx1, _ := pool.Begin(ctx)
	scheduled, err := refRepo.ReleaseAndScheduleCleanupTx(ctx, tx1, "messaging", refID, "file", fileOO)
	if err != nil || !scheduled {
		t.Fatalf("out-of-order release: scheduled=%v err=%v", scheduled, err)
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("commit tx1: %v", err)
	}

	// Late Acquire arrives afterwards; ON CONFLICT DO NOTHING keeps status='released'.
	tx2, _ := pool.Begin(ctx)
	if err := refRepo.AcquireTx(ctx, tx2, "messaging", refID, "file", fileOO); err != nil {
		t.Fatalf("late acquire failed: %v", err)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("commit tx2: %v", err)
	}

	var refStatus, fileStatus string
	_ = pool.QueryRow(ctx, `SELECT status FROM storage_object_refs WHERE ref_source='messaging' AND ref_id=$1`, refID).Scan(&refStatus)
	_ = pool.QueryRow(ctx, `SELECT status FROM storage_files WHERE id=$1`, fileOO).Scan(&fileStatus)
	if refStatus != "released" || fileStatus != "deleting" {
		t.Fatalf("expected ref=released & file=deleting, got ref=%q file=%q", refStatus, fileStatus)
	}
	var cleanupCount int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM storage_cleanup_tasks WHERE object_key=$1`, keyOO).Scan(&cleanupCount)
	if cleanupCount != 1 {
		t.Fatalf("expected 1 cleanup task for %s, got %d", keyOO, cleanupCount)
	}

	// Case 2: Multiple references — cleanup only schedules when active refs drop to zero.
	fileMulti, _ := seedTestFile(t, pool, ownerID, "xamt")
	refA, refB := uuid.NewString(), uuid.NewString()

	for _, rID := range []string{refA, refB} {
		tx, _ := pool.Begin(ctx)
		if err := refRepo.AcquireTx(ctx, tx, "messaging", rID, "file", fileMulti); err != nil {
			t.Fatalf("acquire %s: %v", rID, err)
		}
		_ = tx.Commit(ctx)
	}

	// Release first ref -> still 1 active ref, must NOT schedule cleanup.
	txRel1, _ := pool.Begin(ctx)
	sched1, err := refRepo.ReleaseAndScheduleCleanupTx(ctx, txRel1, "messaging", refA, "file", fileMulti)
	if err != nil || sched1 {
		t.Fatalf("expected no cleanup while refB active; sched1=%v err=%v", sched1, err)
	}
	_ = txRel1.Commit(ctx)

	// Release second ref -> active refs == 0, must schedule cleanup.
	txRel2, _ := pool.Begin(ctx)
	sched2, err := refRepo.ReleaseAndScheduleCleanupTx(ctx, txRel2, "messaging", refB, "file", fileMulti)
	if err != nil || !sched2 {
		t.Fatalf("expected cleanup once last ref released; sched2=%v err=%v", sched2, err)
	}
	_ = txRel2.Commit(ctx)
}

func TestObjectRefRepository_ConcurrentReleaseRace(t *testing.T) {
	pool := setupStorageTestDB(t)
	ctx := context.Background()
	refRepo := NewObjectRefRepository()

	fileID, key := seedTestFile(t, pool, uuid.New(), "xamt")
	const n = 8
	refIDs := make([]string, n)
	for i := range n {
		refIDs[i] = uuid.NewString()
		tx, _ := pool.Begin(ctx)
		if err := refRepo.AcquireTx(ctx, tx, "messaging", refIDs[i], "file", fileID); err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		_ = tx.Commit(ctx)
	}

	// Release all references concurrently; row-level FOR UPDATE guarantees exactly one tx schedules cleanup.
	var wg sync.WaitGroup
	scheduledCh := make(chan bool, n)
	errCh := make(chan error, n)
	for _, rID := range refIDs {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			tx, err := pool.Begin(ctx)
			if err != nil {
				errCh <- err
				return
			}
			defer tx.Rollback(ctx)
			sched, err := refRepo.ReleaseAndScheduleCleanupTx(ctx, tx, "messaging", id, "file", fileID)
			if err != nil {
				errCh <- err
				return
			}
			if err := tx.Commit(ctx); err != nil {
				errCh <- err
				return
			}
			scheduledCh <- sched
		}(rID)
	}
	wg.Wait()
	close(scheduledCh)
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent release error: %v", err)
	}

	scheduledCount := 0
	for s := range scheduledCh {
		if s {
			scheduledCount++
		}
	}
	if scheduledCount != 1 {
		t.Fatalf("expected exactly 1 goroutine to schedule cleanup, got %d", scheduledCount)
	}

	var tasks int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM storage_cleanup_tasks WHERE object_key=$1`, key).Scan(&tasks)
	if tasks != 1 {
		t.Fatalf("expected 1 cleanup task row, got %d", tasks)
	}
}

func TestObjectRefRepository_ScheduleUserPurge(t *testing.T) {
	pool := setupStorageTestDB(t)
	ctx := context.Background()
	refRepo := NewObjectRefRepository()
	ownerID := uuid.New()

	unreferencedID, _ := seedTestFile(t, pool, ownerID, "xamt")
	referencedID, _ := seedTestFile(t, pool, ownerID, "xamt")

	txRef, _ := pool.Begin(ctx)
	_ = refRepo.AcquireTx(ctx, txRef, "messaging", uuid.NewString(), "file", referencedID)
	_ = txRef.Commit(ctx)

	// keepReferenced=true should only purge the unreferenced file.
	txPurge, _ := pool.Begin(ctx)
	purged, err := refRepo.ScheduleUserPurgeTx(ctx, txPurge, ownerID, true)
	if err != nil {
		t.Fatalf("ScheduleUserPurgeTx(keepReferenced=true): %v", err)
	}
	_ = txPurge.Commit(ctx)

	if len(purged) != 1 || purged[0].ObjectID != unreferencedID {
		t.Fatalf("expected only unreferenced file purged, got %+v", purged)
	}

	// keepReferenced=false should purge the remaining referenced file as well.
	txPurgeAll, _ := pool.Begin(ctx)
	purgedAll, err := refRepo.ScheduleUserPurgeTx(ctx, txPurgeAll, ownerID, false)
	if err != nil {
		t.Fatalf("ScheduleUserPurgeTx(keepReferenced=false): %v", err)
	}
	_ = txPurgeAll.Commit(ctx)

	if len(purgedAll) != 1 || purgedAll[0].ObjectID != referencedID {
		t.Fatalf("expected referenced file purged in strict mode, got %+v", purgedAll)
	}
}
