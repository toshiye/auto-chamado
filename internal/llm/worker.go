package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"autochamados/internal/chatwoot"
	"autochamados/internal/config"
	"autochamados/internal/erp"
)

const (
	defaultWorkers           = 4
	defaultRequestsPerMinute = 120
	maxAttempts              = 4
	baseBackoff              = 2 * time.Second
	maxBackoff               = 45 * time.Second
	requestTimeout           = 180 * time.Second
	maxPayloadBytes          = 1 << 20 // 1 MB

	// motivoNaoAplicavel agrupa atendimentos sem demanda técnica de sistema.
	motivoNaoAplicavel = "Não Aplicável"
	// motivoInatividade agrupa encerramentos por falta de resposta do cliente.
	motivoInatividade = "Inatividade"
)

var (
	// errUnclassifiableAnalysis impede gravar no ERP um chamado sem motivo válido: quando nem
	// o catálogo nem a categoria não técnica resolvem o motivo, o job falha em vez de gerar
	// payload inconsistente (400/422 de master-detail).
	errUnclassifiableAnalysis = errors.New("análise sem motivo válido no catálogo do ERP (nem categoria não técnica disponível)")

	// inactivityNotePattern localiza a frase padronizada de inatividade para removê-la quando
	// a transcrição não comprova o encerramento por falta de resposta do cliente.
	inactivityNotePattern = regexp.MustCompile(`(?i)cliente\s+inativ[oa]\s+por\s+mais\s+de\s+\d+\s*minutos[.,;:]?\s*conversa\s+encerrada\.?`)
	// multiSpacePattern colapsa espaços/tabulações repetidos depois da remoção da frase.
	multiSpacePattern = regexp.MustCompile(`[ \t]{2,}`)
)

type AnalysisJob struct {
	ChatwootID      int
	CNPJ            string
	ContentHash     string
	CompactPrompt   string
	TransferSummary string
}

type AnalysisOutput struct {
	ChatwootID         int
	ContentHash        string
	NomePessoaAtendida *string
	Descricao          string
	Motivo             string
	Motivos            []string
	Assuntos           map[string][]string
	Rede               *string
	Attempts           int
	// Duration é o tempo total gasto no job (inclui retries de rate limit e o retry
	// corretivo de JSON). Usado no dead-letter para diagnóstico.
	Duration time.Duration
	Err      error
}

// JobPreparation consolida a conversa saneada, a resolução de CNPJ (com fallback histórico) e
// o job pronto para o pool da LLM. O descarte por falta de CNPJ só é autorizado depois de
// esgotada a conversa atual E o histórico do contato (CNPJResolution.ShouldDiscard).
type JobPreparation struct {
	Job        AnalysisJob
	Sanitized  SanitizedConversation
	Resolution CNPJResolution
	Discard    bool
	Reason     string
}

// PrepareAnalysisJob prepara o job de análise seguindo o baseline do monólito: resolve o CNPJ
// com fallback no histórico do contato ANTES de qualquer descarte, compacta a transcrição,
// gera o ContentHash (sem incluir o status, preservando 0 tokens quando só o status muda) e
// mantém o prompt enxuto do estágio 3 do funil.
//
// O chamador pode preencher Job.TransferSummary quando a conversa veio de transferência entre
// departamentos. Quando prep.Discard é falso, o job está apto ao pool; quando é verdadeiro,
// prep.Reason explica o descarte (somente após esgotar conversa atual + histórico).
func PrepareAnalysisJob(conv chatwoot.Conversation, messages []chatwoot.Message, lookup HistoryLookup) JobPreparation {
	sanitized, resolution := BuildCompactTranscriptWithFallback(conv, messages, lookup)

	prep := JobPreparation{
		Sanitized:  sanitized,
		Resolution: resolution,
		Job: AnalysisJob{
			ChatwootID:    conv.ID,
			CNPJ:          resolution.CNPJ,
			ContentHash:   sanitized.ContentHash,
			CompactPrompt: sanitized.CompactPrompt,
		},
	}

	if len(resolution.Warnings) > 0 {
		log.Printf("[LLM] Conversa %d: avisos do histórico do contato: %s",
			conv.ID, strings.Join(resolution.Warnings, " | "))
	}
	if resolution.Source == CNPJSourceHistory {
		log.Printf("[LLM] Conversa %d: CNPJ %s recuperado do histórico do contato %d.",
			conv.ID, resolution.FormattedCNPJ, resolution.ContactID)
	}

	if resolution.ShouldDiscard() {
		prep.Discard = true
		prep.Reason = "CNPJ válido não encontrado na conversa atual nem no histórico do contato"
		return prep
	}

	if strings.TrimSpace(sanitized.CompactPrompt) == "" {
		prep.Discard = true
		prep.Reason = "transcrição vazia após o saneamento (sem mensagens utilizáveis)"
	}

	return prep
}

