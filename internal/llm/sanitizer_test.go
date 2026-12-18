package llm

import (
	"errors"
	"strings"
	"testing"

	"autochamados/internal/chatwoot"
)

func fakeHistory(cnpjText string) *chatwoot.ContactHistory {
	return &chatwoot.ContactHistory{
		Messages: []chatwoot.ContactHistoryMessage{
			{Message: chatwoot.Message{ID: 1, Content: "bom dia, segue o documento " + cnpjText, MessageType: 0}},
		},
	}
}

func TestResolveCNPJWithFallback(t *testing.T) {
	conv := chatwoot.Conversation{ID: 10, ContactID: 999, Status: "open"}
	msgs := []chatwoot.Message{{ID: 1, Content: "bom dia, preciso de ajuda", MessageType: 0}}

	// Sem CNPJ na conversa atual e sem histórico -> descarte permitido.
	res := ResolveCNPJWithFallback(conv, msgs, nil)
	if !res.ShouldDiscard() {
		t.Fatalf("esperado descarte sem histórico, obtido %+v", res)
	}

	lookup := func(contactID, exclude, max int, extract func(string) (string, bool)) (*chatwoot.ContactHistory, string, error) {
		if contactID != 999 || exclude != 10 {
			t.Fatalf("parâmetros inesperados no lookup: contact=%d exclude=%d", contactID, exclude)
		}
		history := fakeHistory("11.222.333/0001-81")
		found, _ := ExtractCNPJInTexts(history.TextSources())
		return history, found, nil
	}

	res = ResolveCNPJWithFallback(conv, msgs, lookup)
	if res.ShouldDiscard() || res.CNPJ != "11222333000181" {
		t.Fatalf("esperado CNPJ do histórico, obtido %+v", res)
	}
	if res.Source != CNPJSourceHistory || res.FormattedCNPJ != "11.222.333/0001-81" {
		t.Fatalf("origem/formatacão inesperada: %+v", res)
	}

	// Conversa atual tem prioridade sobre o histórico.
	msgsWithCNPJ := []chatwoot.Message{{ID: 1, Content: "meu cnpj 11.444.777/0001-61", MessageType: 0}}
	res = ResolveCNPJWithFallback(conv, msgsWithCNPJ, lookup)
	if res.CNPJ != "11444777000161" || res.Source != CNPJSourceCurrent {
		t.Fatalf("esperado CNPJ da conversa atual, obtido %+v", res)
	}

	failing := func(contactID, exclude, max int, extract func(string) (string, bool)) (*chatwoot.ContactHistory, string, error) {
		return nil, "", errors.New("boom")
	}
	res = ResolveCNPJWithFallback(conv, msgs, failing)
	if !res.ShouldDiscard() || len(res.Warnings) == 0 {
		t.Fatalf("esperado descarte com aviso, obtido %+v", res)
	}

	sanitized, res := BuildCompactTranscriptWithFallback(conv, msgs, lookup)
	if !strings.Contains(sanitized.CompactPrompt, "11.222.333/0001-81") || res.CNPJ == "" {
		t.Fatalf("prompt sem CNPJ histórico: %q", sanitized.CompactPrompt)
	}
}

func assertMasterDetail(out *AnalysisOutput) error {
	allowed := make(map[string]bool, len(out.Motivos))
	for _, m := range out.Motivos {
		allowed[m] = true
	}
	for key := range out.Assuntos {
		if !allowed[key] {
			return errors.New("chave de assuntos fora de motivos: " + key)
		}
	}
	return nil
}

func testCatalogRules() CatalogRules {
	return CatalogRules{
		ValidMotivos: map[string]string{
			"análise de relatórios": "Análise de relatórios",
			"curva abc":             "Curva ABC",
			"não aplicável":         "Não Aplicável",
			"inatividade":           "Inatividade",
		},
		ValidAssuntos: map[string]map[string]string{
			"Análise de relatórios": {"relatórios gerenciais": "Relatórios gerenciais"},
			"Curva ABC":             {"curva abc de vendas": "Curva ABC de vendas"},
			"Não Aplicável":         {"orientações fora do escopo": "Orientações fora do escopo"},
			"Inatividade":           {"sem resposta do cliente": "Sem resposta do cliente"},
		},
		SubjectOrder: map[string][]string{
			"Análise de relatórios": {"Relatórios gerenciais"},
			"Curva ABC":             {"Curva ABC de vendas"},
			"Não Aplicável":         {"Orientações fora do escopo"},
			"Inatividade":           {"Sem resposta do cliente"},
		},
		FallbackMotivo:     "Não Aplicável",
		NaoAplicavelMotivo: "Não Aplicável",
		InatividadeMotivo:  "Inatividade",
	}
}

