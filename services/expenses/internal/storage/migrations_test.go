package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"strconv"
	"strings"
	"testing"

	"github.com/npavlov/expense-platform/services/expenses/migrations"
)

// TestRequiredSchemaVersionIsNewestMigration: readiness waits for
// RequiredSchemaVersion, so it must name the newest embedded migration. A
// build that requires less would serve before migration 005 adds the
// withdrawal columns it reads.
func TestRequiredSchemaVersionIsNewestMigration(t *testing.T) {
	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	newest := 0
	seen := map[int]string{}
	for _, name := range names {
		prefix, _, ok := strings.Cut(name, "_")
		if !ok {
			t.Fatalf("migration %q has no numeric prefix", name)
		}
		v, err := strconv.Atoi(prefix)
		if err != nil {
			t.Fatalf("migration %q: %v", name, err)
		}
		if prev, dup := seen[v]; dup {
			t.Fatalf("migrations %q and %q share version %d", prev, name, v)
		}
		seen[v] = name
		newest = max(newest, v)
	}
	if newest != RequiredSchemaVersion {
		t.Fatalf("newest embedded migration is %d, RequiredSchemaVersion is %d", newest, RequiredSchemaVersion)
	}
	if RequiredSchemaVersion != 5 || seen[5] != "005_claim_withdrawal.sql" {
		t.Fatalf("RequiredSchemaVersion = %d, migration 5 = %q; want 5 and 005_claim_withdrawal.sql", RequiredSchemaVersion, seen[5])
	}
	b, err := fs.ReadFile(migrations.FS, "005_claim_withdrawal.sql")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "-- +goose Up") || !strings.Contains(string(b), "-- +goose Down") {
		t.Fatal("005_claim_withdrawal.sql lacks a goose Up or Down section")
	}
}

// TestAppliedMigrationsAreUnchanged: migrations 001 to 004 are already
// applied in every environment, so changes go into new files. The hashes are
// those of the files before the withdrawal feature (commit 366d942).
func TestAppliedMigrationsAreUnchanged(t *testing.T) {
	want := map[string]string{
		"001_create_claims.sql":                   "4deb374d12d5379070b2b0bcdead9d1db4d07abc3e83fee190a4f09a06517712",
		"002_claim_decisions_and_idempotency.sql": "c14153f501ce24ba7467feef8938399ae1aa2fdf610a0e0b38185db797c2c1ef",
		"003_create_outbox.sql":                   "3981c72a6daa81c6e297a1577b460f5188533731c67212b4decd59b99abf835f",
		"004_grant_app_role.sql":                  "35511a43de1397b3203c5aabfeec2578d856a1b3e70668e556799fdd3b7d2e52",
	}
	for name, hash := range want {
		b, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		sum := sha256.Sum256(b)
		if got := hex.EncodeToString(sum[:]); got != hash {
			t.Errorf("%s changed: sha256 %s, want %s", name, got, hash)
		}
	}
}