type llmAnalysis struct {
	NomePessoaAtendida *string             `json:"nomePessoaAtendida"`
	Descricao          string              `json:"descricao"`
	Motivo             string              `json:"motivo"`
	Motivos            []string            `json:"motivos"`
	Assuntos           map[string][]string `json:"assuntos"`
	Rede               *string             `json:"rede"`
}

type llmMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type llmResponseFormat struct {
	Type string `json:"type"`
}

type llmRequest struct {
	Model          string             `json:"model"`
	Messages       []llmMessage       `json:"messages"`
	ResponseFormat *llmResponseFormat `json:"response_format,omitempty"`
	// Temperature só é enviada no retry corretivo de JSON inválido (schema estrito).
	Temperature *float64 `json:"temperature,omitempty"`
}

type llmResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

type apiError struct {
	StatusCode int
	Body       string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("erro LLM %d: %s", e.StatusCode, e.Body)
}

func (e *apiError) retryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= http.StatusInternalServerError
}

// PermanentError marca falhas determinísticas que não se resolvem repetindo o job
// imediatamente (transcrição vazia, payload inválido, rejeição 400/422 ou análise sem motivo
// válido no catálogo). O funil usa IsPermanent para registrar a falha com log explícito,
// deixando o cache negativo/backoff controlar quando o ticket será reavaliado.
type PermanentError struct {
	Err error
}

func (e *PermanentError) Error() string {
	if e == nil || e.Err == nil {
		return "falha permanente na análise da LLM"
	}
	return e.Err.Error()
}

