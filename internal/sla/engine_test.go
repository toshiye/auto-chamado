package sla

import (
	"testing"
	"time"

	"autochamados/internal/chatwoot"
	"autochamados/internal/config"
)

func slaTime(hour, minute int) time.Time {
	return time.Date(2026, 1, 2, hour, minute, 0, 0, config.BrLocation)
}

func slaConversation(status string, createdAt time.Time) chatwoot.Conversation {
	return chatwoot.Conversation{
		ID:        1,
		Status:    status,
		CreatedAt: createdAt.Unix(),
	}
}

func incomingMessage(id int, at time.Time, contactName string) chatwoot.Message {
	return chatwoot.Message{
		ID:          id,
		MessageType: messageTypeIncoming,
		CreatedAt:   at.Unix(),
		Sender:      chatwoot.MessageSender{ID: 500, Name: contactName, Type: "contact"},
	}
}

func agentMessage(id int, at time.Time, agentID int, agentName string) chatwoot.Message {
	return chatwoot.Message{
		ID:          id,
		MessageType: messageTypeOutgoing,
		CreatedAt:   at.Unix(),
		Sender:      chatwoot.MessageSender{ID: agentID, Name: agentName, Type: "user"},
	}
}

func systemMessage(id int, at time.Time, content string) chatwoot.Message {
	return chatwoot.Message{
		ID:          id,
		Content:     content,
		MessageType: messageTypeSystem,
		CreatedAt:   at.Unix(),
	}
}

func slaOrganizationMap() *chatwoot.OrganizationMap {
	return &chatwoot.OrganizationMap{
		TeamsByID:        map[int]string{3: "Suporte", 4: "Financeiro"},
		TeamsByName:      map[string]int{"suporte": 3, "financeiro": 4},
		AgentsByID:       map[int]string{7: "Maria Silva", 9: "João Souza"},
		AgentDepartments: map[int][]string{7: {"Suporte"}, 9: {"Financeiro"}},
	}
}

// TestAnalyzeConversationIgnoraContaDeBot garante que a integração (Zapeficaz) não assume
// o SLA: horaChamado/horaInicioEfetivo seguem a primeira resposta humana.
func TestAnalyzeConversationIgnoraContaDeBot(t *testing.T) {
	conv := slaConversation("open", slaTime(8, 55))
	conv.Meta.Team.ID = 3
	conv.Meta.Team.Name = "Suporte"
	conv.Meta.Assignee.ID = 7
	conv.Meta.Assignee.Name = "Maria Silva"
	conv.Meta.Assignee.Type = "user"
	conv.LastActivityAt = slaTime(9, 8).Unix()

	messages := []chatwoot.Message{
		incomingMessage(1, slaTime(9, 0), "Farmácia X"),
		// Bot com sender.type "user": só o ID reservado/nome denunciam a integração.
		agentMessage(2, slaTime(9, 1), 1, "Zapeficaz"),
		agentMessage(3, slaTime(9, 5), 7, "Maria Silva"),
		incomingMessage(4, slaTime(9, 8), "Farmácia X"),
	}

	result := AnalyzeConversation(conv, messages, slaOrganizationMap())

	if got, want := result.FinalAgentName, "Maria Silva"; got != want {
		t.Fatalf("finalAgentName = %q, esperado %q", got, want)
	}
	if got, want := result.FinalAgentID, 7; got != want {
		t.Fatalf("finalAgentID = %d, esperado %d", got, want)
	}
	if result.Timestamps.InicioEfetivoAt == nil || !result.Timestamps.InicioEfetivoAt.Equal(slaTime(9, 5)) {
		t.Fatalf("inicioEfetivoAt = %v, esperado 09:05", result.Timestamps.InicioEfetivoAt)
	}
	if !result.Timestamps.ChamadoAt.Equal(slaTime(9, 0)) {
		t.Fatalf("chamadoAt = %v, esperado 09:00", result.Timestamps.ChamadoAt)
	}
	if len(result.Timeline) != 1 {
		t.Fatalf("timeline = %d segmentos, esperado 1", len(result.Timeline))
	}
	if got, want := result.Timeline[0].FirstResponseSecs, int64(300); got != want {
		t.Fatalf("firstResponseSecs = %d, esperado %d", got, want)
	}
	if got, want := result.TotalResponseSecs, int64(300); got != want {
		t.Fatalf("totalResponseSecs = %d, esperado %d", got, want)
	}
}

