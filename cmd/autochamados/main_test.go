package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"autochamados/internal/chatwoot"
	"autochamados/internal/config"
	"autochamados/internal/llm"
	"autochamados/internal/sla"
	"autochamados/internal/storage"
)

func brTime(hour, minute int) time.Time {
	return time.Date(2026, 1, 2, hour, minute, 0, 0, config.BrLocation)
}

func sampleMessages() []chatwoot.Message {
	return []chatwoot.Message{
		{ID: 1, MessageType: 0, CreatedAt: brTime(9, 0).Unix(), Sender: chatwoot.MessageSender{ID: 500, Name: "Farmácia X", Type: "contact"}},
		{ID: 2, MessageType: 1, CreatedAt: brTime(9, 1).Unix(), Sender: chatwoot.MessageSender{ID: 1, Name: "Zapeficaz", Type: "agent_bot"}},
		{ID: 3, MessageType: 1, CreatedAt: brTime(9, 5).Unix(), Sender: chatwoot.MessageSender{ID: 7, Name: "Maria Silva", Type: "user"}},
		{ID: 4, MessageType: 0, CreatedAt: brTime(9, 8).Unix(), Sender: chatwoot.MessageSender{ID: 500, Name: "Farmácia X", Type: "contact"}},
	}
}

func sampleAnalysis() sla.AnalysisResult {
	maria := brTime(9, 5)
	return sla.AnalysisResult{
		Timestamps: sla.ConversationTimestamps{
			CreatedAt:       brTime(8, 55),
			StartedAt:       brTime(9, 0),
			FirstResponseAt: &maria,
			LastActivityAt:  brTime(9, 8),
		},
		Timeline: []storage.DepartmentSLA{
			{Department: "Suporte", AgentID: 7, AgentName: "Maria Silva", EnteredAt: brTime(8, 55), FirstResponseAt: &maria},
		},
		FinalAgentName: "Maria Silva",
	}
}

func TestResolveInteractionWindowUsesFinalHumanReply(t *testing.T) {
	opened, started := resolveInteractionWindow(sampleAnalysis(), sampleMessages())

	if got, want := opened.Format(time.RFC3339), brTime(9, 0).Format(time.RFC3339); got != want {
		t.Fatalf("horaChamado = %s, esperado %s", got, want)
	}
	if got, want := started.Format(time.RFC3339), brTime(9, 5).Format(time.RFC3339); got != want {
		t.Fatalf("horaInicioEfetivo = %s, esperado %s", got, want)
	}
	if started.Before(opened) {
		t.Fatalf("horaInicioEfetivo não pode ser anterior a horaChamado")
	}
}

func TestResolveInteractionWindowFallbackWithoutMessages(t *testing.T) {
	opened, started := resolveInteractionWindow(sampleAnalysis(), nil)

	if !opened.Equal(brTime(8, 55)) {
		t.Fatalf("fallback horaChamado = %s, esperado %s", opened, brTime(8, 55))
	}
	if !started.Equal(brTime(9, 5)) {
		t.Fatalf("fallback horaInicioEfetivo = %s, esperado %s", started, brTime(9, 5))
	}
}

func TestResolveInteractionWindowClampsStart(t *testing.T) {
	analysis := sampleAnalysis()
	earlier := brTime(8, 50)
	analysis.Timestamps.FirstResponseAt = &earlier
	analysis.Timeline[0].FirstResponseAt = &earlier

	messages := []chatwoot.Message{
		{ID: 3, MessageType: 1, CreatedAt: earlier.Unix(), Sender: chatwoot.MessageSender{ID: 7, Name: "Maria Silva", Type: "user"}},
	}

	opened, started := resolveInteractionWindow(analysis, messages)
	if started.Before(opened) {
		t.Fatalf("clamp falhou: inicio %s < chamado %s", started, opened)
	}
}

