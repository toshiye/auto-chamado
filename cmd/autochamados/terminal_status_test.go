package main

import (
	"testing"

	"autochamados/internal/config"
	"autochamados/internal/erp"
	"autochamados/internal/sla"
	"autochamados/internal/storage"
)

// TestDecisionForChamadoTerminalResolvido cobre a auditoria de estado terminal: um chamado
// já encerrado no ERP (RESOLVIDO) não pode ser classificado como PATCH_EM_ANDAMENTO quando
// a conversa continua encerrada — a mudança de conteúdo é correção de timeline/descrição.
func TestDecisionForChamadoTerminalResolvido(t *testing.T) {
	runner := &Runner{
		cfg:          &config.Config{},
		responsaveis: []erp.Responsavel{{ID: 7, Nome: "Maria Silva", Usuario: "maria"}},
	}

	newCandidate := func(existingStatus, desiredStatus string, reopened bool) *ticketCandidate {
		return &ticketCandidate{
			status: desiredStatus,
			existing: &storage.TicketRecord{
				ERPTicketID:            10,
				Status:                 existingStatus,
				AtendenteResponsavelID: 7,
			},
			analysis: sla.AnalysisResult{
				FinalAgentName: "Maria Silva",
				Resolution:     sla.ResolutionInfo{Resolved: true, EndsReopened: reopened},
			},
		}
	}

	cases := []struct {
		name           string
		existingStatus string
		desiredStatus  string
		reopened       bool
		hashUnchanged  bool
		want           decisionScenario
	}{
		{
			name:           "terminal sem reabertura e hash alterado vira timeline-only",
			existingStatus: statusResolvidoERP,
			desiredStatus:  statusResolvidoERP,
			hashUnchanged:  false,
			want:           scenarioPatchSomenteTimeline,
		},
		{
			name:           "terminal com reabertura evidenciada segue como em andamento",
			existingStatus: statusResolvidoERP,
			desiredStatus:  statusResolvidoERP,
			reopened:       true,
			hashUnchanged:  false,
			want:           scenarioPatchEmAndamento,
		},
		{
			name:           "terminal com status desejado em andamento e reabertura",
			existingStatus: statusResolvidoERP,
			desiredStatus:  statusEmAndamentoERP,
			reopened:       true,
			hashUnchanged:  false,
			want:           scenarioPatchEmAndamento,
		},
		{
			name:           "terminal com status desejado em andamento sem evidencia de reabertura",
			existingStatus: statusResolvidoERP,
			desiredStatus:  statusEmAndamentoERP,
			hashUnchanged:  false,
			want:           scenarioPatchEmAndamento,
		},
		{
			name:           "em andamento com hash alterado permanece em andamento",
			existingStatus: statusEmAndamentoERP,
			desiredStatus:  statusEmAndamentoERP,
			hashUnchanged:  false,
			want:           scenarioPatchEmAndamento,
		},
		{
			name:           "em andamento encerrando segue como atualizacao de andamento",
			existingStatus: statusEmAndamentoERP,
			desiredStatus:  statusResolvidoERP,
			hashUnchanged:  false,
			want:           scenarioPatchEmAndamento,
		},
		{
			name:           "terminal com NAO_RESOLVIDO nao e tratado como encerrado",
			existingStatus: statusResolvidoERP,
			desiredStatus:  statusNaoResolvERP,
			hashUnchanged:  false,
			want:           scenarioPatchEmAndamento,
		},
		{
			name:           "terminal com hash inalterado e mesmo dono continua timeline-only",
			existingStatus: statusResolvidoERP,
			desiredStatus:  statusResolvidoERP,
			hashUnchanged:  true,
			want:           scenarioPatchSomenteTimeline,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runner.decisionFor(newCandidate(tc.existingStatus, tc.desiredStatus, tc.reopened), tc.hashUnchanged)
			if got != tc.want {
				t.Fatalf("decisionFor = %s, esperado %s", got, tc.want)
			}
		})
	}
}

// TestDecisionForTerminalSemStatusDesejado garante que a ausência de status desejado não
// rebaixa silenciosamente o cenário: sem status terminal calculado, mantém o PATCH de
// andamento (comportamento anterior).
func TestDecisionForTerminalSemStatusDesejado(t *testing.T) {
	runner := &Runner{cfg: &config.Config{}}
	candidate := &ticketCandidate{
		existing: &storage.TicketRecord{ERPTicketID: 10, Status: statusResolvidoERP},
	}
	if got := runner.decisionFor(candidate, false); got != scenarioPatchEmAndamento {
		t.Fatalf("decisionFor = %s, esperado %s", got, scenarioPatchEmAndamento)
	}
}

// TestDecisionForTerminalCorrigeDonoMantemDono garante que a auditoria de estado terminal
// não interfere no fluxo de correção de dono (hash inalterado).
func TestDecisionForTerminalCorrigeDonoMantemDono(t *testing.T) {
	runner := &Runner{
		cfg:          &config.Config{},
		responsaveis: []erp.Responsavel{{ID: 9, Nome: "Maria Silva", Usuario: "maria"}},
	}
	candidate := &ticketCandidate{
		existing: &storage.TicketRecord{
			ERPTicketID:            10,
			Status:                 statusResolvidoERP,
			AtendenteResponsavelID: 7,
		},
		analysis: sla.AnalysisResult{FinalAgentName: "Maria Silva"},
	}
	if got := runner.decisionFor(candidate, true); got != scenarioPatchCorrecaoDono {
		t.Fatalf("decisionFor = %s, esperado %s", got, scenarioPatchCorrecaoDono)
	}
}

func TestCandidateReopenedNil(t *testing.T) {
	if candidateReopened(nil) {
		t.Fatal("candidateReopened(nil) deveria ser false")
	}
	if candidateReopened(&ticketCandidate{}) {
		t.Fatal("candidate sem reabertura deveria ser false")
	}
	if !candidateReopened(&ticketCandidate{analysis: sla.AnalysisResult{Resolution: sla.ResolutionInfo{EndsReopened: true}}}) {
		t.Fatal("candidate com EndsReopened deveria ser true")
	}
}