// TestAnalyzeConversationDetectaTransferencia valida a timeline multi-departamento.
func TestAnalyzeConversationDetectaTransferencia(t *testing.T) {
	conv := slaConversation("open", slaTime(8, 55))
	conv.Meta.Team.ID = 3
	conv.Meta.Team.Name = "Suporte"
	conv.Meta.Assignee.ID = 7
	conv.Meta.Assignee.Name = "Maria Silva"
	conv.Meta.Assignee.Type = "user"
	conv.LastActivityAt = slaTime(9, 30).Unix()

	messages := []chatwoot.Message{
		incomingMessage(1, slaTime(9, 0), "Farmácia X"),
		agentMessage(2, slaTime(9, 5), 7, "Maria Silva"),
		systemMessage(3, slaTime(9, 20), "Conversa transferida para Financeiro"),
		agentMessage(4, slaTime(9, 25), 9, "João Souza"),
		incomingMessage(5, slaTime(9, 30), "Farmácia X"),
	}

	result := AnalyzeConversation(conv, messages, slaOrganizationMap())

	if !result.HasTransfers {
		t.Fatal("a conversa deveria ser marcada com transferência")
	}
	if result.TransferSummary == "" {
		t.Fatal("resumo de transferência não deveria ser vazio")
	}
	if len(result.Timeline) != 2 {
		t.Fatalf("timeline = %d segmentos, esperado 2", len(result.Timeline))
	}
	if got, want := result.Timeline[0].Department, "Suporte"; got != want {
		t.Fatalf("departamento inicial = %q, esperado %q", got, want)
	}
	if result.Timeline[0].ExitedAt == nil || !result.Timeline[0].ExitedAt.Equal(slaTime(9, 20)) {
		t.Fatalf("saída do primeiro segmento = %v, esperado 09:20", result.Timeline[0].ExitedAt)
	}
	if got, want := result.Timeline[1].Department, "Financeiro"; got != want {
		t.Fatalf("departamento final = %q, esperado %q", got, want)
	}
	if !result.Timeline[1].EnteredAt.Equal(slaTime(9, 20)) {
		t.Fatalf("entrada do segundo segmento = %v, esperado 09:20", result.Timeline[1].EnteredAt)
	}
	if got, want := result.Timeline[1].FirstResponseSecs, int64(300); got != want {
		t.Fatalf("firstResponseSecs do Financeiro = %d, esperado %d", got, want)
	}
	if got, want := result.FinalDepartment, "Financeiro"; got != want {
		t.Fatalf("finalDepartment = %q, esperado %q", got, want)
	}
	if got, want := result.FinalAgentName, "João Souza"; got != want {
		t.Fatalf("finalAgentName = %q, esperado %q", got, want)
	}
}

