package sla

import (
	"testing"

	"autochamados/internal/chatwoot"
)

// TestExtractResolutionInfoConsolidaEventos valida o histórico resolvida -> reaberta ->
// resolvida e a extração do autor humano de cada mensagem de sistema.
func TestExtractResolutionInfoConsolidaEventos(t *testing.T) {
	messages := []chatwoot.Message{
		systemMessage(10, slaTime(9, 10), "Conversa resolvida por Maria Silva"),
		systemMessage(11, slaTime(9, 30), "Conversa reaberta por João Souza"),
		systemMessage(12, slaTime(9, 50), "Conversa resolvida por Maria Silva"),
		// Encerramento automático por inatividade não é resolução manual.
		systemMessage(13, slaTime(10, 0), "Conversa resolvida por inatividade"),
	}

	info := ExtractResolutionInfo(messages)

	if !info.Resolved {
		t.Fatal("a conversa deveria constar como resolvida")
	}
	if info.LastResolvedAt == nil || !info.LastResolvedAt.Equal(slaTime(9, 50)) {
		t.Fatalf("lastResolvedAt = %v, esperado 09:50", info.LastResolvedAt)
	}
	if got, want := info.LastResolver, "Maria Silva"; got != want {
		t.Fatalf("lastResolver = %q, esperado %q", got, want)
	}
	if info.EndsReopened {
		t.Fatal("a última resolução deveria encerrar o ciclo de reabertura")
	}
	if got, want := info.ReopenCount, 1; got != want {
		t.Fatalf("reopenCount = %d, esperado %d", got, want)
	}
	if info.LastReopenAt == nil || !info.LastReopenAt.Equal(slaTime(9, 30)) {
		t.Fatalf("lastReopenAt = %v, esperado 09:30", info.LastReopenAt)
	}
	if got, want := info.LastReopenBy, "João Souza"; got != want {
		t.Fatalf("lastReopenBy = %q, esperado %q", got, want)
	}
	if reopens := info.ReopenEvents(); len(reopens) != 1 || reopens[0].Author != "João Souza" {
		t.Fatalf("reopenEvents = %+v, esperado apenas a reabertura de João Souza", reopens)
	}
	if !info.ResolverIsHuman() {
		t.Fatal("Maria Silva deveria ser considerada atendente humana")
	}
}

// TestExtractResolutionInfoReabertaNoFim garante que EndsReopened sinaliza conversa em
// aberto após resolução.
func TestExtractResolutionInfoReabertaNoFim(t *testing.T) {
	messages := []chatwoot.Message{
		systemMessage(20, slaTime(9, 10), "Conversa resolvida por Maria Silva"),
		systemMessage(21, slaTime(9, 20), "Conversa reaberta por João Souza"),
	}

	info := ExtractResolutionInfo(messages)

	if !info.Resolved || !info.EndsReopened {
		t.Fatalf("resolved=%v endsReopened=%v, esperado ambos true", info.Resolved, info.EndsReopened)
	}
	if got, want := info.ReopenCount, 1; got != want {
		t.Fatalf("reopenCount = %d, esperado %d", got, want)
	}
	if info.LastResolvedAt == nil || !info.LastResolvedAt.Equal(slaTime(9, 10)) {
		t.Fatalf("lastResolvedAt = %v, esperado 09:10", info.LastResolvedAt)
	}
}

// TestExtractResolutionInfoIgnoraInatividade garante que encerramentos automáticos não
// viram resolução manual.
func TestExtractResolutionInfoIgnoraInatividade(t *testing.T) {
	messages := []chatwoot.Message{
		systemMessage(30, slaTime(9, 10), "Conversa resolvida por inatividade"),
		systemMessage(31, slaTime(9, 20), "Conversa encerrada por inatividade"),
	}

	info := ExtractResolutionInfo(messages)

	if info.Resolved || len(info.Events) != 0 {
		t.Fatalf("resolução=%v eventos=%d, esperado nenhum evento manual", info.Resolved, len(info.Events))
	}
}

// TestAnalyzeConversationIgnoraAtividadeTardia garante que atribuição/respostas depois da
// resolução não esticam fimEm, não criam segmentos e não sobrescrevem o responsável.
func TestAnalyzeConversationIgnoraAtividadeTardia(t *testing.T) {
	conv := slaConversation("resolved", slaTime(8, 55))
	conv.Meta.Team.ID = 3
	conv.Meta.Team.Name = "Suporte"
	conv.Meta.Assignee.ID = 9
	conv.Meta.Assignee.Name = "João Souza"
	conv.Meta.Assignee.Type = "user"
	conv.LastActivityAt = slaTime(10, 30).Unix()

	messages := []chatwoot.Message{
		incomingMessage(1, slaTime(9, 0), "Farmácia X"),
		agentMessage(2, slaTime(9, 5), 7, "Maria Silva"),
		systemMessage(3, slaTime(9, 40), "Conversa resolvida por Maria Silva"),
		// Atividade tardia após a resolução (atribuição + resposta em outro time).
		systemMessage(4, slaTime(10, 10), "Conversa atribuída a João Souza"),
		agentMessage(5, slaTime(10, 20), 9, "João Souza"),
	}

	result := AnalyzeConversation(conv, messages, slaOrganizationMap())

	if got, want := result.FinalAgentName, "Maria Silva"; got != want {
		t.Fatalf("finalAgentName = %q, esperado %q (autor da resolução)", got, want)
	}
	if got, want := result.FinalAgentID, 7; got != want {
		t.Fatalf("finalAgentID = %d, esperado %d", got, want)
	}
	if result.Timestamps.ClosedAt == nil || !result.Timestamps.ClosedAt.Equal(slaTime(9, 40)) {
		t.Fatalf("closedAt = %v, esperado 09:40", result.Timestamps.ClosedAt)
	}
	if result.Timestamps.FinalizadoAt == nil || !result.Timestamps.FinalizadoAt.Equal(slaTime(9, 40)) {
		t.Fatalf("finalizadoAt = %v, esperado 09:40", result.Timestamps.FinalizadoAt)
	}
	if len(result.Timeline) != 1 {
		t.Fatalf("timeline = %d segmentos, esperado 1 (atividade tardia ignorada)", len(result.Timeline))
	}
	if result.Timeline[0].ExitedAt == nil || !result.Timeline[0].ExitedAt.Equal(slaTime(9, 40)) {
		t.Fatalf("exitedAt = %v, esperado 09:40", result.Timeline[0].ExitedAt)
	}
	if got, want := result.Timeline[0].RetentionSecs, int64(2400); got != want {
		t.Fatalf("retentionSecs = %d, esperado %d (09:00 -> 09:40)", got, want)
	}
	if got, want := result.FinalDepartment, "Suporte"; got != want {
		t.Fatalf("finalDepartment = %q, esperado %q", got, want)
	}
}

