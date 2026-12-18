package sla

import (
	"regexp"
	"sort"
	"strings"
	"time"

	"autochamados/internal/chatwoot"
	"autochamados/internal/config"
)

// Tipos de evento de resolução/reabertura registrados pelo Chatwoot em mensagens de
// sistema (message_type == 2).
const (
	ResolutionEventResolved = "resolved"
	ResolutionEventReopened = "reopened"
)

// ResolutionEvent representa uma mensagem de sistema que marcou a conversa como
// resolvida ou reaberta, com o autor humano extraído do próprio texto.
type ResolutionEvent struct {
	Kind      string
	Author    string
	Reason    string
	At        time.Time
	MessageID int
}

// ResolutionInfo consolida o histórico de resolução/reabertura de uma conversa.
// LastResolvedAt/LastResolver refletem o último evento de resolução (fonte de verdade
// para dataFinalizacao/horaFinalizacao e atendenteResponsavel de conversas encerradas),
// enquanto ReopenCount e EndsReopened indicam se houve reabertura posterior.
type ResolutionInfo struct {
	Resolved       bool
	LastResolvedAt *time.Time
	LastResolver   string
	LastReopenAt   *time.Time
	LastReopenBy   string
	EndsReopened   bool
	ReopenCount    int
	Events         []ResolutionEvent
}

// ReopenEvents devolve apenas os eventos de reabertura em ordem cronológica.
func (i ResolutionInfo) ReopenEvents() []ResolutionEvent {
	out := make([]ResolutionEvent, 0, len(i.Events))
	for _, ev := range i.Events {
		if ev.Kind == ResolutionEventReopened {
			out = append(out, ev)
		}
	}
	return out
}

// ResolverIsHuman informa se o último autor de resolução é um atendente humano
// (descarta contas de integração/bot conhecidas).
func (i ResolutionInfo) ResolverIsHuman() bool {
	name := strings.TrimSpace(i.LastResolver)
	if name == "" {
		return false
	}
	return !isBotAgent(0, name)
}

var resolutionAuthorPattern = regexp.MustCompile(`(?i)\b(?:resolvid[ao]s?|reabert[ao]s?|resolved|reopened)\b(?:\s+como)?\s+(?:por|by)\s+(.+)$`)

// resolutionNoiseMarkers indicam textos que mencionam resolução/reabertura mas não
// representam um evento manual de resolução (ex.: encerramento por inatividade).
var resolutionNoiseMarkers = []string{
	"inatividade",
	"inactivity",
	"nao resolvid",
	"not resolved",
	"unresolved",
}

// normalizeResolutionText padroniza o texto da mensagem de sistema para detecção.
func normalizeResolutionText(text string) string {
	lowered := strings.ToLower(strings.TrimSpace(text))
	if lowered == "" {
		return ""
	}
	folded := botAccentReplacer.Replace(lowered)
	return strings.Join(strings.Fields(folded), " ")
}

// isResolutionEventText identifica mensagens de sistema de resolução manual.
func isResolutionEventText(norm string) bool {
	if norm == "" || isReopenEventText(norm) {
		return false
	}
	for _, marker := range resolutionNoiseMarkers {
		if strings.Contains(norm, marker) {
			return false
		}
	}
	for _, marker := range []string{
		"marcada como resolvida",
		"marcado como resolvido",
		"conversa resolvida",
		"conversa foi resolvida",
		"resolvida por",
		"resolvido por",
		"conversation was resolved",
		"resolved by",
	} {
		if strings.Contains(norm, marker) {
			return true
		}
	}
	return false
}

// isReopenEventText identifica mensagens de sistema de reabertura da conversa.
func isReopenEventText(norm string) bool {
	if norm == "" {
		return false
	}
	for _, marker := range []string{"reaberta", "reaberto", "reabertura", "reopened", "reopen"} {
		if strings.Contains(norm, marker) {
			return true
		}
	}
	return false
}

// cleanEventAuthor limpa o nome extraído do texto do evento (pontuação, aspas e
// trechos posteriores da mesma frase).
func cleanEventAuthor(raw string) string {
	author := strings.TrimSpace(raw)
	if author == "" {
		return ""
	}
	if idx := strings.Index(author, ". "); idx > 0 {
		author = author[:idx]
	}
	author = strings.TrimSpace(author)
	author = strings.Trim(author, "\"'“”‘’")
	author = strings.TrimRight(author, ".,;:!?)")
	author = strings.TrimSpace(author)
	return strings.Join(strings.Fields(author), " ")
}

// extractEventAuthor extrai o nome do atendente que resolveu/reabriu a conversa.
func extractEventAuthor(content string) string {
	matches := resolutionAuthorPattern.FindStringSubmatch(strings.TrimSpace(content))
	if len(matches) < 2 {
		return ""
	}
	return cleanEventAuthor(matches[1])
}

// ExtractResolutionInfo percorre as mensagens de sistema em ordem cronológica e
// consolida resoluções e reaberturas. A última resolução é a fonte de verdade para
// o encerramento; uma reabertura posterior zera o encerramento efetivo.
func ExtractResolutionInfo(messages []chatwoot.Message) ResolutionInfo {
	events := make([]ResolutionEvent, 0)
	for _, msg := range messages {
		if msg.MessageType != messageTypeSystem {
			continue
		}
		at := messageTime(msg)
		if at.IsZero() {
			continue
		}
		norm := normalizeResolutionText(msg.Content)
		kind := ""
		switch {
		case isReopenEventText(norm):
			kind = ResolutionEventReopened
		case isResolutionEventText(norm):
			kind = ResolutionEventResolved
		default:
			continue
		}
		events = append(events, ResolutionEvent{
			Kind:      kind,
			Author:    extractEventAuthor(msg.Content),
			Reason:    strings.Join(strings.Fields(strings.TrimSpace(msg.Content)), " "),
			At:        at.In(config.BrLocation),
			MessageID: msg.ID,
		})
	}

	sort.SliceStable(events, func(i, j int) bool {
		if !events[i].At.Equal(events[j].At) {
			return events[i].At.Before(events[j].At)
		}
		return events[i].MessageID < events[j].MessageID
	})

	info := ResolutionInfo{Events: events}
	for _, ev := range events {
		switch ev.Kind {
		case ResolutionEventResolved:
			at := ev.At
			info.Resolved = true
			info.LastResolvedAt = &at
			if ev.Author != "" {
				info.LastResolver = ev.Author
			}
			info.EndsReopened = false
		case ResolutionEventReopened:
			if info.Resolved {
				info.ReopenCount++
			}
			at := ev.At
			info.LastReopenAt = &at
			if ev.Author != "" {
				info.LastReopenBy = ev.Author
			}
			info.EndsReopened = true
		}
	}

	return info
}
