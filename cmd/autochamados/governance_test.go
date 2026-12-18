package main

import (
	"strings"
	"testing"

	"autochamados/internal/chatwoot"
	"autochamados/internal/config"
	"autochamados/internal/erp"
	"autochamados/internal/llm"
	"autochamados/internal/sla"
	"autochamados/internal/storage"
)

func sampleResolutionWithReopen() sla.ResolutionInfo {
	resolvedAt := brTime(9, 40)
	reopenAt := brTime(9, 50)
	return sla.ResolutionInfo{
		Resolved:       true,
		LastResolvedAt: &resolvedAt,
		LastResolver:   "Maria Silva",
		LastReopenAt:   &reopenAt,
		LastReopenBy:   "João Souza",
		EndsReopened:   true,
		ReopenCount:    1,
		Events: []sla.ResolutionEvent{
			{Kind: sla.ResolutionEventResolved, Author: "Maria Silva", At: resolvedAt, MessageID: 3, Reason: "Conversa resolvida por Maria Silva"},
			{Kind: sla.ResolutionEventReopened, Author: "João Souza", At: reopenAt, MessageID: 4, Reason: "Conversa reaberta por João Souza"},
		},
	}
}

// TestStripGeneratedBlocksIdempotente garante que blocos gerados são removidos por inteiro
// a partir do primeiro marcador, preservando o texto base.
func TestStripGeneratedBlocksIdempotente(t *testing.T) {
	base := "Cliente solicitou suporte para emissão de nota."
	decorated := base + "\n\n" + marcadorHistoricoReabertura + "\n- Reaberta em 02/01/2026 09:50 por João Souza" +
		"\n\n" + marcadorRevisaoDono + "\n[" + flagResolvedorInativoKanban + "]\nResolvedor inativo."

	if got := stripGeneratedBlocks(decorated); got != base {
		t.Fatalf("stripGeneratedBlocks = %q, esperado %q", got, base)
	}
	if got := stripGeneratedBlocks(base); got != base {
		t.Fatalf("texto sem blocos não deveria mudar: %q", got)
	}
	if got := stripGeneratedBlocks("  " + base + "  "); got != base {
		t.Fatalf("trim esperado %q, obtido %q", base, got)
	}
}

// TestDecoratedDescricaoIdempotente garante que reabertura é registrada uma única vez e
// que redesenhar a descrição a partir do texto já decorado não duplica blocos.
func TestDecoratedDescricaoIdempotente(t *testing.T) {
	runner := &Runner{
		cfg: &config.Config{},
		responsaveis: []erp.Responsavel{
			{ID: 7, Nome: "Maria Silva", Usuario: "maria.silva"},
		},
		orgMap: &chatwoot.OrganizationMap{
			AgentsByID: map[int]string{7: "Maria Silva"},
		},
	}
	analysis := sampleAnalysis()
	analysis.FinalAgentName = "Maria Silva"
	conversation := chatwoot.Conversation{ID: 99, Status: "open"}
	conversation.Meta.Team.ID = 3
	conversation.Meta.Team.Name = "Suporte"
	candidate := &ticketCandidate{
		conversation: conversation,
		analysis:     analysis,
		status:       statusEmAndamentoERP,
	}
	candidate.analysis.Resolution = sampleResolutionWithReopen()

	first := runner.decoratedDescricao(candidate, "Texto base do atendimento.")
	if !strings.HasPrefix(first, "Texto base do atendimento.") {
		t.Fatalf("descrição deveria começar pelo texto base: %q", first)
	}
	if !strings.Contains(first, marcadorHistoricoReabertura) || !strings.Contains(first, "João Souza") {
		t.Fatalf("bloco de reabertura ausente: %q", first)
	}
	if strings.Contains(first, marcadorRevisaoDono) {
		t.Fatalf("não deveria haver revisão de dono com responsável resolvido: %q", first)
	}

	second := runner.decoratedDescricao(candidate, first)
	if second != first {
		t.Fatalf("decoração não é idempotente:\nprimeiro=%q\nsegundo=%q", first, second)
	}
	if strings.Count(second, marcadorHistoricoReabertura) != 1 {
		t.Fatalf("bloco de reabertura duplicado: %q", second)
	}
}