func (e *PermanentError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsPermanent informa se a falha é definitiva para o job atual (não adianta repetir já).
func IsPermanent(err error) bool {
	var permanent *PermanentError
	return errors.As(err, &permanent)
}

// markPermanent embrulha o erro como permanente sem duplicar o marcador.
func markPermanent(err error) error {
	if err == nil || IsPermanent(err) {
		return err
	}
	return &PermanentError{Err: err}
}

type Client struct {
	cfg        *config.Config
	httpClient *http.Client
	workers    int

	catalogText        string
	redesText          string
	validMotivos       map[string]string
	validAssuntos      map[string]map[string]string
	subjectOrder       map[string][]string
	fallbackMotivo     string
	naoAplicavelMotivo string
	inatividadeMotivo  string
	validRedes         map[string]string
	catMu              sync.RWMutex

	limiter     chan struct{}
	limiterStop chan struct{}
	closeOnce   sync.Once
}

func NewClient(cfg *config.Config) *Client {
	// worker_cpu_percent (quando configurado) dimensiona o pool; senão mantém llm_workers,
	// preservando os valores fixos legados.
	workers := cfg.WorkerPoolSize(cfg.LLMWorkers)
	if workers <= 0 {
		workers = defaultWorkers
	}

	rpm := cfg.LLMRequestsPerMinute
	if rpm <= 0 {
		rpm = defaultRequestsPerMinute
	}

	interval := time.Minute / time.Duration(rpm)
	if interval < time.Millisecond {
		interval = time.Millisecond
	}

	c := &Client{
		cfg:           cfg,
		httpClient:    &http.Client{Timeout: requestTimeout},
		workers:       workers,
		validMotivos:  make(map[string]string),
		validAssuntos: make(map[string]map[string]string),
		subjectOrder:  make(map[string][]string),
		validRedes:    make(map[string]string),
		limiter:       make(chan struct{}, 1),
		limiterStop:   make(chan struct{}),
	}

	c.limiter <- struct{}{}
	go c.pace(interval)

	log.Printf("[LLM] Pool iniciado com %d workers e limite de %d requisições/minuto.", workers, rpm)
	return c
}

// SetCatalog indexa o catálogo oficial do ERP para o prompt e para validação estrita pós-LLM.
func (c *Client) SetCatalog(motivos []erp.Motivo, redes []string) {
	var sb strings.Builder
	vMotivos := make(map[string]string, len(motivos))
	vAssuntos := make(map[string]map[string]string, len(motivos))
	subjectOrder := make(map[string][]string, len(motivos))
	var naoAplicavel, inatividade, duvidasGerais, outros string

	for _, m := range motivos {
		desc := strings.TrimSpace(m.Descricao)
		if desc == "" {
			continue
		}
		vMotivos[strings.ToLower(desc)] = desc
		vAssuntos[desc] = make(map[string]string, len(m.Assuntos))

		sb.WriteString(fmt.Sprintf("- Motivo: %q\n", desc))
		if len(m.Assuntos) > 0 {
			subs := make([]string, 0, len(m.Assuntos))
			ordered := make([]string, 0, len(m.Assuntos))
			for _, a := range m.Assuntos {
				aDesc := strings.TrimSpace(a.Descricao)
				if aDesc == "" {
					continue
				}
				vAssuntos[desc][strings.ToLower(aDesc)] = aDesc
				ordered = append(ordered, aDesc)
				subs = append(subs, fmt.Sprintf("%q", aDesc))
			}
			if len(ordered) > 0 {
				subjectOrder[desc] = ordered
				sb.WriteString("  Assuntos permitidos: " + strings.Join(subs, ", ") + "\n")
			} else {
				sb.WriteString("  Assuntos permitidos: Nenhum\n")
			}
		} else {
			sb.WriteString("  Assuntos permitidos: Nenhum\n")
		}

		folded := foldText(desc)
		switch {
		case strings.Contains(folded, "nao aplicavel") || strings.Contains(folded, "nao se aplica"):
			if naoAplicavel == "" {
				naoAplicavel = desc
			}
		case strings.HasPrefix(folded, "inatividade") || folded == "inativo":
			if inatividade == "" {
				inatividade = desc
			}
		case strings.Contains(folded, "duvidas gerais"):
			if duvidasGerais == "" {
				duvidasGerais = desc
			}
		case strings.HasPrefix(folded, "outros") || folded == "outro":
			if outros == "" {
				outros = desc
			}
		}
	}

	// Fallback sempre não técnico: nunca escolher um motivo técnico arbitrário do catálogo.
	fallback := naoAplicavel
	if fallback == "" {
		fallback = duvidasGerais
	}
	if fallback == "" {
		fallback = outros
	}

	vRedes := make(map[string]string, len(redes))
	cleanRedes := make([]string, 0, len(redes))
	for _, r := range redes {
		trimmed := strings.TrimSpace(r)
		if trimmed != "" {
			vRedes[strings.ToLower(trimmed)] = trimmed
			cleanRedes = append(cleanRedes, trimmed)
		}
	}

	c.catMu.Lock()
	c.catalogText = strings.TrimSpace(sb.String())
	c.redesText = strings.Join(cleanRedes, ", ")
	c.validMotivos = vMotivos
	c.validAssuntos = vAssuntos
	c.subjectOrder = subjectOrder
	c.fallbackMotivo = fallback
	c.naoAplicavelMotivo = naoAplicavel
	c.inatividadeMotivo = inatividade
	c.validRedes = vRedes
	c.catMu.Unlock()
}

func (c *Client) getCatalog() (string, string) {
	c.catMu.RLock()
	defer c.catMu.RUnlock()
	return c.catalogText, c.redesText
}

// sanitizeAgainstCatalog garante que motivo, motivos, assuntos e rede existam exatamente no ERP.
// A regra de consistência master-detail fica em sanitizer.go (AlignAnalysisToCatalog).
func (c *Client) sanitizeAgainstCatalog(out *AnalysisOutput) {
	AlignAnalysisToCatalog(out, c.catalogRules())
}

// catalogRules devolve um snapshot imutável do catálogo oficial já carregado.
func (c *Client) catalogRules() CatalogRules {
	c.catMu.RLock()
	defer c.catMu.RUnlock()

	return CatalogRules{
		ValidMotivos:       c.validMotivos,
		ValidAssuntos:      c.validAssuntos,
		SubjectOrder:       c.subjectOrder,
		FallbackMotivo:     c.fallbackMotivo,
		NaoAplicavelMotivo: c.naoAplicavelMotivo,
		InatividadeMotivo:  c.inatividadeMotivo,
		ValidRedes:         c.validRedes,
	}
}

// normalizeAssuntos limpa chaves e itens de "assuntos" quando o catálogo ainda não foi
// carregado: remove espaços extras, descarta entradas vazias e elimina duplicidades.
func normalizeAssuntos(assuntos map[string][]string) map[string][]string {
	if len(assuntos) == 0 {
		return nil
	}

	type assuntoEntry struct {
		label string
		subs  []string
		seen  map[string]bool
	}

	entries := make(map[string]*assuntoEntry, len(assuntos))
	order := make([]string, 0, len(assuntos))

	for rawMotivo, rawSubs := range assuntos {
		motivo := collapseSpaces(rawMotivo)
		if motivo == "" {
			continue
		}

		key := strings.ToLower(motivo)
		entry, ok := entries[key]
		if !ok {
			entry = &assuntoEntry{label: motivo, seen: make(map[string]bool, len(rawSubs))}
			entries[key] = entry
			order = append(order, key)
		}

		for _, rawSub := range rawSubs {
			sub := collapseSpaces(rawSub)
			if sub == "" {
				continue
			}
			subKey := strings.ToLower(sub)
			if entry.seen[subKey] {
				continue
			}
			entry.seen[subKey] = true
			entry.subs = append(entry.subs, sub)
		}
	}

	normalized := make(map[string][]string, len(entries))
	for _, key := range order {
		entry := entries[key]
		if len(entry.subs) == 0 {
			continue
		}
		normalized[entry.label] = entry.subs
	}

	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

// pruneOrphanAssuntos remove assuntos de motivos inexistentes quando o catálogo ainda não foi carregado.
func pruneOrphanAssuntos(assuntos map[string][]string, motivos []string) map[string][]string {
	if len(assuntos) == 0 || len(motivos) == 0 {
		return nil
	}

	allowed := make(map[string]bool, len(motivos))
	for _, motivo := range motivos {
		allowed[strings.ToLower(strings.TrimSpace(motivo))] = true
	}

	filtered := make(map[string][]string, len(assuntos))
	for motivo, subs := range assuntos {
		cleanKey := collapseSpaces(motivo)
		if cleanKey == "" || len(subs) == 0 || !allowed[strings.ToLower(cleanKey)] {
			continue
		}
		filtered[cleanKey] = subs
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

// applyNonTechnicalClassification troca a classificação técnica por uma categoria não técnica.
// A regra fica em sanitizer.go (ApplyNonTechnicalClassification).
func (c *Client) applyNonTechnicalClassification(out *AnalysisOutput, preferred string, withInactivityNote bool) {
	ApplyNonTechnicalClassification(out, c.catalogRules(), preferred, withInactivityNote)
}

// applyDemandOverride impede motivos técnicos quando não existe demanda real de sistema.
func (c *Client) applyDemandOverride(out *AnalysisOutput, sig DemandSignals) {
	ApplyDemandOverride(out, c.catalogRules(), sig)
}

func (c *Client) pace(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-c.limiterStop:
			return
		case <-ticker.C:
			select {
			case c.limiter <- struct{}{}:
			default:
			}
		}
	}
}

func (c *Client) Close() {
	c.closeOnce.Do(func() {
		close(c.limiterStop)
		c.httpClient.CloseIdleConnections()
	})
}

func (c *Client) Workers() int {
	return c.workers
}

func (c *Client) acquire(ctx context.Context) error {
	select {
	case <-c.limiter:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) ProcessBatch(ctx context.Context, jobs []AnalysisJob) []AnalysisOutput {
	outputs := make([]AnalysisOutput, len(jobs))
	if len(jobs) == 0 {
		return outputs
	}

	startTime := time.Now()
	workers := c.workers
	if workers > len(jobs) {
		workers = len(jobs)
	}

	indexCh := make(chan int)
	var wg sync.WaitGroup

	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for idx := range indexCh {
				outputs[idx] = c.ProcessOne(ctx, jobs[idx])
			}
		}()
	}

	dispatched := 0
feed:
	for idx := range jobs {
		select {
		case indexCh <- idx:
			dispatched++
		case <-ctx.Done():
			break feed
		}
	}
	close(indexCh)
	wg.Wait()

	cancellation := ctx.Err()
	if cancellation == nil {
		cancellation = context.Canceled
	}
	for idx := dispatched; idx < len(jobs); idx++ {
		outputs[idx] = AnalysisOutput{
			ChatwootID:  jobs[idx].ChatwootID,
			ContentHash: jobs[idx].ContentHash,
			Err:         fmt.Errorf("job não processado: %w", cancellation),
		}
	}

	succeeded, failed := 0, 0
	for _, out := range outputs {
		if out.Err != nil {
			failed++
		} else {
			succeeded++
		}
	}
	log.Printf("[LLM] Lote processado em %v (sucesso: %d | falhas: %d | workers: %d).",
		time.Since(startTime).Round(time.Millisecond), succeeded, failed, workers)

	return outputs
}

// ProcessOne executa um job no pool: envia o prompt compactado à LLM com retry/backoff para
// 429/5xx e, no sucesso, aplica o pipeline determinístico do sanitizer (higienização de dados
// sensíveis e do nome da pessoa, consistência motivo x assunto no catálogo oficial e
// substituição por "Não Aplicável" quando não existe demanda técnica real).
// ProcessOne executa o job medindo a duração total (usada em log e dead-letter).
func (c *Client) ProcessOne(ctx context.Context, job AnalysisJob) AnalysisOutput {
	start := time.Now()
	out := c.processOne(ctx, job)
	out.Duration = time.Since(start)
	return out
}

func (c *Client) processOne(ctx context.Context, job AnalysisJob) AnalysisOutput {
	out := AnalysisOutput{
		ChatwootID:  job.ChatwootID,
		ContentHash: job.ContentHash,
	}

	if strings.TrimSpace(job.CompactPrompt) == "" {
		out.Err = markPermanent(errors.New("transcrição compactada vazia: nada para enviar à LLM"))
		return out
	}

	if strings.TrimSpace(job.CNPJ) == "" {
		// O descarte por falta de CNPJ é decidido em PrepareAnalysisJob, depois de esgotar a
		// conversa atual e o histórico do contato; aqui apenas registramos para rastreabilidade.
		log.Printf("[LLM] Conversa %d: job sem CNPJ resolvido (confirme o fallback histórico antes de descartar).", job.ChatwootID)
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		out.Attempts = attempt

		if err := c.acquire(ctx); err != nil {
			out.Err = fmt.Errorf("execução cancelada antes do envio à LLM: %w", err)
			return out
		}

		analysis, err := c.callLLM(ctx, job)
		if err == nil {
			if finalErr := c.finalizeAnalysis(job, analysis, &out); finalErr != nil {
				out.Err = finalErr
				return out
			}
			out.Err = nil
			return out
		}

		lastErr = err

		var httpErr *apiError
		if !errors.As(err, &httpErr) || !httpErr.retryable() {
			out.Err = err
			return out
		}

		if attempt == maxAttempts {
			break
		}

		delay := backoffDelay(attempt)
		log.Printf("[RATE LIMIT] Conversa %d: LLM respondeu %d (tentativa %d/%d). Aguardando %v...",
			job.ChatwootID, httpErr.StatusCode, attempt, maxAttempts, delay)

		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			out.Err = fmt.Errorf("execução cancelada durante backoff: %w", ctx.Err())
			return out
		}
	}

	out.Err = fmt.Errorf("esgotadas %d tentativas na LLM: %w", maxAttempts, lastErr)
	return out
}

