package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// conteudoValido é o JSON mínimo do schema devolvido pela LLM nos testes de reparo.
const conteudoValido = `{"nomePessoaAtendida":"Maria","descricao":"Erro ao emitir NF","motivo":"Dúvida","motivos":["Dúvida"],"assuntos":{"Dúvida":["Fiscal"]},"rede":null}`

func TestParseLLMAnalysisContentInterpretaJSONLimpo(t *testing.T) {
	analysis, err := parseLLMAnalysisContent(conteudoValido)
	if err != nil {
		t.Fatalf("JSON limpo deveria ser interpretado: %v", err)
	}
	if analysis.Descricao != "Erro ao emitir NF" {
		t.Fatalf("descrição inesperada: %q", analysis.Descricao)
	}
	if len(analysis.Motivos) != 1 || analysis.Motivos[0] != "Dúvida" {
		t.Fatalf("motivos inesperados: %v", analysis.Motivos)
	}
}

func TestParseLLMAnalysisContentRemoveMarkdownFence(t *testing.T) {
	content := "```json\n" + conteudoValido + "\n```"
	analysis, err := parseLLMAnalysisContent(content)
	if err != nil {
		t.Fatalf("bloco markdown deveria ser aceito: %v", err)
	}
	if analysis.Motivo != "Dúvida" {
		t.Fatalf("motivo inesperado: %q", analysis.Motivo)
	}
}

func TestParseLLMAnalysisContentAceitaTextoAoRedor(t *testing.T) {
	content := "Claro! Segue a análise:\n" + conteudoValido + "\nQualquer dúvida, estou à disposição."
	analysis, err := parseLLMAnalysisContent(content)
	if err != nil {
		t.Fatalf("texto ao redor do objeto deveria ser tolerado: %v", err)
	}
	if analysis.Descricao != "Erro ao emitir NF" {
		t.Fatalf("descrição inesperada: %q", analysis.Descricao)
	}
}

func TestParseLLMAnalysisContentAceitaFenceNoMeioDoTexto(t *testing.T) {
	content := "Resultado:\n```json\n" + conteudoValido + "\n```\nFim."
	if _, err := parseLLMAnalysisContent(content); err != nil {
		t.Fatalf("fence no meio do texto deveria ser tolerado: %v", err)
	}
}

func TestParseLLMAnalysisContentCorrigeVirgulaFinal(t *testing.T) {
	content := `{"nomePessoaAtendida":"Maria","descricao":"Erro ao emitir NF","motivo":"Dúvida","motivos":["Dúvida",],"assuntos":{"Dúvida":["Fiscal",]},}`
	analysis, err := parseLLMAnalysisContent(content)
	if err != nil {
		t.Fatalf("vírgula final deveria ser corrigida: %v", err)
	}
	if len(analysis.Motivos) != 1 {
		t.Fatalf("motivos inesperados: %v", analysis.Motivos)
	}
}

func TestParseLLMAnalysisContentCorrigeDelimitadorTrocado(t *testing.T) {
	// Reproduz o erro real "invalid character ')' after array element".
	content := `{"nomePessoaAtendida":null,"descricao":"Erro ao emitir NF","motivo":"Dúvida","motivos":["Dúvida","Fiscal"),"assuntos":{"Dúvida":["Fiscal"]},"rede":null}`
	analysis, err := parseLLMAnalysisContent(content)
	if err != nil {
		t.Fatalf("delimitador trocado deveria ser corrigido: %v", err)
	}
	if len(analysis.Motivos) != 2 {
		t.Fatalf("motivos inesperados: %v", analysis.Motivos)
	}
}

func TestParseLLMAnalysisContentCorrigeQuebraDeLinhaEmString(t *testing.T) {
	// Quebra de linha literal dentro de string gera "invalid character '\n' in string literal".
	content := "{\"nomePessoaAtendida\":\"Maria\",\"descricao\":\"Linha 1\nLinha 2\",\"motivo\":\"Dúvida\",\"motivos\":[\"Dúvida\"],\"assuntos\":{\"Dúvida\":[\"Fiscal\"]},\"rede\":null}"
	analysis, err := parseLLMAnalysisContent(content)
	if err != nil {
		t.Fatalf("quebra de linha literal deveria ser escapada: %v", err)
	}
	if !strings.Contains(analysis.Descricao, "Linha 1") || !strings.Contains(analysis.Descricao, "Linha 2") {
		t.Fatalf("descrição perdeu conteúdo: %q", analysis.Descricao)
	}
}