func TestAlignAnalysisToCatalog(t *testing.T) {
	rules := testCatalogRules()

	// Motivo válido citado apenas em assuntos entra em motivos (sem chave órfã).
	out := &AnalysisOutput{
		Motivo:   "Análise de relatórios",
		Motivos:  []string{"Análise de relatórios"},
		Assuntos: map[string][]string{"Curva ABC": {"Curva ABC de vendas"}},
	}
	AlignAnalysisToCatalog(out, rules)
	if len(out.Motivos) != 2 || out.Motivos[0] != "Análise de relatórios" || out.Motivos[1] != "Curva ABC" {
		t.Fatalf("motivos inesperados: %+v", out.Motivos)
	}
	if err := assertMasterDetail(out); err != nil {
		t.Fatal(err)
	}

	// Motivo sem assunto selecionado recebe o primeiro assunto oficial do catálogo.
	out = &AnalysisOutput{Motivo: "Análise de relatórios", Motivos: []string{"Análise de relatórios"}}
	AlignAnalysisToCatalog(out, rules)
	if got := out.Assuntos["Análise de relatórios"]; len(got) != 1 || got[0] != "Relatórios gerenciais" {
		t.Fatalf("assuntos inesperados: %+v", out.Assuntos)
	}

	// Motivo inventado não existe no catálogo -> fallback não técnico.
	out = &AnalysisOutput{
		Motivo:   "Motivo Inventado",
		Motivos:  []string{"Motivo Inventado"},
		Assuntos: map[string][]string{"Motivo Inventado": {"X"}},
	}
	AlignAnalysisToCatalog(out, rules)
	if out.Motivo != "Não Aplicável" || len(out.Motivos) != 1 {
		t.Fatalf("esperado fallback não técnico, obtido %+v", out)
	}
	if err := assertMasterDetail(out); err != nil {
		t.Fatal(err)
	}
}

func TestApplyDemandOverride(t *testing.T) {
	rules := testCatalogRules()

	greeting := AnalyzeDemand("Conversa #1 | Status: open\nHistorico:\n[2026-01-01 10:00] Cliente: bom dia\n[2026-01-01 10:01] Cliente: segue meu cnpj 11.222.333/0001-81")
	out := &AnalysisOutput{
		Motivo:   "Análise de relatórios",
		Motivos:  []string{"Análise de relatórios"},
		Assuntos: map[string][]string{"Análise de relatórios": {"Relatórios gerenciais"}},
	}
	ApplyDemandOverride(out, rules, greeting)
	if out.Motivo != "Não Aplicável" || len(out.Assuntos["Não Aplicável"]) != 1 {
		t.Fatalf("esperado Não Aplicável alinhado, obtido %+v", out)
	}

	inactive := AnalyzeDemand("Conversa #2 | Status: resolved\nHistorico:\n[2026-01-01 10:00] Cliente: bom dia\n[2026-01-01 10:40] Sistema: conversa encerrada por inatividade")
	out = &AnalysisOutput{Descricao: "sem demanda"}
	ApplyDemandOverride(out, rules, inactive)
	if out.Motivo != "Inatividade" || !strings.Contains(out.Descricao, inactivityNote) {
		t.Fatalf("esperado Inatividade com nota, obtido %+v", out)
	}
}

func TestScrubSensitiveText(t *testing.T) {
	desc := "Acesso remoto via anydesk 123 456 789 com senha 1234. Telefone (11) 91234-5678. Cliente do CNPJ 11.222.333/0001-81."
	got := scrubSensitiveText(desc)

	for _, leaked := range []string{"1234", "123 456 789", "91234-5678"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("dado sensível %q não removido: %q", leaked, got)
		}
	}
	if !strings.Contains(got, "11.222.333/0001-81") {
		t.Fatalf("CNPJ deveria ser preservado: %q", got)
	}
}

func TestSanitizePersonNameHygiene(t *testing.T) {
	keep := map[string]string{
		"Bom dia, João Silva": "João Silva",
		"Olá! Maria Souza":    "Maria Souza",
	}
	for input, want := range keep {
		value := input
		if got := sanitizePersonName(&value); got == nil || *got != want {
			t.Fatalf("%q -> esperado %q, obtido %v", input, want, got)
		}
	}

	drop := []string{
		"LTDA", "GRUPOFARMA", "Grupo Farma LTDA", "Maria ADM", "Rede Farma",
		"COD 123", "codigo 55", "Bom dia", "CNPJ 11.222.333/0001-81", "ADM",
	}
	for _, input := range drop {
		value := input
		if got := sanitizePersonName(&value); got != nil {
			t.Fatalf("%q deveria ser descartado, obtido %q", input, *got)
		}
	}

	if got := sanitizePersonName(nil); got != nil {
		t.Fatalf("nil deveria permanecer nil")
	}
}
