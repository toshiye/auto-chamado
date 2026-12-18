package storage

import (
	"encoding/json"
	"testing"
	"time"
)

// newTestStore abre um BadgerDB temporário e garante o fechamento ao final do teste.
func newTestStore(t *testing.T) *Store {
	t.Helper()

	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open retornou erro inesperado: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close retornou erro inesperado: %v", err)
		}
	})

	return store
}

func TestSyncStateRoundTrip(t *testing.T) {
	store := newTestStore(t)

	state, err := store.GetSyncState()
	if err != nil {
		t.Fatalf("GetSyncState em base vazia retornou erro: %v", err)
	}
	if state != nil {
		t.Fatalf("GetSyncState em base vazia = %+v, esperado nil", state)
	}

	now := time.Now().Truncate(time.Second)
	want := SyncState{
		LastSuccessAt:    now,
		LastRunAt:        now.Add(time.Minute),
		LastStatus:       "SUCESSO",
		LastErrorMessage: "",
		LastCreatedCount: 3,
		LastUpdatedCount: 2,
		LastSkippedCount: 1,
	}
	if err := store.SaveSyncState(want); err != nil {
		t.Fatalf("SaveSyncState retornou erro inesperado: %v", err)
	}

	got, err := store.GetSyncState()
	if err != nil {
		t.Fatalf("GetSyncState retornou erro inesperado: %v", err)
	}
	if got == nil {
		t.Fatal("GetSyncState = nil após SaveSyncState")
	}
	if !got.LastRunAt.Equal(want.LastRunAt) {
		t.Fatalf("LastRunAt = %v, esperado %v", got.LastRunAt, want.LastRunAt)
	}
	if got.LastStatus != want.LastStatus || got.LastCreatedCount != want.LastCreatedCount ||
		got.LastUpdatedCount != want.LastUpdatedCount || got.LastSkippedCount != want.LastSkippedCount {
		t.Fatalf("estado = %+v, esperado %+v", *got, want)
	}
}

func TestSaveAndGetTicket(t *testing.T) {
	store := newTestStore(t)

	rede := "Rede A"
	entered := time.Now().Truncate(time.Second)
	rec := TicketRecord{
		ChatwootID:         101,
		ERPTicketID:        9001,
		CNPJ:               "12345678000199",
		CodigoCliente:      "42",
		Status:             "ABERTO",
		ContentHash:        "hash-1",
		NomePessoaAtendida: "Maria",
		Descricao:          "Erro ao emitir NF",
		Motivo:             "Fiscal",
		Motivos:            []string{"Fiscal"},
		Assuntos:           json.RawMessage(`{"Fiscal":["NF"]}`),
		Rede:               &rede,
		SLATimeline: []DepartmentSLA{{
			Department: "Suporte",
			AgentID:    10,
			AgentName:  "Alice",
			EnteredAt:  entered,
		}},
		Attempts:  2,
		LastError: "falha anterior",
	}

	if err := store.SaveTicket(rec); err != nil {
		t.Fatalf("SaveTicket retornou erro inesperado: %v", err)
	}

	got, err := store.GetTicket(101)
	if err != nil {
		t.Fatalf("GetTicket retornou erro inesperado: %v", err)
	}
	if got == nil {
		t.Fatal("GetTicket = nil após SaveTicket")
	}
	if got.ERPTicketID != 9001 || got.CNPJ != rec.CNPJ || got.Status != "ABERTO" {
		t.Fatalf("registro recuperado = %+v, esperado %+v", *got, rec)
	}
	if got.SyncedAt.IsZero() {
		t.Fatal("SaveTicket deveria preencher SyncedAt")
	}
	if got.Attempts != 2 || got.LastError != "falha anterior" {
		t.Fatalf("cache negativo não persistiu: Attempts=%d LastError=%q", got.Attempts, got.LastError)
	}
	if string(got.Assuntos) != string(rec.Assuntos) {
		t.Fatalf("Assuntos = %s, esperado %s", got.Assuntos, rec.Assuntos)
	}
	if got.Rede == nil || *got.Rede != "Rede A" {
		t.Fatalf("Rede = %v, esperado \"Rede A\"", got.Rede)
	}
	if len(got.SLATimeline) != 1 || got.SLATimeline[0].Department != "Suporte" ||
		!got.SLATimeline[0].EnteredAt.Equal(entered) {
		t.Fatalf("SLATimeline = %+v, esperado um departamento Suporte em %v", got.SLATimeline, entered)
	}

	missing, err := store.GetTicket(999)
	if err != nil {
		t.Fatalf("GetTicket de chave ausente retornou erro: %v", err)
	}
	if missing != nil {
		t.Fatalf("GetTicket de chave ausente = %+v, esperado nil", missing)
	}
}