func TestParseLLMAnalysisContentCorrigeAspasSimples(t *testing.T) {
	content := `{'nomePessoaAtendida':'Maria','descricao':'Erro ao emitir NF','motivo':'Dúvida','motivos':['Dúvida'],'assuntos':{'Dúvida':['Fiscal']},'rede':null}`
	analysis, err := parseLLMAnalysisContent(content)
	if err != nil {
		t.Fatalf("aspas simples deveriam ser convertidas: %v", err)
	}
	if analysis.Motivo != "Dúvida" {
		t.Fatalf("motivo inesperado: %q", analysis.Motivo)
	}
}

func TestParseLLMAnalysisContentPreservaChavesDentroDeString(t *testing.T) {
	content := `{"nomePessoaAtendida":null,"descricao":"Erro no relatório {fechado} do sistema","motivo":"Dúvida","motivos":["Dúvida"],"assuntos":{"Dúvida":["Fiscal"]},"rede":null}`
	analysis, err := parseLLMAnalysisContent(content)
	if err != nil {
		t.Fatalf("chaves dentro de string não podem quebrar o recorte: %v", err)
	}
	if !strings.Contains(analysis.Descricao, "{fechado}") {
		t.Fatalf("descrição truncada: %q", analysis.Descricao)
	}
}

func TestParseLLMAnalysisContentIrrecuperavelDevolveInvalidLLMJSONError(t *testing.T) {
	_, err := parseLLMAnalysisContent("Não consegui entender a conversa, desculpe.")
	if err == nil {
		t.Fatal("resposta sem JSON deveria falhar")
	}

	var jsonErr *invalidLLMJSONError
	if !errors.As(err, &jsonErr) {
		t.Fatalf("erro deveria ser *invalidLLMJSONError, obtido: %T", err)
	}
	if IsPermanent(err) {
		t.Fatalf("JSON inválido é falha transitória (retry corretivo + dead-letter), não permanente: %v", err)
	}
	if jsonErr.Length == 0 {
		t.Fatal("Length deveria registrar o tamanho do conteúdo original")
	}
	if !strings.Contains(jsonErr.Snippet, "Não consegui") {
		t.Fatalf("snippet deveria preservar o trecho para diagnóstico: %q", jsonErr.Snippet)
	}
	if !strings.Contains(err.Error(), "JSON da LLM") {
		t.Fatalf("mensagem de erro inesperada: %v", err)
	}
}

func TestParseLLMAnalysisContentJSONQuebradoDevolveInvalidLLMJSONError(t *testing.T) {
	_, err := parseLLMAnalysisContent(`{"descricao":"sem fechamento"`)
	if err == nil {
		t.Fatal("JSON truncado deveria falhar")
	}
	var jsonErr *invalidLLMJSONError
	if !errors.As(err, &jsonErr) {
		t.Fatalf("erro deveria ser *invalidLLMJSONError, obtido: %T", err)
	}
}

func TestParseLLMAnalysisContentVazioDevolveInvalidLLMJSONError(t *testing.T) {
	_, err := parseLLMAnalysisContent("   ")
	if err == nil {
		t.Fatal("conteúdo vazio deveria falhar")
	}
	if !errors.As(err, new(*invalidLLMJSONError)) {
		t.Fatalf("erro deveria ser *invalidLLMJSONError, obtido: %T", err)
	}
}

