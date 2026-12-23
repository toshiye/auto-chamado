package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autochamados/internal/chatwoot"
	"autochamados/internal/config"
	"autochamados/internal/llm"
)

// deadLetterCandidate moca o candidato mínimo necessário ao dead-letter (sem conversa real).
func deadLetterCandidate() *ticketCandidate {
	return &ticketCandidate{
		conversation: chatwoot.Conversation{ID: 4321, Status: "resolved"},
		sanitized: llm.SanitizedConversation{
			CNPJ:          "12345678000199",
			FormattedCNPJ: "12.345.678/0001-99",
			ContentHash:   "hash-abc",
			CompactPrompt: "Cliente: sistema travado ao emitir NF",
		},
	}
}

func TestWriteLLMDeadLetterAppendLinhaJSON(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: &config.Config{LogsDir: dir}}

	runner.writeLLMDeadLetter(deadLetterCandidate(), errors.New("erro de comunicação com a LLM"), 3, 1500*time.Millisecond)
	runner.writeLLMDeadLetter(deadLetterCandidate(), &llm.PermanentError{Err: errors.New("payload rejeitado")}, 1, 200*time.Millisecond)

	path := filepath.Join(dir, llmDeadLetterFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("dead-letter deveria ter sido criado em %s: %v", path, err)
	}

	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("esperado 1 linha JSON por falha (2), obtido %d", len(lines))
	}

	var first llmDeadLetterEntry
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("linha 1 não é JSON válido: %v", err)
	}
	if first.ChatwootID != 4321 || first.CNPJ != "12.345.678/0001-99" {
		t.Fatalf("identificação incorreta no dead-letter: %+v", first)
	}
	if first.ContentHash != "hash-abc" || first.StatusChat != "resolved" {
		t.Fatalf("metadados incorretos no dead-letter: %+v", first)
	}
	if first.Permanente {
		t.Fatalf("falha transitória não pode ser marcada como permanente: %+v", first)
	}
	if first.Tentativas != 3 || first.DurationMs != 1500 {
		t.Fatalf("diagnóstico incorreto: %+v", first)
	}
	if first.PromptChars != len([]rune("Cliente: sistema travado ao emitir NF")) {
		t.Fatalf("tamanho da transcrição incorreto: %d", first.PromptChars)
	}
	if _, err := time.Parse(time.RFC3339, first.Timestamp); err != nil {
		t.Fatalf("timestamp deveria estar em RFC3339: %q", first.Timestamp)
	}

	var second llmDeadLetterEntry
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("linha 2 não é JSON válido: %v", err)
	}
	if !second.Permanente {
		t.Fatalf("rejeição de payload deveria ser registrada como permanente: %+v", second)
	}
}

func TestWriteLLMDeadLetterNaoGravaTranscricao(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: &config.Config{LogsDir: dir}}
	runner.writeLLMDeadLetter(deadLetterCandidate(), errors.New("timeout"), 2, time.Second)

	raw, err := os.ReadFile(filepath.Join(dir, llmDeadLetterFile))
	if err != nil {
		t.Fatalf("falha ao ler dead-letter: %v", err)
	}
	if strings.Contains(string(raw), "sistema travado") {
		t.Fatal("dead-letter não pode carregar a transcrição/descrição (dados pessoais)")
	}
}

func TestWriteLLMDeadLetterNaoBloqueiaComLogsDirInvalido(t *testing.T) {
	// logs_dir apontando para um arquivo existente: MkdirAll falha e o dead-letter é apenas
	// avisado no log, sem interromper o ciclo nem derrubar o processo.
	dir := t.TempDir()
	blocker := filepath.Join(dir, "arquivo")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("preparação falhou: %v", err)
	}

	runner := &Runner{cfg: &config.Config{LogsDir: filepath.Join(blocker, "logs")}}
	runner.writeLLMDeadLetter(deadLetterCandidate(), errors.New("timeout"), 1, time.Second)
}

func TestWriteLLMDeadLetterIgnoraDryRunSemLLM(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: &config.Config{LogsDir: dir}, dryRunActive: true, dryRunSkipLLM: true}
	runner.writeLLMDeadLetter(deadLetterCandidate(), errors.New("timeout"), 1, time.Second)

	if _, err := os.Stat(filepath.Join(dir, llmDeadLetterFile)); !os.IsNotExist(err) {
		t.Fatalf("dry-run sem LLM não gera dead-letter de classificação (err=%v)", err)
	}
}

func TestWriteLLMDeadLetterTruncaErroLongo(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: &config.Config{LogsDir: dir}}
	runner.writeLLMDeadLetter(deadLetterCandidate(), errors.New(strings.Repeat("x", 900)), 1, time.Second)

	raw, err := os.ReadFile(filepath.Join(dir, llmDeadLetterFile))
	if err != nil {
		t.Fatalf("falha ao ler dead-letter: %v", err)
	}
	var entry llmDeadLetterEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		t.Fatalf("linha não é JSON válido: %v", err)
	}
	if len([]rune(entry.Erro)) > 510 {
		t.Fatalf("erro deveria ser truncado em ~500 caracteres, obtido %d", len([]rune(entry.Erro)))
	}
	if !strings.HasSuffix(entry.Erro, "...") {
		t.Fatalf("erro truncado deveria terminar em '...': %q", entry.Erro)
	}
}
