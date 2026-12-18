package erp

import "testing"

// TestApplyResponsavelAlias garante que o mapa manual converte as variações conhecidas
// do Chatwoot para o nome canônico do Kanban e preserva nomes sem alias.
func TestApplyResponsavelAlias(t *testing.T) {
	cases := map[string]string{
		"Vinicius- Desenvolvimento":      "vinicius (desenvolvimento)",
		"vinicius - desenvolvimento":     "vinicius (desenvolvimento)",
		"  VINICIUS-   DESENVOLVIMENTO ": "vinicius (desenvolvimento)",
		"Lucas Ciacci":                   "lucas ciaci",
		"LUCAS CIACCI":                   "lucas ciaci",
		"Maria Silva":                    "Maria Silva",
		"":                               "",
	}
	for input, want := range cases {
		if got := applyResponsavelAlias(input); got != want {
			t.Fatalf("applyResponsavelAlias(%q) = %q, esperado %q", input, got, want)
		}
	}
}

// TestResolveResponsavelIDComAliases garante que os casos conhecidos (com e sem alias)
// resolvem para o ID do responsável do Kanban em vez de cair no fallback.
func TestResolveResponsavelIDComAliases(t *testing.T) {
	responsaveis := []Responsavel{
		{ID: 61, Nome: "Vinicius (Desenvolvimento)", Usuario: "vinicius.desenvolvimento"},
		{ID: 62, Nome: "Lucas Ciaci", Usuario: "lucas.ciaci"},
		{ID: 7, Nome: "Maria Silva", Usuario: "maria.silva"},
	}

	assertID := func(name string, want int) {
		t.Helper()
		id := ResolveResponsavelID(name, responsaveis)
		if want == 0 {
			if id != nil {
				t.Fatalf("ResolveResponsavelID(%q) = %d, esperado nil", name, *id)
			}
			return
		}
		if id == nil || *id != want {
			t.Fatalf("ResolveResponsavelID(%q) = %v, esperado %d", name, id, want)
		}
	}

	assertID("vinicius- desenvolvimento", 61)
	assertID("Vinicius - Desenvolvimento", 61)
	assertID("Lucas Ciacci", 62)
	assertID("lucas ciacci", 62)
	// Sem alias, os nomes normais continuam resolvendo como antes.
	assertID("Maria Silva", 7)
	// Desconhecido continua sem resolução (fallback fica a cargo do chamador).
	assertID("ninguem", 0)

	// O fallback configurado só é aplicado quando realmente não há correspondência.
	if id := ResolveResponsavelIDWithFallback("vinicius- desenvolvimento", responsaveis, 99); id == nil || *id != 61 {
		t.Fatalf("alias deveria resolver para 61 antes do fallback, obtido %v", id)
	}
	if id := ResolveResponsavelIDWithFallback("ninguem", responsaveis, 99); id == nil || *id != 99 {
		t.Fatalf("fallback esperado 99, obtido %v", id)
	}
}

// TestResolveResponsavelIDVazioComFallback garante que atendente vazio ou apenas com o
// rótulo padrão de departamento ("Sem departamento") usa o default_responsavel_id
// configurado e, sem fallback, permanece nil (atendenteResponsavel null).
func TestResolveResponsavelIDVazioComFallback(t *testing.T) {
	responsaveis := []Responsavel{
		{ID: 7, Nome: "Maria Silva", Usuario: "maria.silva"},
	}

	emptyNames := []string{"", "   ", "\t", "Sem departamento", " sem   DEPARTAMENTO ", "Sem atendente", "N/A", "Não aplicável", "-"}
	for _, name := range emptyNames {
		// Com fallback configurado: aplica o responsável padrão.
		if id := ResolveResponsavelIDWithFallback(name, responsaveis, 99); id == nil || *id != 99 {
			t.Fatalf("ResolveResponsavelIDWithFallback(%q, fallback=99) = %v, esperado 99", name, id)
		}
		// Sem fallback configurado: mantém nil para o payload enviar null.
		if id := ResolveResponsavelIDWithFallback(name, responsaveis, 0); id != nil {
			t.Fatalf("ResolveResponsavelIDWithFallback(%q, fallback=0) = %d, esperado nil", name, *id)
		}
		// A resolução direta continua devolvendo nil (fallback é responsabilidade do chamador).
		if id := ResolveResponsavelID(name, responsaveis); id != nil {
			t.Fatalf("ResolveResponsavelID(%q) = %d, esperado nil", name, *id)
		}
	}

	// Nome válido nunca cai no fallback, mesmo com default configurado.
	if id := ResolveResponsavelIDWithFallback("Maria Silva", responsaveis, 99); id == nil || *id != 7 {
		t.Fatalf("nome válido deveria resolver para 7 antes do fallback, obtido %v", id)
	}
}
