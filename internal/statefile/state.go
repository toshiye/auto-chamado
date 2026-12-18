package statefile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// State guarda o checkpoint incremental da cron separado do BadgerDB, de modo que
// execuções manuais não movam a base incremental do agendamento automático.
type State struct {
	LastSuccessAt time.Time `json:"last_success_at"`
	LastRunAt     time.Time `json:"last_run_at"`
	LastStatus    string    `json:"last_status"`
	LastError     string    `json:"last_error,omitempty"`
	Source        string    `json:"source,omitempty"`
}

// Load lê o checkpoint; arquivo ausente retorna (nil, nil).
func Load(path string) (*State, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("falha ao interpretar checkpoint %q: %w", path, err)
	}
	return &st, nil
}

// Save grava o checkpoint de forma atômica (arquivo temporário + rename).
func Save(path string, st State) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
