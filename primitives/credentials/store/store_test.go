package store

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/primitives/credentials/internal/testenv"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Two replicas start at the same time on a database with
// identity_credentials. The first stops after its pending check. The
// second must wait for the lock of the first, not do the copy itself.
// After the first goes on, both finish and the copy ran once.
func TestCopyMigrationSerialized(t *testing.T) {
	ctx := context.Background()
	url := testenv.Database(t)
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `CREATE TABLE identity_credentials (owner text NOT NULL, system text NOT NULL,
	  label text NOT NULL DEFAULT '', value_enc bytea NOT NULL, revision bigint NOT NULL,
	  expires_ms bigint NOT NULL DEFAULT 0, updated_ms bigint NOT NULL, PRIMARY KEY (owner, system));
	  INSERT INTO identity_credentials (owner, system, value_enc, revision, updated_ms)
	  VALUES ('user:a@example.local', 'longhouse', '\x0102', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	pool := func() *pgxpool.Pool {
		p, err := pgxpool.New(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	checked, resume := make(chan struct{}), make(chan struct{})
	// A failed check must not leave the first runner waiting: the cleanup
	// of the pools waits for its connection.
	var once sync.Once
	goOn := func() { once.Do(func() { close(resume) }) }
	defer goOn()
	first := &DB{pool: pool(), afterCheck: func(string) {
		close(checked)
		<-resume
	}}
	var secondChecked bool
	second := &DB{pool: pool(), afterCheck: func(string) { secondChecked = true }}

	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() { firstDone <- first.migrate(ctx) }()
	select {
	case <-checked:
	case <-time.After(10 * time.Second):
		t.Fatal("the first runner did not reach its pending check")
	}
	go func() { secondDone <- second.migrate(ctx) }()
	// The second runner waits on the advisory lock of the migrations.
	waiting := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var n int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
		  AND objid::bigint = $1`, int64(migrationLock)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			waiting = true
			break
		}
	}
	if !waiting {
		t.Fatal("the second runner does not wait for the lock")
	}
	select {
	case err := <-secondDone:
		t.Fatalf("the second runner finished while the first held the lock: %v", err)
	default:
	}
	goOn()
	for name, done := range map[string]chan error{"first": firstDone, "second": secondDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s runner: %v", name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the %s runner did not finish", name)
		}
	}
	if !secondChecked {
		t.Fatal("the second runner did not make its pending check")
	}
	var rows, runs int
	if err := conn.QueryRow(ctx, `SELECT (SELECT count(*) FROM credentials), (SELECT count(*) FROM credentials_migrations WHERE name = $1)`,
		CopyIdentity).Scan(&rows, &runs); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || runs != 1 {
		t.Fatalf("%d rows and %d recorded copies, want 1 and 1", rows, runs)
	}
}
