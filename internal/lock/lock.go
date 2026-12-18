package lock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ErrLocked indica que outro processo já mantém o lock.
var ErrLocked = errors.New("lock já mantido por outro processo")

// FileLock representa um lock exclusivo baseado em arquivo (O_CREATE|O_EXCL),
// garantindo que apenas um processo execute o ciclo por vez.
type FileLock struct {
	path string
}

// Acquire tenta criar o arquivo de lock de forma atômica.
func Acquire(path string) (*FileLock, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("falha ao criar diretório do lock %q: %w", dir, err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if os.IsExist(err) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("falha ao criar lock %q: %w", path, err)
	}
	_, _ = file.WriteString(fmt.Sprintf("pid=%d\niniciado=%s\n", os.Getpid(), time.Now().Format(time.RFC3339)))
	_ = file.Close()
	return &FileLock{path: path}, nil
}

// AcquireWithStale remove um lock abandonado mais antigo que staleAfter e tenta novamente.
func AcquireWithStale(path string, staleAfter time.Duration) (*FileLock, error) {
	fl, err := Acquire(path)
	if err == nil || !errors.Is(err, ErrLocked) {
		return fl, err
	}
	info, statErr := os.Stat(path)
	if statErr == nil && staleAfter > 0 && time.Since(info.ModTime()) > staleAfter {
		if removeErr := os.Remove(path); removeErr == nil {
			return Acquire(path)
		}
	}
	return nil, err
}

// Release remove o arquivo de lock.
func (l *FileLock) Release() error {
	if l == nil || l.path == "" {
		return nil
	}
	if err := os.Remove(l.path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