// TestAnalyzeConversationReabertaLimpaFinalizacao garante que uma reabertura posterior
// (mesmo com status obsoleto "resolved") elimina o encerramento efetivo.
func TestAnalyzeConversationReabertaLimpaFinalizacao(t *testing.T) {
	for _, status := range []string{"open", "resolved"} {
		conv := slaConversation(status, slaTime(8, 55))
		conv.Meta.Team.ID = 3
		conv.Meta.Team.Name = "Suporte"
		conv.LastActivityAt = slaTime(10, 5).Unix()

		messages := []chatwoot.Message{
			incomingMessage(1, slaTime(9, 0), "Farmácia X"),
			agentMessage(2, slaTime(9, 5), 7, "Maria Silva"),
			systemMessage(3, slaTime(9, 40), "Conversa resolvida por Maria Silva"),
			systemMessage(4, slaTime(9, 50), "Conversa reaberta por João Souza"),
			incomingMessage(5, slaTime(10, 0), "Farmácia X"),
			agentMessage(6, slaTime(10, 5), 7, "Maria Silva"),
		}

		result := AnalyzeConversation(conv, messages, slaOrganizationMap())

		if !result.Resolution.EndsReopened {
			t.Fatalf("status=%s: endsReopened deveria ser true", status)
		}
		if result.Timestamps.ClosedAt != nil {
			t.Fatalf("status=%s: closedAt = %v, esperado nil em conversa reaberta", status, result.Timestamps.ClosedAt)
		}
		if result.Timestamps.FinalizadoAt != nil {
			t.Fatalf("status=%s: finalizadoAt = %v, esperado nil em conversa reaberta", status, result.Timestamps.FinalizadoAt)
		}
		if last := result.Timeline[len(result.Timeline)-1]; last.ExitedAt != nil {
			t.Fatalf("status=%s: último segmento não deveria estar encerrado (exitedAt=%v)", status, last.ExitedAt)
		}
	}
}

// TestAnalyzeConversationCicloResolvidaReabertaResolvida valida que o encerramento final
// vem da última resolução e mantém o último resolvedor como responsável.
func TestAnalyzeConversationCicloResolvidaReabertaResolvida(t *testing.T) {
	conv := slaConversation("resolved", slaTime(8, 55))
	conv.Meta.Team.ID = 3
	conv.Meta.Team.Name = "Suporte"
	conv.Meta.Assignee.ID = 9
	conv.Meta.Assignee.Name = "João Souza"
	conv.Meta.Assignee.Type = "user"
	conv.LastActivityAt = slaTime(11, 0).Unix()

	messages := []chatwoot.Message{
		incomingMessage(1, slaTime(9, 0), "Farmácia X"),
		agentMessage(2, slaTime(9, 5), 7, "Maria Silva"),
		systemMessage(3, slaTime(9, 40), "Conversa resolvida por Maria Silva"),
		systemMessage(4, slaTime(9, 50), "Conversa reaberta por João Souza"),
		agentMessage(5, slaTime(10, 0), 9, "João Souza"),
		systemMessage(6, slaTime(10, 15), "Conversa resolved by Maria Silva"),
	}

	result := AnalyzeConversation(conv, messages, slaOrganizationMap())

	if result.Timestamps.ClosedAt == nil || !result.Timestamps.ClosedAt.Equal(slaTime(10, 15)) {
		t.Fatalf("closedAt = %v, esperado 10:15", result.Timestamps.ClosedAt)
	}
	if result.Timestamps.FinalizadoAt == nil || !result.Timestamps.FinalizadoAt.Equal(slaTime(10, 15)) {
		t.Fatalf("finalizadoAt = %v, esperado 10:15", result.Timestamps.FinalizadoAt)
	}
	if got, want := result.FinalAgentName, "Maria Silva"; got != want {
		t.Fatalf("finalAgentName = %q, esperado %q", got, want)
	}
	if got, want := result.FinalAgentID, 7; got != want {
		t.Fatalf("finalAgentID = %d, esperado %d", got, want)
	}
	if result.Resolution.EndsReopened {
		t.Fatal("endsReopened deveria ser false após a última resolução")
	}
}
