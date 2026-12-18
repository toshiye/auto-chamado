package main

import (
	"testing"

	"autochamados/internal/chatwoot"
	"autochamados/internal/config"
	"autochamados/internal/erp"
	"autochamados/internal/sla"
	"autochamados/internal/storage"
)

func TestDecisionForScenarios(t *testing.T) {
	runner := &Runner{
		cfg:          &config.Config{},
		responsaveis: []erp.Responsavel{{ID: 7, Nome: "Maria Silva", Usuario: "maria"}},
	}
	candidate := &ticketCandidate{analysis: sla.AnalysisResult{FinalAgentName: "Maria Silva"}}

	// Sem chamado no ERP -> POST_NOVO.
	if got := runner.decisionFor(candidate, false); got != scenarioPostNovo {
		t.Fatalf("esperado POST_NOVO, obtido %s", got)
	}
	// Chamado existente + hash alterado -> PATCH_EM_ANDAMENTO.
	candidate.existing = &storage.TicketRecord{ERPTicketID: 10}
	if got := runner.decisionFor(candidate, false); got != scenarioPatchEmAndamento {
		t.Fatalf("esperado PATCH_EM_ANDAMENTO, obtido %s", got)
	}
	// Hash inalterado + dono diferente -> PATCH_CORRECAO_DONO.
	if got := runner.decisionFor(candidate, true); got != scenarioPatchCorrecaoDono {
		t.Fatalf("esperado PATCH_CORRECAO_DONO, obtido %s", got)
	}
	// Hash inalterado + dono igual -> PATCH_SOMENTE_TIMELINE.
	candidate.existing.AtendenteResponsavelID = 7
	if got := runner.decisionFor(candidate, true); got != scenarioPatchSomenteTimeline {
		t.Fatalf("esperado PATCH_SOMENTE_TIMELINE, obtido %s", got)
	}
}

func TestResolveInteractionWindowOutbound(t *testing.T) {
	agentReply := brTime(10, 0)
	analysis := sla.AnalysisResult{
		Timestamps: sla.ConversationTimestamps{
			CreatedAt: brTime(8, 0),
			StartedAt: agentReply,
		},
		Timeline:       []storage.DepartmentSLA{{Department: "Suporte", AgentID: 7, AgentName: "Maria Silva", EnteredAt: agentReply, FirstResponseAt: &agentReply}},
		FinalAgentName: "Maria Silva",
	}
	messages := []chatwoot.Message{
		{ID: 1, MessageType: messageTypeSystem, CreatedAt: brTime(8, 1).Unix(), Sender: chatwoot.MessageSender{Name: "Sistema", Type: "system"}},
		{ID: 2, MessageType: messageTypeOutgoing, CreatedAt: agentReply.Unix(), Sender: chatwoot.MessageSender{ID: 7, Name: "Maria Silva", Type: "user"}},
	}
	opened, started := resolveInteractionWindow(analysis, messages)
	if !opened.Equal(agentReply) || !started.Equal(agentReply) {
		t.Fatalf("outbound deveria ancorar no primeiro envio: opened=%s started=%s", opened, started)
	}
}

func TestBuildPayloadDataAtendimentoOutbound(t *testing.T) {
	runner := &Runner{cfg: &config.Config{ChatwootURL: "https://chat.exemplo.com", ChatwootAccountID: 1}}
	agentReply := brTime(10, 0)
	analysis := sla.AnalysisResult{
		Timestamps: sla.ConversationTimestamps{
			CreatedAt: brTime(8, 0).AddDate(0, 0, -1), // registro criado no dia anterior
			StartedAt: agentReply,
			ChamadoAt: agentReply,
		},
		Timeline:       []storage.DepartmentSLA{{Department: "Suporte", AgentID: 7, AgentName: "Maria Silva", EnteredAt: agentReply}},
		FinalAgentName: "Maria Silva",
	}
	candidate := &ticketCandidate{
		conversation: chatwoot.Conversation{ID: 1},
		analysis:     analysis,
		status:       statusEmAndamentoERP,
	}
	payload := runner.buildPayload(candidate, "0001", false, ticketFields{})
	if payload.DataAtendimento != "2026-01-02" {
		t.Fatalf("dataAtendimento = %q, esperado 2026-01-02 (abertura da interação)", payload.DataAtendimento)
	}
	if payload.HoraChamado != "10:00" || payload.HoraInicioEfetivo != "10:00" {
		t.Fatalf("marcos outbound incorretos: %s %s", payload.HoraChamado, payload.HoraInicioEfetivo)
	}
}