// TestAnalyzeConversationFinalizacaoConsistente valida dataFinalizacao/horaFinalizacao.
func TestAnalyzeConversationFinalizacaoConsistente(t *testing.T) {
	conv := slaConversation("resolved", slaTime(8, 55))
	conv.Meta.Team.ID = 3
	conv.Meta.Team.Name = "Suporte"
	conv.LastActivityAt = slaTime(9, 30).Unix()

	messages := []chatwoot.Message{
		incomingMessage(1, slaTime(9, 0), "Farmácia X"),
		agentMessage(2, slaTime(9, 5), 7, "Maria Silva"),
		incomingMessage(3, slaTime(9, 30), "Farmácia X"),
	}

	result := AnalyzeConversation(conv, messages, slaOrganizationMap())

	if result.Timestamps.ClosedAt == nil || !result.Timestamps.ClosedAt.Equal(slaTime(9, 30)) {
		t.Fatalf("closedAt = %v, esperado 09:30", result.Timestamps.ClosedAt)
	}
	if result.Timestamps.FinalizadoAt == nil || !result.Timestamps.FinalizadoAt.Equal(slaTime(9, 30)) {
		t.Fatalf("finalizadoAt = %v, esperado 09:30", result.Timestamps.FinalizadoAt)
	}
	if result.Timestamps.InicioEfetivoAt != nil && result.Timestamps.FinalizadoAt.Before(*result.Timestamps.InicioEfetivoAt) {
		t.Fatal("finalizadoAt não pode ser anterior ao início efetivo")
	}
	if result.Timeline[0].ExitedAt == nil || !result.Timeline[0].ExitedAt.Equal(slaTime(9, 30)) {
		t.Fatalf("exitedAt do segmento = %v, esperado 09:30", result.Timeline[0].ExitedAt)
	}
}

// TestAnalyzeConversationClosedSemMensagensNaoInventaEncerramento garante o clamp do
// encerramento ao início da conversa quando last_activity_at vem inconsistente.
func TestAnalyzeConversationClosedSemMensagensNaoInventaEncerramento(t *testing.T) {
	conv := chatwoot.Conversation{
		ID:             2,
		Status:         "Resolved",
		CreatedAt:      slaTime(8, 55).Unix(),
		LastActivityAt: slaTime(8, 0).Unix(),
	}

	result := AnalyzeConversation(conv, nil, nil)

	if result.Timestamps.InicioEfetivoAt != nil {
		t.Fatal("sem resposta humana não deveria haver início efetivo")
	}
	if !result.Timestamps.ChamadoAt.Equal(slaTime(8, 55)) {
		t.Fatalf("chamadoAt = %v, esperado 08:55", result.Timestamps.ChamadoAt)
	}
	if result.Timestamps.FinalizadoAt == nil || !result.Timestamps.FinalizadoAt.Equal(slaTime(8, 55)) {
		t.Fatalf("finalizadoAt = %v, esperado 08:55 (clamp no início)", result.Timestamps.FinalizadoAt)
	}
}

// TestAnalyzeConversationAtendenteSemTime usa o fallback de departamento sem quebrar o SLA.
func TestAnalyzeConversationAtendenteSemTime(t *testing.T) {
	conv := slaConversation("open", slaTime(8, 55))
	conv.LastActivityAt = slaTime(9, 10).Unix()

	messages := []chatwoot.Message{
		incomingMessage(1, slaTime(9, 0), "Farmácia X"),
		agentMessage(2, slaTime(9, 5), 42, "Atendente Sem Time"),
	}

	result := AnalyzeConversation(conv, messages, &chatwoot.OrganizationMap{})

	if len(result.Timeline) != 1 {
		t.Fatalf("timeline = %d segmentos, esperado 1", len(result.Timeline))
	}
	if got, want := result.Timeline[0].Department, defaultDepartment; got != want {
		t.Fatalf("departamento = %q, esperado %q", got, want)
	}
	if got, want := result.Timeline[0].FirstResponseSecs, int64(300); got != want {
		t.Fatalf("firstResponseSecs = %d, esperado %d", got, want)
	}
	if got, want := result.FinalAgentName, "Atendente Sem Time"; got != want {
		t.Fatalf("finalAgentName = %q, esperado %q", got, want)
	}
}

func TestIsClosedStatus(t *testing.T) {
	cases := map[string]bool{
		"resolved": true,
		"Resolved": true,
		" CLOSED ": true,
		"open":     false,
		"pending":  false,
		"snoozed":  false,
		"":         false,
	}

	for status, want := range cases {
		if got := isClosedStatus(status); got != want {
			t.Fatalf("isClosedStatus(%q) = %v, esperado %v", status, got, want)
		}
	}
}

