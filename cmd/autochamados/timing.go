package main

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"autochamados/internal/chatwoot"
	"autochamados/internal/config"
)

// timingSnapshot é um retrato imutável de uma medição acumulada.
type timingSnapshot struct {
	// Runs é quantas execuções foram observadas.
	Runs int
	// Total é a soma das durações observadas.
	Total time.Duration
	// Slowest é a maior duração observada e SlowestLabel identifica a execução.
	Slowest      time.Duration
	SlowestLabel string
}

// timingCounter acumula o custo de uma sub-etapa: quantidade de execuções, tempo
// total, execução mais lenta e o rótulo dela (ex.: ID da conversa ou do contato).
// O acesso é protegido por mutex para permitir coleta em goroutines concorrentes.
type timingCounter struct {
	mu           sync.Mutex
	runs         int
	total        time.Duration
	slowest      time.Duration
	slowestLabel string
}

// observe registra uma execução com a duração e um rótulo de identificação.
// Durações negativas são normalizadas para zero.
func (t *timingCounter) observe(elapsed time.Duration, label string) {
	if elapsed < 0 {
		elapsed = 0
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.runs++
	t.total += elapsed
	if elapsed > t.slowest {
		t.slowest = elapsed
		t.slowestLabel = label
	}
}

// snapshot devolve uma cópia consistente das medições acumuladas.
func (t *timingCounter) snapshot() timingSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()

	return timingSnapshot{
		Runs:         t.runs,
		Total:        t.total,
		Slowest:      t.slowest,
		SlowestLabel: t.slowestLabel,
	}
}

// formatDuration arredonda para milissegundos para manter os logs de timing legíveis.
func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return d.Round(time.Millisecond).String()
}

// formatSlowest descreve a execução mais lenta do snapshot ("n/a" quando vazio).
func (s timingSnapshot) formatSlowest() string {
	if s.Runs == 0 || s.Slowest <= 0 {
		return "n/a"
	}
	if strings.TrimSpace(s.SlowestLabel) == "" {
		return formatDuration(s.Slowest)
	}
	return fmt.Sprintf("%s (%s)", s.SlowestLabel, formatDuration(s.Slowest))
}

// formatSlowestPage descreve a página mais lenta da listagem do Chatwoot ("n/a" quando vazio).
func formatSlowestPage(stats chatwoot.ConversationListStats) string {
	if stats.SlowestPage <= 0 || stats.SlowestPageDuration <= 0 {
		return "n/a"
	}
	return fmt.Sprintf("página %d (%s)", stats.SlowestPage, formatDuration(stats.SlowestPageDuration))
}

// formatListStopReason traduz o critério de parada da paginação da etapa 3 em uma
// descrição concisa para o log de diagnóstico.
func formatListStopReason(reason chatwoot.ConversationStopReason) string {
	switch reason {
	case chatwoot.ConversationStopPageEmpty:
		return "página vazia (fim da listagem)"
	case chatwoot.ConversationStopPageIncomplete:
		return "página incompleta (última página)"
	case chatwoot.ConversationStopBeforeWindow:
		return "atividade anterior ao início da janela"
	case chatwoot.ConversationStopPageRepeated:
		return "página cheia repetida sem novos IDs"
	case chatwoot.ConversationStopContextCancelled:
		return "contexto cancelado"
	case chatwoot.ConversationStopRequestError:
		return "erro de requisição"
	case chatwoot.ConversationStopNone:
		return "sem parada registrada"
	default:
		return string(reason)
	}
}

// formatWindowTime formata um timestamp de diagnóstico no fuso de operação ("n/a" quando zero).
func formatWindowTime(t time.Time) string {
	if t.IsZero() {
		return "n/a"
	}
	return t.In(config.BrLocation).Format("2006-01-02 15:04:05")
}
