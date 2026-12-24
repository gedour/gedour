package db_test

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/gedour/gedour/pkg/db"
	"github.com/gedour/gedour/pkg/testpg"
)

// 023-AC22, 023-AC45: a stored credential gets no date, 14 days and no note, an account 14:30 and no zone; a row a pod of the
// previous version inserts gets the same. The down restores a schema the up applies to again.
func TestCredentialExpiryMigration(t *testing.T) {
	ctx := context.Background()
	pool, err := db.Connect(ctx, testpg.NewDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer func() { _ = sqlDB.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, os.DirFS("migrations"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 29); err != nil {
		t.Fatalf("up to 29: %v", err)
	}
	old := func(name string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `WITH u AS (INSERT INTO users (oidc_sub) VALUES ($1) RETURNING id)
			INSERT INTO credentials (id, owner_id, name, kind, secret_ciphertext, secret_nonce, key_version) SELECT gen_random_uuid(), id, $1, 'github_token', '\x00', '\x00', 1 FROM u`, name); err != nil {
			t.Fatal(err)
		}
	}
	old("before")
	for _, step := range []func() error{
		func() error { _, err := provider.UpTo(ctx, 31); return err },
		func() error { _, err := provider.DownTo(ctx, 29); return err },
		func() error { _, err := provider.UpTo(ctx, 31); return err },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	old("after")
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM credentials c JOIN users u ON u.id = c.owner_id WHERE c.expires_on IS NULL AND c.expiry_warn_days = 14 AND c.note = ''
		AND c.expiry_warned_at IS NULL AND c.expiry_notice_at IS NULL AND u.reminder_at = '14:30' AND u.reminder_tz IS NULL`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("%d rows with the defaults: %v", n, err)
	}
	for _, bad := range []string{`UPDATE credentials SET expiry_warn_days = 0`, `UPDATE credentials SET note = repeat('x', 1001)`, `UPDATE users SET reminder_at = '24:00'`} {
		if _, err := pool.Exec(ctx, bad); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
}
