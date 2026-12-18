package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"autochamados/internal/config"
	"autochamados/internal/storage"
)

// pendingRegistrationMarker identifica, no BadgerDB, o registro cacheado de uma conversa
// que apenas aguarda o cadastro do cliente no ERP. O registro guarda a classificação da
// LLM sem ERPTicketID e sem Attempts (sem backoff), permitindo reavaliar a pendência a
// cada ciclo no estágio 2 do funil (0 tokens de LLM) até o cliente existir no ERP.
const pendingRegistrationMarker = "cliente_sem_cadastro_no_erp"

// pendingSummaryMaxRunes limita o tamanho do resumo textual no artefato de pendências.
const pendingSummaryMaxRunes = 1000

// pendingRegistrationEntry representa uma conversa cujo POST de atendimento foi adiado
// porque o cliente (CNPJ) ainda não existe no ERP. Não existe verbo ERP associado.
type pendingRegistrationEntry struct {
	DetectedAt           string `json:"detectedAt"`
	ChatwootID           int    `json:"chatwootId"`
	LinkWhatsapp         string `json:"linkWhatsapp"`
	CNPJ                 string `json:"cnpj"`
	NomePessoaAtendida   string `json:"nomePessoaAtendida"`
	Telefone             string `json:"telefone"`
	Email                string `json:"email"`
	DepartamentoFinal    string `json:"departamentoFinal"`
	AtendenteResponsavel string `json:"atendenteResponsavel"`
	StatusERP            string `json:"statusERP"`
	Motivo               string `json:"motivo"`
	Resumo               string `json:"resumo"`
}

// pendingRegistrationReport é o envelope JSON gravado por ciclo no diretório de pendências.
type pendingRegistrationReport struct {
	GeneratedAt string                     `json:"generatedAt"`
	Total       int                        `json:"total"`
	Pendencias  []pendingRegistrationEntry `json:"pendencias"`
}

// pendingRegistrationCSVHeader define as colunas do CSV (UTF-8 com BOM) de pendências.
var pendingRegistrationCSVHeader = []string{
	"chatwootId", "linkWhatsapp", "cnpj", "nomePessoaAtendida", "telefone", "email",
	"departamentoFinal", "atendenteResponsavel", "statusERP", "motivo", "resumo", "detectedAt",
}

// isPendingRegistration indica registro cacheado apenas por pendência de cadastro de
// cliente: sem ERPTicketID, com classificação LLM e com o marcador de pendência.
func isPendingRegistration(rec *storage.TicketRecord) bool {
	if rec == nil || rec.ERPTicketID > 0 {
		return false
	}
	return strings.TrimSpace(rec.LastError) == pendingRegistrationMarker && hasCachedLLMFields(rec)
}

// pendingRegistrationDir resolve o diretório do artefato de pendências de cadastro.
func (r *Runner) pendingRegistrationDir() string {
	if r != nil && r.cfg != nil {
		if dir := strings.TrimSpace(r.cfg.PendingRegistrationDir); dir != "" {
			return dir
		}
	}
	return config.DefaultPendingRegistrationDir()
}

// pendingSummary achata espaços/quebras de linha e limita o tamanho do resumo.
func pendingSummary(text string) string {
	cleaned := strings.Join(strings.Fields(text), " ")
	runes := []rune(cleaned)
	if len(runes) > pendingSummaryMaxRunes {
		return string(runes[:pendingSummaryMaxRunes]) + "..."
	}
	return cleaned
}

// csvSafe neutraliza quebras de linha (CSV íntegro) e prefixos de fórmula do Excel.
func csvSafe(value string) string {
	cleaned := strings.Join(strings.Fields(value), " ")
	if cleaned == "" {
		return ""
	}
	switch cleaned[0] {
	case '=', '+', '-', '@':
		return "'" + cleaned
	}
	return cleaned
}

// newPendingRegistrationEntry monta a pendência de cadastro a partir do candidato.
func (r *Runner) newPendingRegistrationEntry(c *ticketCandidate, fields ticketFields, departamento string) pendingRegistrationEntry {
	cnpj := strings.TrimSpace(c.sanitized.FormattedCNPJ)
	if cnpj == "" {
		cnpj = strings.TrimSpace(c.sanitized.CNPJ)
	}
	return pendingRegistrationEntry{
		DetectedAt:           time.Now().In(config.BrLocation).Format(time.RFC3339),
		ChatwootID:           c.conversation.ID,
		LinkWhatsapp:         strings.TrimSpace(r.conversationLink(c.conversation.ID)),
		CNPJ:                 cnpj,
		NomePessoaAtendida:   strings.TrimSpace(fields.NomePessoaAtendida),
		Telefone:             strings.TrimSpace(c.conversation.Meta.Contact.PhoneNumber),
		Email:                strings.TrimSpace(c.conversation.Meta.Contact.Email),
		DepartamentoFinal:    departamento,
		AtendenteResponsavel: strings.TrimSpace(c.analysis.FinalAgentName),
		StatusERP:            c.status,
		Motivo:               strings.TrimSpace(fields.Motivo),
		Resumo:               pendingSummary(fields.Descricao),
	}
}

