package erp

import "testing"

// TestMatchResponsavelTiers valida os tiers exact/approx/ambiguous/none usados pelo
// cache persistente e pela governança de dono.
func TestMatchResponsavelTiers(t *testing.T) {
	responsaveis := []Responsavel{
		{ID: 61, Nome: "Vinicius (Desenvolvimento)", Usuario: "vinicius.desenvolvimento"},
		{ID: 62, Nome: "Lucas Ciaci", Usuario: "lucas.ciaci"},
		{ID: 7, Nome: "Maria Silva", Usuario: "maria.silva"},
		{ID: 8, Nome: "Maria Souza", Usuario: "maria.souza"},
	}

	assertMatch := func(name string, wantID int, wantTier ResponsavelMatchTier) {
		t.Helper()
		match := MatchResponsavel(name, responsaveis)
		if match.Tier != wantTier {
			t.Fatalf("MatchResponsavel(%q) tier = %q, esperado %q", name, match.Tier, wantTier)
		}
		if wantID == 0 {
			if match.ID != nil {
				t.Fatalf("MatchResponsavel(%q) = %d, esperado nil", name, *match.ID)
			}
			return
		}
		if match.ID == nil || *match.ID != wantID {
			t.Fatalf("MatchResponsavel(%q) = %v, esperado %d", name, match.ID, wantID)
		}
	}

	assertMatch("Maria Silva", 7, ResponsavelMatchExact)
	assertMatch("vinicius- desenvolvimento", 61, ResponsavelMatchExact)
	// Grafia aproximada de alta confiança (mesma quantidade de tokens, sem ambiguidade).
	assertMatch("Lucas Ciacii", 62, ResponsavelMatchApprox)
	// Token único com dois candidatos: nunca adivinha.
	assertMatch("Maria", 0, ResponsavelMatchAmbiguous)
	// Desconhecido.
	assertMatch("Ninguem", 0, ResponsavelMatchNone)
	// Placeholder nunca casa.
	assertMatch("Sem departamento", 0, ResponsavelMatchNone)
}

// TestMatchResponsavelAproximacaoAmbigua garante que dois candidatos igualmente próximos
// não são escolhidos ao acaso.
func TestMatchResponsavelAproximacaoAmbigua(t *testing.T) {
	responsaveis := []Responsavel{
		{ID: 62, Nome: "Lucas Ciaci", Usuario: "lucas.ciaci"},
		{ID: 63, Nome: "Lucas Ciacii", Usuario: "lucas.ciacii"},
	}

	match := MatchResponsavel("Lucas Ciacis", responsaveis)
	if match.Tier != ResponsavelMatchAmbiguous || match.ID != nil {
		t.Fatalf("match = {%v, %q}, esperado ambiguous sem ID", match.ID, match.Tier)
	}
}

// TestResponsavelCacheKeyEExists valida a chave normalizada e a checagem de catálogo.
func TestResponsavelCacheKeyEExists(t *testing.T) {
	if got, want := ResponsavelCacheKey("  VINICIUS- Desenvolvimento "), "vinicius (desenvolvimento)"; got != want {
		t.Fatalf("ResponsavelCacheKey = %q, esperado %q", got, want)
	}
	responsaveis := []Responsavel{{ID: 7, Nome: "Maria Silva"}}
	if !ResponsavelExists(7, responsaveis) {
		t.Fatal("ID 7 deveria existir no catálogo")
	}
	if ResponsavelExists(99, responsaveis) || ResponsavelExists(0, responsaveis) {
		t.Fatal("ID 99/0 não deveria existir no catálogo")
	}
}
