package execenv

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestRotateOversizedHermesSessionDB(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("disabled when maxBytes <= 0", func(t *testing.T) {
		home := t.TempDir()
		db := filepath.Join(home, "state.db")
		if err := os.WriteFile(db, make([]byte, 4096), 0o600); err != nil {
			t.Fatal(err)
		}
		rotated, _, err := RotateOversizedHermesSessionDB(home, 0, logger)
		if err != nil || rotated {
			t.Fatalf("got rotated=%v err=%v, want false, nil", rotated, err)
		}
		if _, err := os.Stat(db); err != nil {
			t.Fatalf("expected state.db preserved: %v", err)
		}
	})

	t.Run("keeps db within budget", func(t *testing.T) {
		home := t.TempDir()
		db := filepath.Join(home, "state.db")
		if err := os.WriteFile(db, make([]byte, 1024), 0o600); err != nil {
			t.Fatal(err)
		}
		rotated, size, err := RotateOversizedHermesSessionDB(home, 2048, logger)
		if err != nil || rotated || size != 1024 {
			t.Fatalf("got rotated=%v size=%d err=%v, want false, 1024, nil", rotated, size, err)
		}
		if _, err := os.Stat(db); err != nil {
			t.Fatalf("expected state.db preserved: %v", err)
		}
	})

	t.Run("rotates db and journals over budget while keeping sibling files", func(t *testing.T) {
		home := t.TempDir()
		if err := os.WriteFile(filepath.Join(home, "state.db"), make([]byte, 1500), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "state.db-wal"), make([]byte, 800), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "state.db-shm"), make([]byte, 200), 0o600); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(home, hermesTaskLocalStateMarker)
		if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}

		rotated, size, err := RotateOversizedHermesSessionDB(home, 2048, logger)
		if err != nil || !rotated || size != 2500 {
			t.Fatalf("got rotated=%v size=%d err=%v, want true, 2500, nil", rotated, size, err)
		}
		for _, name := range []string{"state.db", "state.db-wal", "state.db-shm"} {
			if _, err := os.Stat(filepath.Join(home, name)); !os.IsNotExist(err) {
				t.Errorf("expected %s removed, stat err = %v", name, err)
			}
		}
		if _, err := os.Stat(marker); err != nil {
			t.Errorf("expected sibling marker kept: %v", err)
		}
	})

	t.Run("fails safe when gateway.lock is held", func(t *testing.T) {
		home := t.TempDir()
		db := filepath.Join(home, "state.db")
		if err := os.WriteFile(db, make([]byte, 4096), 0o600); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(home, "gateway.lock")
		if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(home)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		heldFile, err := openHermesGatewayLock(root)
		if err != nil {
			t.Fatal(err)
		}
		defer heldFile.Close()
		held, err := tryLockHermesGateway(heldFile)
		if err != nil || held {
			t.Fatalf("acquire test lock: held=%v err=%v", held, err)
		}
		defer func() { _ = unlockHermesGateway(heldFile) }()

		rotated, size, err := RotateOversizedHermesSessionDB(home, 1024, logger)
		if err != nil || rotated || size != 4096 {
			t.Fatalf("got rotated=%v size=%d err=%v, want false, 4096, nil", rotated, size, err)
		}
		if _, err := os.Stat(db); err != nil {
			t.Fatalf("expected state.db preserved while lock is held: %v", err)
		}
	})
}
