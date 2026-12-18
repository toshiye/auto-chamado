package erp

import (
	"encoding/json"
	"strings"
	"testing"

	"autochamados/internal/storage"
)

// TestUpdatePayloadReaberturaLimpaFinalizacao garante que um atendimento que sai de
// RESOLVIDO para EM_ANDAMENTO envia null explícito em dataFinalizacao/horaFinalizacao.
func TestUpdatePayloadReaberturaLimpaFinalizacao(t *testing.T) {
	existing := &storage.TicketRecord{
		ChatwootID:         55,
		ERPTicketID:        77,
		CNPJ:               "12.345.678/0001-95",
		CodigoCliente:      "123",
		Status:             "RESOLVIDO",
		Descricao:          "atendimento original",
		Motivo:             "Suporte",
		Motivos:            []string{"Suporte"},
		Assuntos:           json.RawMessage(`{"Suporte":["Dúvida"]}`),
		NomePessoaAtendida: "Maria",
	}
	current := &atendimentoDetalhe{
		ID:                 77,
		CodigoCliente:      "123",
		CNPJ:               stringPtr("12.345.678/0001-95"),
		NomePessoaAtendida: "Maria",
		DataChamado:        "2026-01-05",
		HoraChamado:        "09:15",
		DataInicioEfetivo:  "2026-01-05",
		HoraInicioEfetivo:  "09:20",
		DataFinalizacao:    "2026-01-05",
		HoraFinalizacao:    "09:40",
		Motivo:             "Suporte",
		Motivos:            []string{"Suporte"},
		Assuntos:           json.RawMessage(`{"Suporte":["Dúvida"]}`),
		Descricao:          "atendimento original",
		Status:             "RESOLVIDO",
	}

	reopened := TicketPayload{
		CodigoCliente:      "123",
		CNPJ:               stringPtr("12.345.678/0001-95"),
		NomePessoaAtendida: stringPtr("Maria"),
		DataChamado:        "2026-01-05",
		HoraChamado:        "09:15",
		DataInicioEfetivo:  "2026-01-05",
		HoraInicioEfetivo:  "09:20",
		Motivo:             "Suporte",
		Motivos:            []string{"Suporte"},
		Assuntos:           map[string][]string{"Suporte": {"Dúvida"}},
		Descricao:          "atendimento original",
		Status:             "EM_ANDAMENTO",
		// DataFinalizacao/HoraFinalizacao ausentes: conversa reaberta.
	}

	update, notes := buildUpdatePayload(existing, current, reopened)
	if update.DataFinalizacao == nil || !update.DataFinalizacao.forceNull {
		t.Fatalf("dataFinalizacao deveria ser null explícito: %+v", update.DataFinalizacao)
	}
	if update.HoraFinalizacao == nil || !update.HoraFinalizacao.forceNull {
		t.Fatalf("horaFinalizacao deveria ser null explícito: %+v", update.HoraFinalizacao)
	}
	if update.Status == nil || *update.Status != "EM_ANDAMENTO" {
		t.Fatalf("status reaberto deveria ser enviado: %+v", update.Status)
	}
	foundNote := false
	for _, note := range notes {
		if strings.Contains(note, "reaberto") {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("notas deveriam explicar a reabertura: %v", notes)
	}

	raw, err := json.Marshal(update)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"dataFinalizacao":null`) || !strings.Contains(string(raw), `"horaFinalizacao":null`) {
		t.Fatalf("JSON deveria conter null explícito de finalização: %s", raw)
	}
}

// TestUpdatePayloadResolvidoSemFinalizacaoNaoLimpa garante que o caminho normal de
// resolução não envia null quando o ERP já tem finalização gravada (preserva histórico).
func TestUpdatePayloadResolvidoSemFinalizacaoNaoLimpa(t *testing.T) {
	existing := &storage.TicketRecord{ERPTicketID: 77, Status: "EM_ANDAMENTO", CodigoCliente: "123"}
	current := &atendimentoDetalhe{
		ID:              77,
		CodigoCliente:   "123",
		DataChamado:     "2026-01-05",
		HoraChamado:     "09:15",
		DataFinalizacao: "2026-01-05",
		HoraFinalizacao: "09:40",
		Status:          "EM_ANDAMENTO",
	}
	payload := TicketPayload{CodigoCliente: "123", Status: "RESOLVIDO", Descricao: "ok"}

	update, _ := buildUpdatePayload(existing, current, payload)
	if update.DataFinalizacao != nil || update.HoraFinalizacao != nil {
		t.Fatalf("finalização existente não pode ser sobrescrita/limpa: %+v %+v", update.DataFinalizacao, update.HoraFinalizacao)
	}
}