// finalizeAnalysis converte o JSON da LLM na saída final do funil, sempre passando pelas regras
// do sanitizer:
//  1. higieniza nome da pessoa, descrição (dados sensíveis) e campos opcionais;
//  2. alinha motivo/motivos/assuntos/rede ao catálogo oficial do ERP (master-detail);
//  3. troca classificação técnica inventada por "Não Aplicável"/"Inatividade" quando não há
//     demanda real de sistema (saudação, triagem, CNPJ, financeiro/administrativo);
//  4. reconcilia a frase de inatividade com o que a transcrição realmente comprova;
//  5. garante descrição não vazia e motivo válido antes da escrita no ERP.
func (c *Client) finalizeAnalysis(job AnalysisJob, analysis *llmAnalysis, out *AnalysisOutput) error {
	if analysis == nil {
		return errors.New("saída vazia da LLM: nada para finalizar")
	}

	sig := AnalyzeDemand(job.CompactPrompt)

	out.NomePessoaAtendida = sanitizePersonName(normalizeOptionalField(analysis.NomePessoaAtendida))
	out.Descricao = normalizeDescricao(scrubSensitiveText(analysis.Descricao))
	out.Motivos = normalizeMotivos(analysis.Motivos)
	out.Motivo = resolveMotivo(analysis.Motivo, out.Motivos)
	out.Assuntos = analysis.Assuntos
	out.Rede = normalizeOptionalField(analysis.Rede)

	// Alinha ao catálogo oficial (rede exata, motivos existentes, assuntos permitidos).
	c.sanitizeAgainstCatalog(out)
	// Bloqueia motivos técnicos inventados quando não há demanda de sistema.
	c.applyDemandOverride(out, sig)
	// Realinha ao catálogo após o override: o rótulo não técnico também precisa existir no ERP
	// (evita 400/422 de master-detail).
	c.sanitizeAgainstCatalog(out)

	// Encerramento por inatividade só permanece descrito quando comprovado na transcrição.
	out.Descricao = reconcileInactivityNote(out.Descricao, sig)
	// O ERP rejeita chamado sem descrição: garante um relato mínimo e higienizado.
	out.Descricao = ensureDescricao(out.Descricao, job.CompactPrompt)

	if len(out.Motivos) == 0 || strings.TrimSpace(out.Motivo) == "" {
		// Sem motivo válido o payload viola o master-detail do ERP: falha permanente.
		return markPermanent(errUnclassifiableAnalysis)
	}

	return nil
}

