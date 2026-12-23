package main

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"autochamados/internal/config"
	"autochamados/internal/llm"
)

// llmDeadLetterFile é o arquivo compacto (JSON Lines) onde as falhas de classificação da LLM
// são registradas para reprocessamento manual. Fica em logs_dir, fora do BadgerDB, para não
// misturar com o cache negativo do funil.
const llmDeadLetterFile = "llm_dead_letter.jsonl"

// deadLetterMu serializa os appends no arquivo (escritas pequenas em O_APPEND).
var deadLetterMu sync.Mutex

// llmDeadLetterEntry é uma linha do dead-letter. Não carrega a transcrição nem a descrição
// (podem conter dados pessoais): apenas o suficiente para localizar e reexecutar o job.
type llmDeadLetterEntry struct {
	Timestamp   string `json:"ts"`
	ChatwootID  int    `json:"chatwootId"`
	CNPJ        string `json:"cnpj,omitempty"`
	StatusChat  string `json:"chatwootStatus,omitempty"`
	ContentHash string `json:"contentHash,omitempty"`
	PromptChars int    `json:"tamanhoTranscricao"`
	Permanente  bool   `json:"permanente"`
	Tentativas  int    `json:"tentativas,omitempty"`
	DurationMs  int64  `json:"duracaoMs,omitempty"`
	Erro        string `json:"erro"`
}

// writeLLMDeadLetter anota a falha da LLM em logs_dir/llm_dead_letter.jsonl. É um artefato
// NÃO-BLOQUEANTE: qualquer erro de I/O é apenas logado, nunca interrompe o ciclo nem impede
// que recordFailure aplique o backoff no BadgerDB.
func (r *Runner) writeLLMDeadLetter(c *ticketCandidate, cause error, attempts int, elapsed time.Duration) {
	if r == nil || c == nil || cause == nil || r.cfg == nil {
		return
	}
	// Sem LLM chamada (dry-run sem LLM) não há falha de classificação a arquivar.
	if r.dryRunSkipLLM {
		return
	}

	cnpj := strings.TrimSpace(c.sanitized.FormattedCNPJ)
	if cnpj == "" {
		cnpj = strings.TrimSpace(c.sanitized.CNPJ)
	}

	entry := llmDeadLetterEntry{
		Timestamp:   time.Now().In(config.BrLocation).Format(time.RFC3339),
		ChatwootID:  c.conversation.ID,
		CNPJ:        cnpj,
		StatusChat:  strings.TrimSpace(c.conversation.Status),
		ContentHash: strings.TrimSpace(c.sanitized.ContentHash),
		PromptChars: len([]rune(c.sanitized.CompactPrompt)),
		Permanente:  llm.IsPermanent(cause),
		Tentativas:  attempts,
		DurationMs:  elapsed.Milliseconds(),
		Erro:        truncateFailure(cause),
	}

	raw, err := json.Marshal(entry)
	if err != nil {
		log.Printf("[AVISO DEAD-LETTER] Falha ao serializar a falha da conversa %d: %v", c.conversation.ID, err)
		return
	}

	dir := strings.TrimSpace(r.cfg.LogsDir)
	if dir == "" {
		dir = defaultLogsDirFallback
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("[AVISO DEAD-LETTER] Falha ao criar %s: %v", dir, err)
		return
	}

	path := filepath.Join(dir, llmDeadLetterFile)
	deadLetterMu.Lock()
	defer deadLetterMu.Unlock()

	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		log.Printf("[AVISO DEAD-LETTER] Falha ao abrir %s: %v", path, err)
		return
	}
	defer file.Close()

	if _, err := file.Write(append(raw, '\n')); err != nil {
		log.Printf("[AVISO DEAD-LETTER] Falha ao gravar em %s: %v", path, err)
		return
	}
	log.Printf("[DEAD-LETTER LLM] Conversa %d registrada em %s (permanente=%v, tentativas=%d).",
		c.conversation.ID, path, entry.Permanente, entry.Tentativas)
}

// defaultLogsDirFallback vale quando logs_dir não está preenchido no config (mesmo padrão
// de writeFailureAlert).
const defaultLogsDirFallback = "./logs"
