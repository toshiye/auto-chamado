package main

import (
	"sync"
	"testing"
	"time"

	"autochamados/internal/chatwoot"
)

func TestTimingCounterAccumulates(t *testing.T) {
	var counter timingCounter
	counter.observe(1500*time.Millisecond, "conversa 1")
	counter.observe(250*time.Millisecond, "conversa 2")
	counter.observe(-time.Second, "conversa 3") // duração negativa é normalizada para zero

	got := counter.snapshot()
	if got.Runs != 3 {
		t.Fatalf("Runs = %d, esperado 3", got.Runs)
	}
	if got.Total != 1750*time.Millisecond {
		t.Fatalf("Total = %v, esperado 1.75s", got.Total)
	}
	if got.Slowest != 1500*time.Millisecond || got.SlowestLabel != "conversa 1" {
		t.Fatalf("mais lenta = %v (%q), esperado 1.5s (conversa 1)", got.Slowest, got.SlowestLabel)
	}

	// O snapshot é uma cópia: novas observações não alteram o retrato anterior.
	counter.observe(2*time.Second, "conversa 4")
	if got.Total != 1750*time.Millisecond || got.SlowestLabel != "conversa 1" {
		t.Fatalf("snapshot anterior foi mutado: %+v", got)
	}
	next := counter.snapshot()
	if next.SlowestLabel != "conversa 4" || next.Slowest != 2*time.Second {
		t.Fatalf("mais lenta após nova observação = %v (%q), esperado 2s (conversa 4)", next.Slowest, next.SlowestLabel)
	}
}

func TestTimingCounterConcurrentSafe(t *testing.T) {
	var counter timingCounter
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			counter.observe(time.Millisecond, "job")
		}()
	}
	wg.Wait()

	got := counter.snapshot()
	if got.Runs != 64 {
		t.Fatalf("Runs = %d, esperado 64", got.Runs)
	}
	if got.Total != 64*time.Millisecond {
		t.Fatalf("Total = %v, esperado 64ms", got.Total)
	}
}

func TestFormatDurationRoundsToMilliseconds(t *testing.T) {
	if got := formatDuration(0); got != "0s" {
		t.Fatalf("formatDuration(0) = %q, esperado 0s", got)
	}
	if got := formatDuration(-5 * time.Millisecond); got != "0s" {
		t.Fatalf("formatDuration(negativo) = %q, esperado 0s", got)
	}
	if got := formatDuration(1500 * time.Microsecond); got != "2ms" {
		t.Fatalf("formatDuration(1.5ms) = %q, esperado 2ms", got)
	}
}

func TestTimingSnapshotFormatSlowest(t *testing.T) {
	if got := (timingSnapshot{}).formatSlowest(); got != "n/a" {
		t.Fatalf("formatSlowest vazio = %q, esperado n/a", got)
	}

	labeled := timingSnapshot{Runs: 1, Slowest: 2 * time.Second, SlowestLabel: "contato 99"}
	if got := labeled.formatSlowest(); got != "contato 99 (2s)" {
		t.Fatalf("formatSlowest rotulado = %q, esperado contato 99 (2s)", got)
	}

	unlabeled := timingSnapshot{Runs: 1, Slowest: time.Second}
	if got := unlabeled.formatSlowest(); got != "1s" {
		t.Fatalf("formatSlowest sem rótulo = %q, esperado 1s", got)
	}
}

func TestPreLLMRestUsesWallClockOnly(t *testing.T) {
	// Fases medidas por wall-clock: o restante é o que sobra do total.
	if got := preLLMRest(10*time.Second, 4*time.Second, 3*time.Second); got != 3*time.Second {
		t.Fatalf("preLLMRest = %v, esperado 3s", got)
	}
	// Soma de fases maior que o total (fases concorrentes) nunca gera restante negativo.
	if got := preLLMRest(time.Second, 5*time.Second, 7*time.Second); got != 0 {
		t.Fatalf("preLLMRest com fases excedentes = %v, esperado 0", got)
	}
	// Fases negativas são ignoradas e total zero devolve zero.
	if got := preLLMRest(0, 5*time.Second); got != 0 {
		t.Fatalf("preLLMRest com total zero = %v, esperado 0", got)
	}
	if got := preLLMRest(2*time.Second, -time.Second, time.Second); got != time.Second {
		t.Fatalf("preLLMRest com fase negativa = %v, esperado 1s", got)
	}
}

func TestFormatSlowestPage(t *testing.T) {
	if got := formatSlowestPage(chatwoot.ConversationListStats{}); got != "n/a" {
		t.Fatalf("formatSlowestPage vazio = %q, esperado n/a", got)
	}

	stats := chatwoot.ConversationListStats{SlowestPage: 12, SlowestPageDuration: 3250 * time.Millisecond}
	if got := formatSlowestPage(stats); got != "página 12 (3.25s)" {
		t.Fatalf("formatSlowestPage = %q, esperado página 12 (3.25s)", got)
	}
}