// normalizeDescricao uniformiza quebras de linha e espaços sem perder a estrutura do texto.
func normalizeDescricao(descricao string) string {
	cleaned := strings.ReplaceAll(descricao, "\r\n", "\n")
	cleaned = strings.ReplaceAll(cleaned, "\r", "\n")

	lines := strings.Split(cleaned, "\n")
	for idx, line := range lines {
		lines[idx] = collapseSpaces(line)
	}
	cleaned = strings.TrimSpace(strings.Join(lines, "\n"))

	for strings.Contains(cleaned, "\n\n\n") {
		cleaned = strings.ReplaceAll(cleaned, "\n\n\n", "\n\n")
	}

	return cleaned
}

// reconcileInactivityNote remove a frase padronizada de inatividade quando a transcrição não
// comprova encerramento por inatividade/falta de resposta, evitando poluir tickets resolvidos
// com laudos de satisfação/bot que a LLM eventualmente replique no texto.
func reconcileInactivityNote(descricao string, sig DemandSignals) string {
	trimmed := strings.TrimSpace(descricao)
	if trimmed == "" {
		return trimmed
	}
	if strings.Contains(foldText(trimmed), "inativo por mais de") && !sig.Closed && !sig.ClosedByInactivity {
		return removeInactivityNote(trimmed)
	}
	return trimmed
}