func TestCallLLMFazNoMaximoUmRetryCorretivo(t *testing.T) {
	var mu sync.Mutex
	chamadas := 0
	var payloads [][]byte

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := json.Marshal(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "desculpe, não consegui classificar"}}},
		})
		if err != nil {
			t.Errorf("falha ao serializar resposta: %v", err)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		chamadas++
		payloads = append(payloads, raw)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)

	client := newTestClient(t, server.URL, 6000)
	out := client.ProcessOne(context.Background(), AnalysisJob{
		ChatwootID:    77,
		CNPJ:          "12345678000199",
		ContentHash:   "hash",
		CompactPrompt: "Cliente: dúvida sobre relatório",
	})

	if out.Err == nil {
		t.Fatal("conteúdo sem JSON deveria falhar mesmo após o retry corretivo")
	}
	var jsonErr *invalidLLMJSONError
	if !errors.As(out.Err, &jsonErr) {
		t.Fatalf("erro final deveria ser *invalidLLMJSONError, obtido: %T (%v)", out.Err, out.Err)
	}
	if IsPermanent(out.Err) {
		t.Fatalf("falha de JSON deve permanecer transitória: %v", out.Err)
	}

	mu.Lock()
	total := chamadas
	requisicoes := append([][]byte(nil), payloads...)
	mu.Unlock()

	if total != 2 {
		t.Fatalf("esperado 1 chamada + 1 retry corretivo (2 no total), obtido %d", total)
	}
	if out.Attempts != 1 {
		t.Fatalf("retry corretivo não pode contar como nova tentativa de rate limit, attempts = %d", out.Attempts)
	}
	if len(requisicoes) != 2 {
		t.Fatalf("esperado capturar 2 payloads, obtido %d", len(requisicoes))
	}

	var primeira map[string]any
	if err := json.Unmarshal(requisicoes[0], &primeira); err != nil {
		t.Fatalf("payload da primeira chamada não é JSON: %v", err)
	}
	if _, enviou := primeira["temperature"]; enviou {
		t.Fatalf("primeira chamada não deve forçar temperature: %v", primeira["temperature"])
	}

	var segunda map[string]any
	if err := json.Unmarshal(requisicoes[1], &segunda); err != nil {
		t.Fatalf("payload do retry corretivo não é JSON: %v", err)
	}
	temp, ok := segunda["temperature"].(float64)
	if !ok {
		t.Fatalf("retry corretivo deveria enviar temperature numérica, obtido: %v", segunda["temperature"])
	}
	if temp < 0 || temp > 0.2 {
		t.Fatalf("temperature do retry corretivo deveria ser baixa (0–0.2), obtido %v", temp)
	}

	systemPrompt := ""
	if msgs, ok := segunda["messages"].([]any); ok && len(msgs) > 0 {
		if first, ok := msgs[0].(map[string]any); ok {
			systemPrompt, _ = first["content"].(string)
		}
	}
	if !strings.Contains(systemPrompt, "NÃO era um JSON válido") {
		t.Fatal("retry corretivo deveria reforçar o formato na mensagem de sistema")
	}
}

func TestCallLLMRecuperaComRetryCorretivo(t *testing.T) {
	var mu sync.Mutex
	chamadas := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		chamadas++
		atual := chamadas
		mu.Unlock()

		content := "não consegui, tentei de novo"
		if atual >= 2 {
			content = conteudoValido
		}
		body, err := json.Marshal(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
		if err != nil {
			t.Errorf("falha ao serializar resposta: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)

	client := newTestClient(t, server.URL, 6000)
	// O catálogo do ERP não está carregado neste teste: o importante é que o JSON do retry
	// foi interpretado (finalizeAnalysis pode ou não rejeitar motivos fora do catálogo).
	out := client.ProcessOne(context.Background(), AnalysisJob{
		ChatwootID:    78,
		CNPJ:          "12345678000199",
		ContentHash:   "hash",
		CompactPrompt: "Cliente: erro ao emitir NF",
	})

	mu.Lock()
	total := chamadas
	mu.Unlock()
	if total != 2 {
		t.Fatalf("esperado 2 chamadas (original + retry corretivo), obtido %d", total)
	}

	var jsonErr *invalidLLMJSONError
	if errors.As(out.Err, &jsonErr) {
		t.Fatalf("JSON válido no retry não pode resultar em erro de JSON: %v", out.Err)
	}
	if out.Err != nil && !IsPermanent(out.Err) {
		t.Fatalf("erro inesperado após retry bem-sucedido: %v", out.Err)
	}
	if out.Err == nil && out.Descricao == "" {
		t.Fatal("descrição deveria ter sido preenchida a partir do JSON do retry")
	}
}
