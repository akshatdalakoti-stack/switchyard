package database_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/akshatdalakoti-stack/switchyard/internal/database"
	"github.com/akshatdalakoti-stack/switchyard/internal/logger"
	"github.com/akshatdalakoti-stack/switchyard/internal/testutil/testdb"
	"github.com/akshatdalakoti-stack/switchyard/migrations"
)

func TestMigrateIsIdempotent(t *testing.T) {
	t.Parallel()
	pool, _ := testdb.NewWithSchema(t, false)
	ctx := context.Background()

	first, err := database.Migrate(ctx, pool, migrations.FS, logger.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if first == 0 {
		t.Fatal("expected migrations to be applied to an empty schema")
	}
	second, err := database.Migrate(ctx, pool, migrations.FS, logger.Discard())
	if err != nil || second != 0 {
		t.Fatalf("second run applied %d (err %v), want 0", second, err)
	}
}

// Several instances booting at once: the advisory lock makes them take turns,
// so every migration is applied exactly once and none of them fail.
func TestConcurrentMigrateAppliesOnce(t *testing.T) {
	t.Parallel()
	pool, _ := testdb.NewWithSchema(t, false)

	var total atomic.Int32
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := database.Migrate(context.Background(), pool, migrations.FS, logger.Discard())
			if err != nil {
				t.Error(err)
			}
			total.Add(int32(n))
		}()
	}
	wg.Wait()

	files, _ := migrations.FS.ReadDir(".")
	if int(total.Load()) != len(files) {
		t.Fatalf("applied %d migrations in total across instances, want %d", total.Load(), len(files))
	}
}

func TestMigrateDetectsEditedMigration(t *testing.T) {
	t.Parallel()
	pool, _ := testdb.NewWithSchema(t, false)
	ctx := context.Background()

	v1 := fstest.MapFS{"0001_demo.sql": {Data: []byte("CREATE TABLE demo (id INT);")}}
	if _, err := database.Migrate(ctx, pool, v1, logger.Discard()); err != nil {
		t.Fatal(err)
	}

	edited := fstest.MapFS{"0001_demo.sql": {Data: []byte("CREATE TABLE demo (id BIGINT);")}}
	_, err := database.Migrate(ctx, pool, edited, logger.Discard())
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("want checksum mismatch error, got %v", err)
	}
}

func TestFailedMigrationLeavesNoPartialState(t *testing.T) {
	t.Parallel()
	pool, _ := testdb.NewWithSchema(t, false)
	ctx := context.Background()

	broken := fstest.MapFS{"0001_broken.sql": {Data: []byte("CREATE TABLE half_done (id INT); SELECT * FROM missing_table;")}}
	if _, err := database.Migrate(ctx, pool, broken, logger.Discard()); err == nil {
		t.Fatal("expected the broken migration to fail")
	}

	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('half_done') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("a failed migration left a table behind; migrations must be transactional")
	}
}

func TestMigrateRejectsBadFileNames(t *testing.T) {
	t.Parallel()
	pool, _ := testdb.NewWithSchema(t, false)

	bad := fstest.MapFS{"create_things.sql": {Data: []byte("SELECT 1;")}}
	if _, err := database.Migrate(context.Background(), pool, bad, logger.Discard()); err == nil {
		t.Fatal("expected an error for a migration without a version prefix")
	}
}