// removeInactivityNote apaga a frase padronizada de inatividade e limpa separadores sobrantes.
func removeInactivityNote(descricao string) string {
	cleaned := inactivityNotePattern.ReplaceAllString(descricao, " ")
	cleaned = multiSpacePattern.ReplaceAllString(cleaned, " ")
	cleaned = strings.TrimSpace(cleaned)
	return strings.TrimSpace(strings.Trim(cleaned, " .,;:-"))
}

// ensureDescricao garante descrição não vazia usando a primeira fala substantiva do cliente,
// já higienizada, em vez de deixar o chamado sem texto no ERP.
func ensureDescricao(descricao, compactPrompt string) string {
	if trimmed := strings.TrimSpace(descricao); trimmed != "" {
		return trimmed
	}
	if trecho := firstCustomerStatement(compactPrompt); trecho != "" {
		return "Relato do cliente: " + trecho
	}
	return semDemandaTecnicaDescricao
}

// firstCustomerStatement devolve o primeiro trecho substantivo dito pelo cliente na transcrição
// compactada, ignorando saudações, CNPJ, telefones e mensagens de triagem/bot.
func firstCustomerStatement(compactPrompt string) string {
	for _, line := range strings.Split(compactPrompt, "\n") {
		match := transcriptLinePattern.FindStringSubmatch(strings.TrimSpace(line))
		if match == nil || !strings.Contains(foldText(match[1]), "cliente") {
			continue
		}

		content := collapseSpaces(match[2])
		if !isSubstantiveCustomerText(content) {
			continue
		}
		if runes := []rune(content); len(runes) > maxMessageContentChars {
			content = string(runes[:maxMessageContentChars]) + "..."
		}
		return content
	}

	return ""
}

func backoffDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}

	delay := baseBackoff << uint(attempt-1)
	if delay > maxBackoff {
		delay = maxBackoff
	}

	jitter := time.Duration(rand.Int63n(int64(delay/3) + 1))
	return delay + jitter
}

// llmCallOptions ajusta uma chamada à LLM. StrictJSON é usado apenas no retry corretivo
// disparado quando a resposta anterior não foi um JSON interpretável.
type llmCallOptions struct {
	StrictJSON bool
}

// strictRetryTemperature é a temperatura usada no retry corretivo de JSON inválido: baixa,
// para reduzir variação criativa do modelo e favorecer JSON estrito.
const strictRetryTemperature = 0.1

// strictJSONReminder é anexado ao prompt de sistema no retry corretivo (≤1 por job).
const strictJSONReminder = `ATENÇÃO (correção de formato): a sua resposta anterior NÃO era um JSON válido.
Responda APENAS com um único objeto JSON RFC 8259, sem markdown (nada de ` + "```" + `), sem texto antes ou depois,
sem comentários e sem vírgula final, contendo exatamente as chaves:
"nomePessoaAtendida" (string ou null), "descricao" (string), "motivo" (string),
"motivos" (array de strings), "assuntos" (objeto {motivo: [assuntos]}), "rede" (string ou null).`