func TestBuildPayloadAssuntosNuncaNullELinkComTime(t *testing.T) {
	runner := &Runner{cfg: &config.Config{
		ChatwootURL:       "https://chat.exemplo.com///",
		ChatwootAccountID: 12,
		ChatwootTeamID:    7,
	}}

	candidate := &ticketCandidate{
		conversation: chatwoot.Conversation{ID: 99},
		messages:     sampleMessages(),
		sanitized:    llm.SanitizedConversation{CNPJ: "11222333000181", FormattedCNPJ: "11.222.333/0001-81", ContentHash: "abc"},
		analysis:     sampleAnalysis(),
		status:       statusEmAndamentoERP,
	}

	payload := runner.buildPayload(candidate, "0001", false, ticketFields{Motivo: "Não Aplicável"})

	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"assuntos":{}`) {
		t.Fatalf("assuntos deveria serializar {}: %s", raw)
	}
	if got, want := payload.HoraChamado, "09:00"; got != want {
		t.Fatalf("horaChamado = %q, esperado %q", got, want)
	}
	if got, want := payload.HoraInicioEfetivo, "09:05"; got != want {
		t.Fatalf("horaInicioEfetivo = %q, esperado %q", got, want)
	}
	if got, want := payload.DataChamado, "2026-01-02"; got != want {
		t.Fatalf("dataChamado = %q, esperado %q", got, want)
	}
	if payload.LinkWhatsapp == nil || *payload.LinkWhatsapp != "https://chat.exemplo.com/app/accounts/12/team/7/conversations/99" {
		t.Fatalf("linkWhatsapp = %v, esperado link com time", payload.LinkWhatsapp)
	}

	runner.cfg.ChatwootTeamID = 0
	if got, want := runner.conversationLink(99), "https://chat.exemplo.com/app/accounts/12/conversations/99"; got != want {
		t.Fatalf("linkWhatsapp sem time = %q, esperado %q", got, want)
	}
}

func TestBuildPayloadSchemaAlvo(t *testing.T) {
	runner := &Runner{cfg: &config.Config{
		ChatwootURL:       "https://chat.exemplo.com",
		ChatwootAccountID: 12,
		ChatwootTeamID:    7,
	}}

	analysis := sampleAnalysis()
	exited := brTime(9, 8)
	analysis.Timeline[0].ExitedAt = &exited

	candidate := &ticketCandidate{
		conversation: chatwoot.Conversation{ID: 99},
		messages:     sampleMessages(),
		sanitized:    llm.SanitizedConversation{CNPJ: "11222333000181", FormattedCNPJ: "11.222.333/0001-81", ContentHash: "abc"},
		analysis:     analysis,
		status:       statusEmAndamentoERP,
	}
	rede := "Rede Exemplo"
	fields := ticketFields{
		NomePessoaAtendida: "Maria Silva",
		Descricao:          "Descrição",
		Motivo:             "Não Aplicável",
		Motivos:            []string{"Não Aplicável"},
		Assuntos:           map[string][]string{"Não Aplicável": {}},
		Rede:               &rede,
	}

	payload := runner.buildPayload(candidate, "0001", false, fields)
	if payload.Status != "EM_ANDAMENTO" {
		t.Fatalf("status = %q, esperado EM_ANDAMENTO", payload.Status)
	}
	if payload.DataFinalizacao != nil || payload.HoraFinalizacao != nil {
		t.Fatalf("atendimento em andamento deve manter finalização null: %v %v", payload.DataFinalizacao, payload.HoraFinalizacao)
	}
	if payload.NomePessoaAtendida == nil || *payload.NomePessoaAtendida != "Maria Silva" {
		t.Fatalf("nomePessoaAtendida = %v", payload.NomePessoaAtendida)
	}
	if payload.CNPJ == nil || *payload.CNPJ != "11.222.333/0001-81" {
		t.Fatalf("cnpj = %v", payload.CNPJ)
	}
	if len(payload.Motivos) != 1 || payload.Motivos[0] != "Não Aplicável" {
		t.Fatalf("motivos = %v", payload.Motivos)
	}
	if !payload.LojaEhRede || payload.Rede == nil || *payload.Rede != "Rede Exemplo" {
		t.Fatalf("rede/lojaEhRede incorretos: %v %v", payload.LojaEhRede, payload.Rede)
	}
	if len(payload.SLATimeline) != 1 {
		t.Fatalf("slaTimeline = %+v", payload.SLATimeline)
	}
	entry := payload.SLATimeline[0]
	if entry.UsuarioID != 7 || entry.UsuarioNome != "Maria Silva" ||
		entry.InicioEm != "2026-01-02T09:05:00" || entry.FimEm != "2026-01-02T09:08:00" ||
		entry.Horas != 0.05 {
		t.Fatalf("slaTimeline incorreta: %+v", entry)
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := decoded["motivo"]; ok {
		t.Fatalf("campo legado motivo não deveria existir: %s", raw)
	}
	if string(decoded["dataFinalizacao"]) != "null" || string(decoded["horaFinalizacao"]) != "null" {
		t.Fatalf("finalização deveria ser null: %s", raw)
	}
	if !strings.Contains(string(raw), `"slaTimeline":[{"usuarioId":7`) {
		t.Fatalf("slaTimeline não serializada no schema alvo: %s", raw)
	}

	candidate.status = statusResolvidoERP
	resolved := runner.buildPayload(candidate, "0001", false, ticketFields{})
	if resolved.DataFinalizacao == nil || *resolved.DataFinalizacao != "2026-01-02" ||
		resolved.HoraFinalizacao == nil || *resolved.HoraFinalizacao != "09:08" {
		t.Fatalf("resolvido deveria preencher finalização: %v %v", resolved.DataFinalizacao, resolved.HoraFinalizacao)
	}
	if resolved.NomePessoaAtendida != nil {
		t.Fatalf("nome ausente deveria ser nil: %v", resolved.NomePessoaAtendida)
	}
	rawResolved, err := json.Marshal(resolved)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(rawResolved), `"motivos":[]`) || !strings.Contains(string(rawResolved), `"assuntos":{}`) {
		t.Fatalf("motivos/assuntos não podem ser null: %s", rawResolved)
	}
}

// TestResolveCustomerNameFinalSemNomeRetornaVazio garante que nomes genéricos não
// poluam nomePessoaAtendida (o payload deve sinalizar ausência, não "Cliente").
func TestResolveCustomerNameFinalSemNomeRetornaVazio(t *testing.T) {
	conv := chatwoot.Conversation{ID: 1}
	if got := resolveCustomerNameFinal("Bom dia", conv); got != "" {
		t.Fatalf("nome = %q, esperado vazio", got)
	}
}

// TestInteractionStartFallbackSemTimestamps garante que nenhum timestamp é inventado
// quando a conversa não traz marcos temporais e que a formatação sinaliza ausência.
func TestInteractionStartFallbackSemTimestamps(t *testing.T) {
	if got := interactionStartFallback(sla.ConversationTimestamps{}); !got.IsZero() {
		t.Fatalf("fallback deveria ser zero, obtido %s", got)
	}
	if got := formatDayOrEmpty(time.Time{}); got != "" {
		t.Fatalf("formatDayOrEmpty(zero) = %q, esperado vazio", got)
	}
	if got := formatClockOrEmpty(time.Time{}); got != "" {
		t.Fatalf("formatClockOrEmpty(zero) = %q, esperado vazio", got)
	}
}

// TestDryRunEntryERPTicketID garante que o relatório de dry-run expõe o ID do Kanban
// quando a conversa já tem chamado vinculado e omite o campo em POST_NOVO.
func TestDryRunEntryERPTicketID(t *testing.T) {
	runner := &Runner{cfg: &config.Config{
		ChatwootURL:       "https://chat.exemplo.com",
		ChatwootAccountID: 12,
	}}

	newCandidate := func(existing *storage.TicketRecord) *ticketCandidate {
		return &ticketCandidate{
			conversation: chatwoot.Conversation{ID: 99, Status: "open"},
			messages:     sampleMessages(),
			sanitized:    llm.SanitizedConversation{CNPJ: "11222333000181", FormattedCNPJ: "11.222.333/0001-81", ContentHash: "abc"},
			analysis:     sampleAnalysis(),
			status:       statusEmAndamentoERP,
			existing:     existing,
		}
	}

	// Conversa já lançada no Kanban (ID lido do BadgerDB em modo somente leitura).
	existing := &storage.TicketRecord{ChatwootID: 99, ERPTicketID: 4321, CodigoCliente: "0001"}
	candidate := newCandidate(existing)
	candidate.decision = scenarioPatchEmAndamento
	if err := runner.persistTicket(candidate, ticketFields{}, true); err != nil {
		t.Fatalf("persistTicket(dry-run) retornou erro: %v", err)
	}

	// POST_NOVO: conversa ainda sem chamado no Kanban -> ID fica nil (omitido no JSON).
	fresh := newCandidate(&storage.TicketRecord{ChatwootID: 99, CodigoCliente: "0001"})
	fresh.decision = scenarioPostNovo
	if err := runner.persistTicket(fresh, ticketFields{}, true); err != nil {
		t.Fatalf("persistTicket(dry-run, POST_NOVO) retornou erro: %v", err)
	}

	if len(runner.dryRunItems) != 2 {
		t.Fatalf("dryRunItems = %d, esperado 2", len(runner.dryRunItems))
	}

	rawLinked, err := json.Marshal(runner.dryRunItems[0])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(rawLinked), `"erpTicketId":4321`) {
		t.Fatalf("dryRunEntry com ID vinculado deveria expor erpTicketId: %s", rawLinked)
	}

	rawNew, err := json.Marshal(runner.dryRunItems[1])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(rawNew), `"erpTicketId"`) {
		t.Fatalf("dryRunEntry em POST_NOVO não deveria conter erpTicketId: %s", rawNew)
	}

	if id := dryRunERPTicketID(nil); id != nil {
		t.Fatalf("dryRunERPTicketID(nil) = %d, esperado nil", *id)
	}
}

// TestRetryBackoffEShouldBackoff cobre o backoff do cache negativo.
func TestRetryBackoffEShouldBackoff(t *testing.T) {
	if got := retryBackoff(0); got != 0 {
		t.Fatalf("retryBackoff(0) = %v, esperado 0", got)
	}
	if got := retryBackoff(1); got != 5*time.Minute {
		t.Fatalf("retryBackoff(1) = %v, esperado 5m", got)
	}
	if got := retryBackoff(10); got != 6*time.Hour {
		t.Fatalf("retryBackoff(10) = %v, esperado teto de 6h", got)
	}

	agora := time.Now()
	if shouldBackoff(nil, agora) {
		t.Fatal("registro nulo não deveria entrar em backoff")
	}
	rec := &storage.TicketRecord{Attempts: 1, LastAttemptAt: &agora}
	if !shouldBackoff(rec, agora.Add(time.Minute)) {
		t.Fatal("deveria respeitar o backoff dentro da janela de 5 minutos")
	}
	if shouldBackoff(rec, agora.Add(10*time.Minute)) {
		t.Fatal("não deveria entrar em backoff após a janela")
	}
}
