package statefile

import (
	"path/filepath"
	"testing"
	"time"
)

func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "state.json")
	if got, err := Load(path); err != nil || got != nil {
		t.Fatalf("Load ausente deveria ser (nil, nil): %v %v", got, err)
	}
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	if err := Save(path, State{LastSuccessAt: now, LastRunAt: now, LastStatus: "SUCESSO", Source: "incremental"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(path)
	if err != nil || got == nil {
		t.Fatalf("Load: %v %v", got, err)
	}
	if !got.LastSuccessAt.Equal(now) || got.LastStatus != "SUCESSO" || got.Source != "incremental" {
		t.Fatalf("round-trip divergente: %+v", got)
	}
}