// callLLM envia o job à LLM e interpreta o conteúdo como JSON do schema de análise.
// Quando a resposta não é um JSON interpretável (mesmo após as correções determinísticas),
// faz no máximo UM retry corretivo com schema estrito e temperatura baixa.
func (c *Client) callLLM(ctx context.Context, job AnalysisJob) (*llmAnalysis, error) {
	analysis, err := c.callLLMWithOptions(ctx, job, llmCallOptions{})
	if err == nil {
		return analysis, nil
	}

	var jsonErr *invalidLLMJSONError
	if !errors.As(err, &jsonErr) {
		return nil, err
	}
	log.Printf("[LLM JSON] Conversa %d: JSON inválido (%v; %d bytes; trecho: %q). Repetindo 1x com schema estrito e temperatura %.1f.",
		job.ChatwootID, jsonErr.Err, jsonErr.Length, jsonErr.Snippet, strictRetryTemperature)

	return c.callLLMWithOptions(ctx, job, llmCallOptions{StrictJSON: true})
}

func (c *Client) callLLMWithOptions(ctx context.Context, job AnalysisJob, opts llmCallOptions) (*llmAnalysis, error) {
	if strings.TrimSpace(c.cfg.LLMAPIURL) == "" {
		return nil, markPermanent(errors.New("llm_api_url não configurada no config.json"))
	}

	catalog, redes := c.getCatalog()

	systemPrompt := buildSystemPrompt(job.TransferSummary, catalog, redes)
	if opts.StrictJSON {
		systemPrompt += "\n\n" + strictJSONReminder
	}

	payload := llmRequest{
		Model:          c.cfg.LLMModel,
		ResponseFormat: &llmResponseFormat{Type: "json_object"},
		Messages: []llmMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: job.CompactPrompt},
		},
	}
	if opts.StrictJSON {
		temperature := strictRetryTemperature
		payload.Temperature = &temperature
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, markPermanent(fmt.Errorf("falha ao serializar payload da LLM: %w", err))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.LLMAPIURL, bytes.NewBuffer(body))
	if err != nil {
		return nil, fmt.Errorf("falha ao montar requisição da LLM: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if key := strings.TrimSpace(c.cfg.LLMAPIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("erro de comunicação com a LLM: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		out, _ := io.ReadAll(io.LimitReader(resp.Body, maxPayloadBytes))
		apiErr := &apiError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(out))}
		// 400/422 indicam payload/prompt rejeitado de forma determinística: repetir não resolve.
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
			return nil, markPermanent(apiErr)
		}
		return nil, apiErr
	}

	var parsed llmResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxPayloadBytes)).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("resposta inválida da LLM: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return nil, errors.New("resposta da LLM sem 'choices'")
	}

	content := strings.TrimSpace(parsed.Choices[0].Message.Content)
	if content == "" {
		return nil, errors.New("conteúdo vazio retornado pela LLM")
	}

	// Interpretação endurecida: correções determinísticas de JSON (fence, texto solto,
	// vírgula final, delimitador trocado etc.) antes de desistir do conteúdo.
	return parseLLMAnalysisContent(content)
}

func cleanJSONPayload(raw string) string {
	clean := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "\ufeff"))

	if strings.HasPrefix(clean, "```") {
		clean = strings.TrimPrefix(clean, "```json")
		clean = strings.TrimPrefix(clean, "```JSON")
		clean = strings.TrimPrefix(clean, "```")
		clean = strings.TrimSuffix(strings.TrimSpace(clean), "```")
		clean = strings.TrimSpace(clean)
	}

	if start := strings.Index(clean, "{"); start > 0 {
		if end := strings.LastIndex(clean, "}"); end > start {
			clean = clean[start : end+1]
		}
	}

	return strings.TrimSpace(clean)
}

func normalizeOptionalField(field *string) *string {
	if field == nil {
		return nil
	}

	trimmed := strings.TrimSpace(*field)
	switch strings.ToLower(trimmed) {
	case "", "null", "nil", "n/a", "na", "undefined", "não identificado", "nao identificado":
		return nil
	}

	return &trimmed
}

