package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"autochamados/internal/config"
)

// TestDryRunExpectedItemsSumsAllEntrySources garante que toda entrada do relatório de
// dry-run tem origem em exatamente um contador do funil (prontos, pendência ou sem LLM).
func TestDryRunExpectedItemsSumsAllEntrySources(t *testing.T) {
	stats := cycleStats{
		created:                   2,
		updated:                   3,
		skippedUnregisteredClient: 1,
		dryRunSemLLM:              4,
	}
	if got := dryRunExpectedItems(stats); got != 10 {
		t.Fatalf("dryRunExpectedItems = %d, esperado 10", got)
	}

	onlyPending := cycleStats{skippedUnregisteredClient: 2}
	if got := dryRunExpectedItems(onlyPending); got != 2 {
		t.Fatalf("dryRunExpectedItems(pendências) = %d, esperado 2", got)
	}
}

// TestBuildDryRunReportDerivesTotalsFromCounters garante que TotalProntos vem de
// created+updated (e não de len(atendimentos)) e que os contadores do funil são expostos
// no relatório sem divergir do total.
func TestBuildDryRunReportDerivesTotalsFromCounters(t *testing.T) {
	runner := &Runner{dryRunSkipLLM: true}
	start := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	window := config.ExecutionWindow{Start: start, End: start.Add(24 * time.Hour), Source: "manual"}

	stats := cycleStats{
		captured:                  9,
		skippedFalsePositive:      1,
		withCNPJ:                  8,
		withoutCNPJ:               1,
		skipped:                   2,
		skippedBackoff:            1,
		created:                   2,
		updated:                   1,
		skippedUnregisteredClient: 1,
		dryRunSemLLM:              2,
		stage1Skip:                2,
		stage2Refresh:             1,
		stage3LLM:                 4,
		scenarioPostNovo:          2,
		scenarioPatchTimeline:     1,
		scenarioPatchDono:         1,
		llmFailed:                 3,
	}
	expected := dryRunExpectedItems(stats)
	items := make([]dryRunEntry, 0, expected)
	for i := 0; i < expected; i++ {
		items = append(items, dryRunEntry{ChatwootID: i + 1})
	}

	report := runner.buildDryRunReport(window, stats, items)

	if report.TotalProntos != 3 {
		t.Fatalf("TotalProntos = %d, esperado 3 (criados 2 + atualizados 1)", report.TotalProntos)
	}
	if report.TotalPendenciaCadastro != 1 {
		t.Fatalf("TotalPendenciaCadastro = %d, esperado 1", report.TotalPendenciaCadastro)
	}
	if report.TotalSemClassificacaoLLM != 2 {
		t.Fatalf("TotalSemClassificacaoLLM = %d, esperado 2", report.TotalSemClassificacaoLLM)
	}
	if report.TotalIgnoradoHash != 2 || report.TotalIgnoradoBackoff != 1 {
		t.Fatalf("ignorados = hash %d / backoff %d, esperado 2/1", report.TotalIgnoradoHash, report.TotalIgnoradoBackoff)
	}
	if report.TotalFalhasLLM != 3 {
		t.Fatalf("TotalFalhasLLM = %d, esperado 3", report.TotalFalhasLLM)
	}
	if !report.DryRunSkipLLM {
		t.Fatalf("DryRunSkipLLM deveria ser true no relatório")
	}
	if report.TotalProntos != report.CenarioPostNovo+report.CenarioPatchTimeline {
		t.Fatalf("TotalProntos (%d) deveria casar com os cenários de criação/atualização (%d+%d)",
			report.TotalProntos, report.CenarioPostNovo, report.CenarioPatchTimeline)
	}
	if len(report.Atendimentos) != expected {
		t.Fatalf("Atendimentos = %d, esperado %d", len(report.Atendimentos), expected)
	}
}

// TestBuildDryRunReportEmptyAtendimentosNeverNull garante que o relatório sem entradas
// serializa atendimentos como [] (nunca null), evitando quebra em consumidores do JSON.
func TestBuildDryRunReportEmptyAtendimentosNeverNull(t *testing.T) {
	runner := &Runner{}
	start := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	window := config.ExecutionWindow{Start: start, End: start, Source: "manual"}

	report := runner.buildDryRunReport(window, cycleStats{}, nil)
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal do relatório: %v", err)
	}
	if !strings.Contains(string(raw), `"atendimentos":[]`) {
		t.Fatalf("relatório vazio deveria conter atendimentos:[], obtido %s", raw)
	}
	if strings.Contains(string(raw), `"dryRunSemLLM":true`) {
		t.Fatalf("relatório fora do modo sem LLM não deveria marcar dryRunSemLLM: %s", raw)
	}
}

// TestDryRunEntrySemClassificacaoLLMJSON garante que o marcador só aparece quando true.
func TestDryRunEntrySemClassificacaoLLMJSON(t *testing.T) {
	normal, err := json.Marshal(dryRunEntry{ChatwootID: 1})
	if err != nil {
		t.Fatalf("marshal entry: %v", err)
	}
	if strings.Contains(string(normal), "semClassificacaoLLM") {
		t.Fatalf("entrada normal não deveria expor semClassificacaoLLM: %s", normal)
	}
	skipped, err := json.Marshal(dryRunEntry{ChatwootID: 2, Decisao: string(scenarioDryRunSemLLM), SemClassificacaoLLM: true})
	if err != nil {
		t.Fatalf("marshal entry sem LLM: %v", err)
	}
	if !strings.Contains(string(skipped), `"semClassificacaoLLM":true`) {
		t.Fatalf("entrada sem LLM deveria expor semClassificacaoLLM: %s", skipped)
	}
	if !strings.Contains(string(skipped), string(scenarioDryRunSemLLM)) {
		t.Fatalf("entrada sem LLM deveria expor a decisão %s: %s", scenarioDryRunSemLLM, skipped)
	}
}

// TestDryRunSkipLLMEnabledSoloEmDryRun garante que o modo sem LLM é opt-in e ignorado
// fora do dry-run (nem a flag nem a chave de config vazam para o ciclo real).
func TestDryRunSkipLLMEnabledSoloEmDryRun(t *testing.T) {
	cfgOff := &config.Config{}
	cfgOn := &config.Config{DryRunSkipLLM: true}

	cases := []struct {
		name string
		dry  bool
		opts config.CLIOptions
		cfg  *config.Config
		want bool
	}{
		{"flag fora do dry-run", false, config.CLIOptions{DryRunSkipLLM: true}, cfgOn, false},
		{"config fora do dry-run", false, config.CLIOptions{}, cfgOn, false},
		{"dry-run sem opt-in", true, config.CLIOptions{}, cfgOff, false},
		{"dry-run com flag", true, config.CLIOptions{DryRunSkipLLM: true}, cfgOff, true},
		{"dry-run com config", true, config.CLIOptions{}, cfgOn, true},
		{"dry-run com config nil", true, config.CLIOptions{}, nil, false},
		{"dry-run com flag e config nil", true, config.CLIOptions{DryRunSkipLLM: true}, nil, true},
	}
	for _, tc := range cases {
		if got := dryRunSkipLLMEnabled(tc.dry, tc.opts, tc.cfg); got != tc.want {
			t.Errorf("%s: dryRunSkipLLMEnabled = %v, esperado %v", tc.name, got, tc.want)
		}
	}
}