func TestSaveTicketMaintainsReverseERPIndex(t *testing.T) {
	store := newTestStore(t)

	if err := store.SaveTicket(TicketRecord{ChatwootID: 7, ERPTicketID: 555}); err != nil {
		t.Fatalf("SaveTicket retornou erro inesperado: %v", err)
	}

	got, err := store.GetTicketByERPTicketID(555)
	if err != nil {
		t.Fatalf("GetTicketByERPTicketID retornou erro inesperado: %v", err)
	}
	if got == nil || got.ChatwootID != 7 {
		t.Fatalf("GetTicketByERPTicketID(555) = %+v, esperado ChatwootID 7", got)
	}

	// O atendimento do ERP mudou de identificador: o índice reverso antigo deve sumir.
	if err := store.SaveTicket(TicketRecord{ChatwootID: 7, ERPTicketID: 777}); err != nil {
		t.Fatalf("SaveTicket (novo ERP ID) retornou erro inesperado: %v", err)
	}

	if old, err := store.GetTicketByERPTicketID(555); err != nil {
		t.Fatalf("GetTicketByERPTicketID(555) retornou erro inesperado: %v", err)
	} else if old != nil {
		t.Fatalf("índice reverso antigo deveria ter sido removido, obtido %+v", old)
	}

	if current, err := store.GetTicketByERPTicketID(777); err != nil {
		t.Fatalf("GetTicketByERPTicketID(777) retornou erro inesperado: %v", err)
	} else if current == nil || current.ChatwootID != 7 {
		t.Fatalf("GetTicketByERPTicketID(777) = %+v, esperado ChatwootID 7", current)
	}

	if invalid, err := store.GetTicketByERPTicketID(0); err != nil {
		t.Fatalf("GetTicketByERPTicketID(0) retornou erro inesperado: %v", err)
	} else if invalid != nil {
		t.Fatalf("GetTicketByERPTicketID(0) = %+v, esperado nil", invalid)
	}
}

func TestDeleteTicketMapping(t *testing.T) {
	store := newTestStore(t)

	if err := store.SaveTicket(TicketRecord{ChatwootID: 3, ERPTicketID: 33}); err != nil {
		t.Fatalf("SaveTicket retornou erro inesperado: %v", err)
	}
	if err := store.DeleteTicketMapping(3); err != nil {
		t.Fatalf("DeleteTicketMapping retornou erro inesperado: %v", err)
	}

	if rec, err := store.GetTicket(3); err != nil {
		t.Fatalf("GetTicket retornou erro inesperado: %v", err)
	} else if rec != nil {
		t.Fatalf("GetTicket após remoção = %+v, esperado nil", rec)
	}
	if rec, err := store.GetTicketByERPTicketID(33); err != nil {
		t.Fatalf("GetTicketByERPTicketID retornou erro inesperado: %v", err)
	} else if rec != nil {
		t.Fatalf("índice reverso deveria ter sido removido, obtido %+v", rec)
	}

	// Remoções repetidas ou inválidas não devem falhar.
	if err := store.DeleteTicketMapping(3); err != nil {
		t.Fatalf("DeleteTicketMapping repetido retornou erro inesperado: %v", err)
	}
	if err := store.DeleteTicketMapping(0); err != nil {
		t.Fatalf("DeleteTicketMapping(0) retornou erro inesperado: %v", err)
	}
}

func TestListTicketsByPeriod(t *testing.T) {
	store := newTestStore(t)

	start := time.Date(2026, time.March, 10, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	inside := start.Add(2 * time.Hour)
	outside := start.Add(72 * time.Hour)

	records := []TicketRecord{
		{ChatwootID: 1, ERPTicketID: 11, SLATimeline: []DepartmentSLA{{Department: "Suporte", EnteredAt: inside}}},
		{ChatwootID: 2, ERPTicketID: 22, SLATimeline: []DepartmentSLA{{Department: "Suporte", EnteredAt: outside}}},
	}
	for _, rec := range records {
		if err := store.SaveTicket(rec); err != nil {
			t.Fatalf("SaveTicket(%d) retornou erro inesperado: %v", rec.ChatwootID, err)
		}
	}
	// Sem timeline o filtro usa SyncedAt (agora), portanto fica fora da janela de março/2026.
	if err := store.SaveTicket(TicketRecord{ChatwootID: 3, ERPTicketID: 33}); err != nil {
		t.Fatalf("SaveTicket(3) retornou erro inesperado: %v", err)
	}

	got, err := store.ListTicketsByPeriod(start, end)
	if err != nil {
		t.Fatalf("ListTicketsByPeriod retornou erro inesperado: %v", err)
	}
	if len(got) != 1 || got[0].ChatwootID != 1 {
		t.Fatalf("ListTicketsByPeriod = %+v, esperado apenas o chamado 1", got)
	}

	empty, err := store.ListTicketsByPeriod(start.Add(240*time.Hour), start.Add(264*time.Hour))
	if err != nil {
		t.Fatalf("ListTicketsByPeriod (janela vazia) retornou erro inesperado: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("ListTicketsByPeriod (janela vazia) = %+v, esperado vazio", empty)
	}
}