func normalizeMotivos(motivos []string) []string {
	if len(motivos) == 0 {
		return nil
	}

	seen := make(map[string]bool, len(motivos))
	normalized := make([]string, 0, len(motivos))
	for _, motivo := range motivos {
		trimmed := strings.TrimSpace(motivo)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if seen[key] {
			continue
		}
		seen[key] = true
		normalized = append(normalized, trimmed)
	}

	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

func resolveMotivo(motivo string, motivos []string) string {
	if trimmed := strings.TrimSpace(motivo); trimmed != "" {
		return trimmed
	}
	if len(motivos) > 0 {
		return motivos[0]
	}
	return ""
}

func buildSystemPrompt(transferSummary, catalog, redes string) string {
	transferRule := ""
	if summary := strings.TrimSpace(transferSummary); summary != "" {
		transferRule = fmt.Sprintf(businessRuleTransfer, summary)
	}

	catalogBlock := ""
	if catalog != "" {
		catalogBlock = "\nCATÁLOGO OFICIAL DE MOTIVOS E ASSUNTOS DO ERP (USE EXATAMENTE ESTES NOMES):\n" + catalog
	}

	redesHint := "apenas se estiver explícito no diálogo"
	if redes != "" {
		redesHint = fmt.Sprintf("se identificar alguma destas redes oficiais: [%s]", redes)
	}

	return fmt.Sprintf(systemPromptTemplate, redesHint, transferRule, catalogBlock)
}

const systemPromptTemplate = `Você é um analista de suporte técnico especialista em auditoria de atendimento.
Analise a transcrição de uma conversa de WhatsApp e retorne ESTRITAMENTE um JSON válido, sem markdown e sem comentários, neste schema:
{
  "nomePessoaAtendida": string|null,
  "descricao": string,
  "motivo": string,
  "motivos": []string,
  "assuntos": map[string][]string,
  "rede": string|null
}

Regras de negócio obrigatórias:
1. NOME DA PESSOA ATENDIDA ("nomePessoaAtendida"): retorne apenas o nome de uma pessoa física explicitamente identificada no diálogo (apresentação do cliente ou saudação do atendente). NUNCA retorne saudações ("Bom dia", "Boa tarde", "Boa noite", "Oi", "Olá", "Atendimento"), nomes de farmácias/redes/empresas, sufixos societários ("LTDA", "ME", "EPP", "FARMA", "GRUPOFARMA", "ADM", "EIRELI", "S/A") nem códigos/matrículas ("COD ...", "Código ...", CNPJ, CPF ou qualquer sequência numérica). Se o nome da pessoa não for identificável, retorne null.
2. MOTIVO REAL DO ATENDIMENTO: "motivo" e "motivos" devem refletir a dúvida, solicitação ou problema técnico real do cliente usando o catálogo oficial. NUNCA classifique o atendimento como "Inatividade" se o cliente apresentou uma pergunta técnica ou solicitação de suporte, ainda que a conversa tenha sido encerrada por falta de resposta.
3. SEM DEMANDA TÉCNICA: quando a conversa for apenas saudação, triagem, envio de CNPJ, pesquisa de satisfação, mensagem automática de bot/encerramento, ou tratar exclusivamente de assunto financeiro/administrativo (boleto, pagamento, nota fiscal, cadastro, contrato) SEM demanda de sistema, use o motivo "Não Aplicável" com o assunto correspondente do catálogo. NUNCA invente motivos técnicos como "Análise de relatórios" ou "Curva ABC" nesses casos.
4. ENCERRAMENTO POR INATIVIDADE: SOMENTE se constar explicitamente na transcrição que o atendimento foi encerrado por inatividade/falta de resposta do cliente (ex.: mensagem automática de encerramento por inatividade), acrescente ao final de "descricao" a frase exata: "Cliente inativo por mais de 30 minutos, conversa encerrada." Se não houver demanda técnica identificável nesse encerramento, use o motivo "Inatividade". NUNCA inclua essa frase se a conversa estiver em andamento ou se o encerramento por inatividade não constar no histórico.
5. DADOS SENSÍVEIS: NUNCA inclua senhas de acesso remoto (AnyDesk, TeamViewer, RustDesk, UltraViewer, Supremo), IDs de acesso remoto nem telefones pessoais/celulares em "descricao"; descreva apenas a ação realizada (ex.: "acesso remoto realizado") sem os valores.
6. CONSISTÊNCIA MOTIVO/ASSUNTO: toda chave do objeto "assuntos" DEVE ser exatamente um motivo presente em "motivos" (sem chaves órfãs) e conter apenas assuntos permitidos para aquele motivo no catálogo oficial.
7. PEDIDO POR COMPORTAMENTO: se o diálogo mencionar "Pedido por Comportamento" (compra, oferta, uso, dúvida, agendamento, recusa ou repasse de contato do setor de compras), inclua OBRIGATORIAMENTE o motivo "Pedido por Comportamento" em "motivos" e o assunto correspondente em "assuntos".
8. MÚLTIPLOS MOTIVOS: se o cliente tratou de mais de um assunto, liste todos em "motivos" e associe os respectivos assuntos em "assuntos".
9. REDE: "rede" deve conter o nome exato da rede/farmácia %s; caso contrário, retorne null.
%s%s`

const businessRuleTransfer = `10. TRANSFERÊNCIA ENTRE DEPARTAMENTOS: esta conversa foi transferida entre áreas. Resumo da etapa inicial: %s
   Inicie o campo "descricao" resumindo a interação inicial (departamento/atendente que abriu o atendimento e o que foi tratado) e, em seguida, descreva o atendimento após a transferência.`
