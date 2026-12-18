package lock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAcquireReleaseAndConflict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")

	fl, err := Acquire(path)
	if err != nil {
		t.Fatalf("Acquire falhou: %v", err)
	}
	if _, err := Acquire(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("segundo Acquire deveria retornar ErrLocked, obtido %v", err)
	}
	if err := fl.Release(); err != nil {
		t.Fatalf("Release falhou: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("lock deveria ter sido removido: %v", err)
	}
	fl2, err := Acquire(path)
	if err != nil {
		t.Fatalf("Acquire após release falhou: %v", err)
	}
	_ = fl2.Release()
}

func TestAcquireWithStaleRemovesOldLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stale.lock")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	fl, err := AcquireWithStale(path, time.Hour)
	if err != nil {
		t.Fatalf("lock stale deveria ser removido: %v", err)
	}
	_ = fl.Release()
}
