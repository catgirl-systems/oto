package storage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenReopenAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.sqlite3")
	db, err := Open(path)
	must(t, err)
	if err := db.WriteTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO ui_preferences(key, value) VALUES ('test', 'ok')")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	must(t, db.Close())
	for _, name := range []string{filepath.Dir(path), path, path + ".lock", path + "-wal", path + "-shm"} {
		if info, err := os.Stat(name); err == nil {
			want := os.FileMode(0600)
			if info.IsDir() {
				want = 0700
			}
			if info.Mode().Perm() != want {
				t.Errorf("%s mode %o, want %o", name, info.Mode().Perm(), want)
			}
		}
	}
	reopened, err := Open(path)
	must(t, err)
	defer reopened.Close()
	var value string
	must(t, reopened.SQL().QueryRow("SELECT value FROM ui_preferences WHERE key='test'").Scan(&value))
	failIfFmt(t, value != "ok", "value = %q", value)
}

func TestRejectsCorruptAndUnsupported(t *testing.T) {
	corrupt := filepath.Join(t.TempDir(), "corrupt.sqlite3")
	must(t, os.WriteFile(corrupt, []byte("not sqlite"), 0600))
	if _, err := Open(corrupt); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("corrupt error = %v", err)
	}

	unsupported := filepath.Join(t.TempDir(), "unsupported.sqlite3")
	db, err := Open(unsupported)
	must(t, err)
	if _, err := db.SQL().Exec("PRAGMA user_version = 4"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	must(t, db.Close())
	if _, err := Open(unsupported); !errors.Is(err, ErrUnsupportedSchema) {
		t.Fatalf("unsupported error = %v", err)
	}
}

func TestDaemonLockAndReadSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite3")
	first, err := OpenDaemon(path)
	must(t, err)
	if _, err := OpenDaemon(path); !errors.Is(err, ErrDaemonLocked) {
		t.Fatalf("second daemon open = %v", err)
	}
	if err := first.ReadSnapshot(context.Background(), func(snapshot *ReadTx) error {
		var count int
		if err := snapshot.Conn().QueryRowContext(context.Background(), "SELECT count(*) FROM state_meta").Scan(&count); err != nil {
			return err
		}
		failIfFmt(t, count != 1, "state rows = %d", count)
		_, err := snapshot.Conn().ExecContext(context.Background(), "INSERT INTO ui_preferences(key,value) VALUES ('no','write')")
		failIf(t, err == nil, "read snapshot allowed a write")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	must(t, first.Close())
	second, err := OpenDaemon(path)
	must(t, err)
	second.Close()
}