// TestResolverInativoFallbackEMarcadores valida o fallback default_responsavel_id com a
// flag de governança na descrição e no payload.
func TestResolverInativoFallbackEMarcadores(t *testing.T) {
	runner := &Runner{
		cfg: &config.Config{
			ChatwootURL:          "https://chat.exemplo.com",
			ChatwootAccountID:    12,
			DefaultResponsavelID: 99,
		},
		responsaveis: []erp.Responsavel{{ID: 7, Nome: "Maria Silva", Usuario: "maria.silva"}},
		orgMap: &chatwoot.OrganizationMap{
			AgentsByID: map[int]string{7: "Maria Silva"},
		},
	}
	analysis := sampleAnalysis()
	analysis.FinalAgentName = "Resolvedor Inativo"
	analysis.Resolution = sla.ResolutionInfo{
		Resolved:     true,
		LastResolver: "Resolvedor Inativo",
	}
	conversation := chatwoot.Conversation{ID: 101, Status: "resolved"}
	conversation.Meta.Team.ID = 3
	conversation.Meta.Team.Name = "Suporte"
	candidate := &ticketCandidate{
		conversation: conversation,
		messages:     sampleMessages(),
		sanitized:    llm.SanitizedConversation{CNPJ: "11222333000181", FormattedCNPJ: "11.222.333/0001-81", ContentHash: "abc"},
		analysis:     analysis,
		status:       statusResolvidoERP,
	}

	payload := runner.buildPayload(candidate, "0001", false, ticketFields{
		Motivo:    "Não Aplicável",
		Descricao: "Texto base.",
	})

	if payload.AtendenteResponsavel == nil || *payload.AtendenteResponsavel != 99 {
		t.Fatalf("atendenteResponsavel = %v, esperado fallback 99", payload.AtendenteResponsavel)
	}
	if !candidate.atendenteReview.ResolverInactive || !candidate.atendenteReview.UsedFallback {
		t.Fatalf("revisão de dono esperada com resolvedor inativo + fallback: %+v", candidate.atendenteReview)
	}
	descricao := payload.Descricao
	if !strings.Contains(descricao, marcadorRevisaoDono) || !strings.Contains(descricao, flagResolvedorInativoKanban) {
		t.Fatalf("descrição do payload deveria conter flag de resolvedor inativo: %q", descricao)
	}
}

// TestIgnoreFlagInRecord garante que só atendimentos já no ERP com flag de governança são
// ignorados em ciclos seguintes.
func TestIgnoreFlagInRecord(t *testing.T) {
	if _, ok := ignoreFlagInRecord(nil); ok {
		t.Fatal("registro nil não pode ser ignorado")
	}
	notInERP := &storage.TicketRecord{Descricao: marcadorRevisaoDono + "\n[" + flagResolvedorInativoKanban + "]"}
	if _, ok := ignoreFlagInRecord(notInERP); ok {
		t.Fatal("registro sem ERPTicketID não pode ser ignorado")
	}
	withFlag := &storage.TicketRecord{
		ERPTicketID: 77,
		Descricao:   "texto\n" + marcadorRevisaoDono + "\n[" + flagResolvedorInativoKanban + "]",
	}
	flag, ok := ignoreFlagInRecord(withFlag)
	if !ok || flag != flagResolvedorInativoKanban {
		t.Fatalf("flag = %q ok=%v, esperado %q", flag, ok, flagResolvedorInativoKanban)
	}
	ignored := &storage.TicketRecord{
		ERPTicketID: 78,
		Descricao:   "texto\n[IGNORAR_REVISAO_DONO]",
	}
	if flag, ok := ignoreFlagInRecord(ignored); !ok || flag != flagIgnorarRevisaoDono {
		t.Fatalf("flag = %q ok=%v, esperado %q", flag, ok, flagIgnorarRevisaoDono)
	}
}

// TestEffectiveERPStatusReaberta garante que reabertura derruba o status RESOLVIDO.
func TestEffectiveERPStatusReaberta(t *testing.T) {
	reopened := sla.ResolutionInfo{Resolved: true, EndsReopened: true}
	if got := effectiveERPStatus(statusResolvidoERP, reopened); got != statusEmAndamentoERP {
		t.Fatalf("status = %q, esperado %q", got, statusEmAndamentoERP)
	}
	if got := effectiveERPStatus(statusResolvidoERP, sla.ResolutionInfo{Resolved: true}); got != statusResolvidoERP {
		t.Fatalf("status = %q, esperado %q", got, statusResolvidoERP)
	}
	if got := effectiveERPStatus(statusEmAndamentoERP, reopened); got != statusEmAndamentoERP {
		t.Fatalf("status = %q, esperado %q", got, statusEmAndamentoERP)
	}
}

// TestCacheCNPJPersistente garante o round-trip do cache e que dry-run não persiste.
func TestCacheCNPJPersistente(t *testing.T) {
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	runner := &Runner{store: store}
	runner.rememberCNPJ(501, "11222333000181", "historico")
	if got := runner.cachedCNPJ(501); got != "11222333000181" {
		t.Fatalf("cachedCNPJ = %q, esperado 11222333000181", got)
	}
	// Outra instância lê do BadgerDB.
	other := &Runner{store: store}
	if got := other.cachedCNPJ(501); got != "11222333000181" {
		t.Fatalf("cache persistente não sobreviveu: %q", got)
	}
	// CNPJ inválido é ignorado.
	runner.rememberCNPJ(502, "123", "invalido")
	if got := runner.cachedCNPJ(502); got != "" {
		t.Fatalf("CNPJ inválido não deveria entrar no cache: %q", got)
	}
	// Dry-run não persiste no BadgerDB.
	dry := &Runner{store: store, dryRunActive: true}
	dry.rememberCNPJ(503, "11222333000181", "conversa")
	if got := (&Runner{store: store}).cachedCNPJ(503); got != "" {
		t.Fatalf("dry-run não deveria persistir CNPJ: %q", got)
	}
}