// deferPendingRegistration registra a conversa como pendência de cadastro de cliente em
// vez de criar o atendimento com codigoCliente vazio. Em dry-run o item também aparece no
// relatório (ClienteExiste=false, decisão PENDENTE_CADASTRO); fora do dry-run a
// classificação LLM é cacheada no BadgerDB sem ERPTicketID e sem backoff.
func (r *Runner) deferPendingRegistration(c *ticketCandidate, fields ticketFields, dryRun bool) {
	if c == nil {
		return
	}
	departamento := r.departamentoFinalFor(c)
	if dryRun {
		r.dryRunMu.Lock()
		r.dryRunItems = append(r.dryRunItems, dryRunEntry{
			ChatwootID:           c.conversation.ID,
			ERPTicketID:          dryRunERPTicketID(c.existing),
			ChatwootStatus:       c.conversation.Status,
			AtendenteResponsavel: strings.TrimSpace(c.analysis.FinalAgentName),
			DepartamentoFinal:    departamento,
			ClienteExiste:        false,
			TransferSummary:      c.analysis.TransferSummary,
			Decisao:              string(scenarioPendenteCadastro),
			PayloadERP:           r.buildPayload(c, "", true, fields),
		})
		r.dryRunMu.Unlock()
	} else {
		r.cachePendingRegistration(c, fields)
	}

	entry := r.newPendingRegistrationEntry(c, fields, departamento)
	r.pendingMu.Lock()
	r.pendingItems = append(r.pendingItems, entry)
	r.pendingMu.Unlock()

	c.deferredPending = true
	log.Printf("[PENDENCIA CADASTRO] Conversa %d (CNPJ %s): cliente inexistente no ERP; POST do atendimento adiado. Pendência registrada (status previsto: %s, departamento: %s).",
		c.conversation.ID, entry.CNPJ, entry.StatusERP, entry.DepartamentoFinal)
}

// cachePendingRegistration grava a classificação já obtida pela LLM com ERPTicketID=0 e
// o marcador de pendência de cadastro (Attempts zerado: sem backoff).
func (r *Runner) cachePendingRegistration(c *ticketCandidate, fields ticketFields) {
	if r.store == nil || c == nil || r.dryRunActive {
		return
	}
	rec := r.buildRecord(c, 0, "", fields)
	rec.LastError = pendingRegistrationMarker
	if id := r.atendenteResponsavelFor(c); id != nil {
		rec.AtendenteResponsavelID = *id
	}
	if err := r.store.SaveTicket(rec); err != nil {
		log.Printf("[AVISO STORAGE] Falha ao registrar pendência de cadastro da conversa %d: %v", c.conversation.ID, err)
	}
}

// writePendingRegistrationFile grava as pendências do ciclo em JSON e CSV (UTF-8 com BOM)
// com nomes carimbados por timestamp. Devolve os caminhos gravados e o total de itens.
func (r *Runner) writePendingRegistrationFile() (string, int, error) {
	r.pendingMu.Lock()
	entries := make([]pendingRegistrationEntry, len(r.pendingItems))
	copy(entries, r.pendingItems)
	r.pendingMu.Unlock()
	if len(entries) == 0 {
		return "", 0, nil
	}

	dir := r.pendingRegistrationDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", len(entries), fmt.Errorf("falha ao criar %s: %w", dir, err)
	}

	base := filepath.Join(dir, fmt.Sprintf("pendencias_cadastro_%s", time.Now().In(config.BrLocation).Format("20060102_150405")))
	report := pendingRegistrationReport{
		GeneratedAt: time.Now().In(config.BrLocation).Format(time.RFC3339),
		Total:       len(entries),
		Pendencias:  entries,
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", len(entries), err
	}
	jsonPath := base + ".json"
	if err := os.WriteFile(jsonPath, raw, 0o644); err != nil {
		return "", len(entries), err
	}

	csvPath := base + ".csv"
	if err := writePendingRegistrationCSV(csvPath, entries); err != nil {
		return jsonPath, len(entries), err
	}
	return jsonPath + " / " + csvPath, len(entries), nil
}

// writePendingRegistrationCSV grava o CSV de pendências com BOM UTF-8 (Excel pt-BR).
func writePendingRegistrationCSV(path string, entries []pendingRegistrationEntry) error {
	var buf bytes.Buffer
	buf.WriteString("\ufeff")
	w := csv.NewWriter(&buf)
	if err := w.Write(pendingRegistrationCSVHeader); err != nil {
		return err
	}
	for _, e := range entries {
		row := []string{
			strconv.Itoa(e.ChatwootID),
			csvSafe(e.LinkWhatsapp),
			csvSafe(e.CNPJ),
			csvSafe(e.NomePessoaAtendida),
			csvSafe(e.Telefone),
			csvSafe(e.Email),
			csvSafe(e.DepartamentoFinal),
			csvSafe(e.AtendenteResponsavel),
			csvSafe(e.StatusERP),
			csvSafe(e.Motivo),
			csvSafe(e.Resumo),
			csvSafe(e.DetectedAt),
		}
		if err := w.Write(row); err != nil {
			return err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}
