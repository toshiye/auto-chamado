package storage

import (
	"strings"
	"testing"
)

// TestCNPJCacheRoundTrip valida leitura/escrita e remoção do CNPJ por contact_id.
func TestCNPJCacheRoundTrip(t *testing.T) {
	store := newTestStore(t)

	if record, err := store.GetCNPJCache(501); err != nil || record != nil {
		t.Fatalf("GetCNPJCache em base vazia = %+v, err=%v; esperado nil, nil", record, err)
	}

	if err := store.SaveCNPJCache(CNPJCacheRecord{ContactID: 501, CNPJ: "12345678000195", Source: "historico"}); err != nil {
		t.Fatalf("SaveCNPJCache: %v", err)
	}
	record, err := store.GetCNPJCache(501)
	if err != nil {
		t.Fatalf("GetCNPJCache: %v", err)
	}
	if record == nil || record.CNPJ != "12345678000195" || record.Source != "historico" || record.UpdatedAt.IsZero() {
		t.Fatalf("registro inesperado: %+v", record)
	}

	if err := store.SaveCNPJCache(CNPJCacheRecord{ContactID: 501, CNPJ: "123"}); err == nil {
		t.Fatal("CNPJ inválido deveria ser recusado")
	}
	if err := store.SaveCNPJCache(CNPJCacheRecord{ContactID: 0, CNPJ: "12345678000195"}); err == nil {
		t.Fatal("contact_id inválido deveria ser recusado")
	}

	if err := store.DeleteCNPJCache(501); err != nil {
		t.Fatalf("DeleteCNPJCache: %v", err)
	}
	if record, err := store.GetCNPJCache(501); err != nil || record != nil {
		t.Fatalf("após delete: %+v, err=%v; esperado nil, nil", record, err)
	}
}

// TestResponsavelCacheRoundTrip valida a persistência do mapeamento atendente -> ID.
func TestResponsavelCacheRoundTrip(t *testing.T) {
	store := newTestStore(t)

	if record, err := store.GetResponsavelCache("maria silva"); err != nil || record != nil {
		t.Fatalf("GetResponsavelCache em base vazia = %+v, err=%v; esperado nil, nil", record, err)
	}

	if err := store.SaveResponsavelCache(ResponsavelCacheRecord{NameKey: "maria silva", ResponsavelID: 7, Tier: "exact"}); err != nil {
		t.Fatalf("SaveResponsavelCache: %v", err)
	}
	record, err := store.GetResponsavelCache("maria silva")
	if err != nil {
		t.Fatalf("GetResponsavelCache: %v", err)
	}
	if record == nil || record.ResponsavelID != 7 || record.Tier != "exact" || record.UpdatedAt.IsZero() {
		t.Fatalf("registro inesperado: %+v", record)
	}

	if err := store.SaveResponsavelCache(ResponsavelCacheRecord{NameKey: "  ", ResponsavelID: 7}); err == nil || !strings.Contains(err.Error(), "inválido") {
		t.Fatalf("chave vazia deveria ser recusada, err=%v", err)
	}
	if err := store.SaveResponsavelCache(ResponsavelCacheRecord{NameKey: "maria silva", ResponsavelID: 0}); err == nil {
		t.Fatal("ResponsavelID 0 deveria ser recusado")
	}
}
