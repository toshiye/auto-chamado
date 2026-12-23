package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"autochamados/internal/api"
	"autochamados/internal/auth"
	"autochamados/internal/chatwoot"
	"autochamados/internal/config"
	"autochamados/internal/erp"
	"autochamados/internal/llm"
	"autochamados/internal/lock"
	"autochamados/internal/sla"
	"autochamados/internal/statefile"
	"autochamados/internal/storage"

	"github.com/robfig/cron/v3"
)

const (
	statusEmAndamentoERP = "EM_ANDAMENTO"
	statusResolvidoERP   = "RESOLVIDO"
	statusNaoResolvERP   = "NAO_RESOLVIDO"

	cycleRunning = "EM_ANDAMENTO"
	cycleSuccess = "SUCESSO"
	cycleError   = "ERRO"

	dateLayout = "2006-01-02"
	timeLayout = "15:04"

	// conversationLinkLayout é o link padrão da conversa dentro da conta do Chatwoot.
	conversationLinkLayout = "%s/app/accounts/%d/conversations/%d"
	// teamConversationLinkLayout preserva a visão por time (/team/%d) quando
	// chatwoot_team_id está configurado, mantendo o link idêntico ao da interface.
	teamConversationLinkLayout = "%s/app/accounts/%d/team/%d/conversations/%d"

	// Tipos de mensagem do Chatwoot (0 = cliente, 1 = atendente/bot, 2 = sistema).
	messageTypeIncoming = 0
	messageTypeOutgoing = 1
	messageTypeSystem   = 2

	// maxBatchDuration é o teto de segurança do lote da LLM por ciclo. Não corta
	// execuções normais, mas evita que um ciclo fique preso indefinidamente.
	maxBatchDuration = 2 * time.Hour
)

type Runner struct {
	cfg         *config.Config
	store       *storage.Store
	authManager *auth.Manager
	cwClient    *chatwoot.Client
	erpClient   *erp.Client
	llmClient   *llm.Client
	// responsaveis é o catálogo de responsáveis do Kanban (GET /api/responsaveis).
	responsaveis []erp.Responsavel
	// corrigirDono restringe o ciclo a corrigir atendenteResponsavel (sem LLM).
	corrigirDono bool
	mu           sync.Mutex
	dryRunMu     sync.Mutex
	dryRunItems  []dryRunEntry
	// pendingMu protege pendingItems: pendências de cadastro de cliente do ciclo atual,
	// gravadas em artefato JSON/CSV ao final do ciclo em vez de POST com codigoCliente vazio.
	pendingMu    sync.Mutex
	pendingItems []pendingRegistrationEntry
	// orgMap é o mapa de agentes/times do Chatwoot carregado no ciclo atual. É usado
	// para distinguir resolvedor inativo (fora da conta) de resolvedor apenas sem
	// pareamento no Kanban.
	orgMap *chatwoot.OrganizationMap
	// dryRunActive sinaliza que o ciclo corrente é dry-run: caches persistentes não
	// devem ser gravados no BadgerDB nesse modo.
	dryRunActive bool
	// dryRunSkipLLM sinaliza o modo opcional --dry-run-sem-llm: em dry-run nenhuma
	// chamada à LLM é feita (0 tokens). Só tem efeito quando dryRunActive é verdadeiro.
	dryRunSkipLLM bool
	// cnpjCache é o cache em memória por contact_id (camada rápida antes do BadgerDB).
	cnpjCacheMu sync.RWMutex
	cnpjCache   map[int]string
	// ctx é o contexto base do ciclo (cancelado no encerramento do processo).
	ctx context.Context
}

// dryRunEntry é uma linha do relatório de dry-run. erpTicketId só é preenchido quando a
// conversa já possui chamado vinculado no Kanban (lido do BadgerDB em modo somente
// leitura); em POST_NOVO permanece nil e é omitido do JSON.
type dryRunEntry struct {
	ChatwootID           int    `json:"chatwootId"`
	ERPTicketID          *int   `json:"erpTicketId,omitempty"`
	ChatwootStatus       string `json:"chatwootStatus"`
	AtendenteResponsavel string `json:"atendenteResponsavel,omitempty"`
	DepartamentoFinal    string `json:"departamentoFinal,omitempty"`
	ClienteExiste        bool   `json:"clienteExisteNoERP"`
	TransferSummary      string `json:"transferSummary,omitempty"`
	Decisao              string `json:"decisao,omitempty"`
	// SemClassificacaoLLM marca a entrada gerada com --dry-run-sem-llm: a conversa cairia
	// no estágio 3, mas a LLM não foi chamada (0 tokens) e o payload não foi classificado.
	SemClassificacaoLLM bool              `json:"semClassificacaoLLM,omitempty"`
	PayloadERP          erp.TicketPayload `json:"payloadERP"`
}

type dryRunReport struct {
	GeneratedAt                string `json:"generatedAt"`
	WindowStart                string `json:"windowStart"`
	WindowEnd                  string `json:"windowEnd"`
	TotalCapturado             int    `json:"totalCapturado"`
	TotalIgnoradoFalsoPositivo int    `json:"totalIgnoradoFalsoPositivo"`
	TotalComCNPJ               int    `json:"totalComCNPJ"`
	TotalSemCNPJ               int    `json:"totalSemCNPJ"`
	// TotalProntos é o que o ciclo enviaria ao ERP (criados + atualizados). É derivado dos
	// contadores do funil, não de len(atendimentos), para que o total e as métricas do
	// funil nunca divirjam; o resumo completo fica em TotalEstagios/TotalCenarios.
	TotalProntos           int `json:"totalProntosParaEnvio"`
	TotalPendenciaCadastro int `json:"totalPendenciaCadastro"`
	// TotalSemClassificacaoLLM conta as entradas geradas com --dry-run-sem-llm.
	TotalSemClassificacaoLLM int `json:"totalSemClassificacaoLLM"`
	// Contadores do funil determinístico (espelham os logs [FUNIL]/[CENÁRIOS]).
	TotalIgnoradoHash     int `json:"totalIgnoradoHash"`
	TotalIgnoradoBackoff  int `json:"totalIgnoradoBackoff"`
	TotalFalhasLLM        int `json:"totalFalhasLLM"`
	TotalFalhasERP        int `json:"totalFalhasERP"`
	TotalFalhasMensagens  int `json:"totalFalhasMensagens"`
	Estagio1Skip          int `json:"estagio1Skip"`
	Estagio2Reuso         int `json:"estagio2Reuso"`
	Estagio3LLM           int `json:"estagio3LLM"`
	CenarioPostNovo       int `json:"cenarioPostNovo"`
	CenarioPatchTimeline  int `json:"cenarioPatchSomenteTimeline"`
	CenarioPatchAndamento int `json:"cenarioPatchEmAndamento"`
	CenarioPatchDono      int `json:"cenarioPatchCorrecaoDono"`
	// DryRunSkipLLM registra se o relatório foi gerado no modo sem LLM.
	DryRunSkipLLM bool          `json:"dryRunSemLLM"`
	Atendimentos  []dryRunEntry `json:"atendimentos"`
}

type fetchedConversation struct {
	conv     chatwoot.Conversation
	messages []chatwoot.Message
	err      error
}

type ticketCandidate struct {
	conversation chatwoot.Conversation
	// messages preserva o histórico da conversa para derivar os marcos do payload
	// (abertura do chamado x início efetivo do atendimento humano).
	messages    []chatwoot.Message
	sanitized   llm.SanitizedConversation
	analysis    sla.AnalysisResult
	status      string
	existing    *storage.TicketRecord
	contactName string
	// atendenteResponsavelID é o ID numérico resolvido para atendenteResponsavel.
	atendenteResponsavelID *int
	atendenteResolvido     bool
	// atendenteReview registra o resultado da revisão de dono (pareamento x fallback).
	atendenteReview ownerReviewState
	decision        decisionScenario
	// deferredPending indica que o atendimento não foi enviado ao ERP por ausência de
	// cliente cadastrado e foi roteado para o artefato de pendências de cadastro.
	deferredPending bool
	// semClassificacaoLLM marca (modo --dry-run-sem-llm) que a conversa cairia no
	// estágio 3 mas a LLM não foi chamada.
	semClassificacaoLLM bool
}

type ticketFields struct {
	NomePessoaAtendida string
	Descricao          string
	Motivo             string
	Motivos            []string
	Assuntos           map[string][]string
	Rede               *string
}

type cycleStats struct {
	captured             int
	skippedFalsePositive int
	withCNPJ             int
	withoutCNPJ          int
	messagesFailed       int
	storageFailed        int
	skipped              int
	created              int
	updated              int
	llmFailed            int
	erpFailed            int
	// Conversas ignoradas nesta execução por backoff de falhas anteriores (cache negativo).
	skippedBackoff int
	// Conversas cujo cliente não existe no ERP: roteadas para o artefato de pendências de
	// cadastro em vez de POST com codigoCliente vazio.
	skippedUnregisteredClient int
	// Contadores por estágio do funil determinístico (1=skip, 2=reuso sem LLM, 3=LLM+ERP).
	stage1Skip    int
	stage2Refresh int
	stage3LLM     int
	// Contadores por cenário de decisão do funil.
	scenarioPostNovo       int
	scenarioPatchTimeline  int
	scenarioPatchAndamento int
	scenarioPatchDono      int
	// dryRunSemLLM conta as conversas do estágio 3 registradas no relatório de dry-run
	// sem chamar a LLM (modo opcional --dry-run-sem-llm).
	dryRunSemLLM int
}

// funnelStage identifica em qual dos 3 estágios do funil determinístico a conversa caiu.
type funnelStage int

const (
	// stageSkip (1): mesmo ContentHash (SHA-256) e mesmo status -> 0 tokens de LLM e 0 escritas.
	stageSkip funnelStage = iota + 1
	// stageRefresh (2): mesmo ContentHash e status alterado -> reaproveita a classificação já
	// persistida pela LLM, atualiza SLA/status e envia PUT ao ERP (0 tokens de LLM).
	stageRefresh
	// stageAnalyze (3): hash novo ou alterado -> worker pool da LLM, EnsureClientByCNPJ,
	// upsert no ERP e gravação no BadgerDB.
	stageAnalyze
)

// decideFunnelStage aplica o funil de 3 estágios com base no ContentHash (SHA-256) e no status.
func decideFunnelStage(existing *storage.TicketRecord, contentHash, status string) funnelStage {
	if existing == nil {
		return stageAnalyze
	}
	if !sameContentHash(existing.ContentHash, contentHash) {
		return stageAnalyze
	}

	// Reaproveitar o cache exige classificação previamente persistida pela LLM.
	if !hasCachedLLMFields(existing) {
		return stageAnalyze
	}

	// Estágio 1: conteúdo e status inalterados e chamado já existe no ERP -> nada a fazer.
	if existing.ERPTicketID > 0 && sameStatus(existing.Status, status) {
		return stageSkip
	}

	// Estágio 2: conteúdo inalterado -> reaproveita a classificação da LLM e apenas
	// sincroniza status/SLA no ERP (PUT), inclusive quando o POST anterior não gerou
	// chamado (novo retry de criação com 0 tokens de LLM).
	return stageRefresh
}

// sameContentHash compara hashes SHA-256 tolerando espaços e caixa, invalidando vazios.
func sameContentHash(stored, current string) bool {
	left := strings.TrimSpace(stored)
	right := strings.TrimSpace(current)
	if left == "" || right == "" {
		return false
	}
	return strings.EqualFold(left, right)
}

func sameStatus(stored, current string) bool {
	return strings.EqualFold(strings.TrimSpace(stored), strings.TrimSpace(current))
}

// hasCachedLLMFields indica que a LLM já classificou o chamado (motivo/descrição persistidos).
func hasCachedLLMFields(rec *storage.TicketRecord) bool {
	if rec == nil {
		return false
	}
	return strings.TrimSpace(rec.Motivo) != "" ||
		strings.TrimSpace(rec.Descricao) != "" ||
		len(rec.Motivos) > 0
}

// decisionScenario identifica o desfecho do funil para a conversa, usado em logs e no
// relatório de dry-run. O verbo real (POST/PATCH) é aplicado por erp.UpsertTicket.
type decisionScenario string

const (
	scenarioPostNovo             decisionScenario = "POST_NOVO"
	scenarioPatchSomenteTimeline decisionScenario = "PATCH_SOMENTE_TIMELINE"
	scenarioPatchEmAndamento     decisionScenario = "PATCH_EM_ANDAMENTO"
	scenarioPatchCorrecaoDono    decisionScenario = "PATCH_CORRECAO_DONO"
	// scenarioPendenteCadastro marca (log/relatório de dry-run) a conversa cujo POST foi
	// adiado por ausência de cliente cadastrado no ERP; não existe verbo ERP associado.
	scenarioPendenteCadastro decisionScenario = "PENDENTE_CADASTRO"
	// scenarioDryRunSemLLM marca (apenas no relatório de dry-run com --dry-run-sem-llm) a
	// conversa que seria classificada pela LLM no estágio 3, mas não foi para não gastar
	// tokens. Também não existe verbo ERP associado.
	scenarioDryRunSemLLM decisionScenario = "DRY_RUN_SEM_LLM"
)

// Marcadores dos blocos gerados por este fluxo na descrição do atendimento. Eles são
// determinísticos e regravados a cada ciclo (nunca duplicados), e jamais entram nos
// campos estruturados do ERP. As flags em texto são usadas como marcadores de governança
// e tornam o atendimento reconhecível como já triado em ciclos seguintes.
const (
	marcadorHistoricoReabertura  = "[Histórico de reabertura]"
	marcadorRevisaoDono          = "[Revisão de dono]"
	marcadorObservacaoAutomatica = "[Observação automática]"
	// flagResolvedorInativoKanban marca que o resolvedor da conversa não está ativo no
	// Kanban; o chamado recebeu default_responsavel_id e fica sinalizado para revisão.
	flagResolvedorInativoKanban = "resolvedor_inativo_kanban"
	// flagIgnorarRevisaoDono marca que o dono não pôde ser determinado com segurança e
	// não havia default_responsavel_id para fallback; o atendimento não é mais alterado.
	flagIgnorarRevisaoDono = "ignorar_revisao_dono"
)

// ownerReviewState consolida a revisão de dono de um candidato: como o responsável foi
// encontrado (ou porque não foi) e quais marcadores de governança devem constar na descrição.
type ownerReviewState struct {
	AgentName        string
	ResolverName     string
	Tier             erp.ResponsavelMatchTier
	MatchedID        int
	UsedFallback     bool
	FallbackID       int
	HasResolution    bool
	ResolverInactive bool
	PendingPairing   bool
	IgnoreReview     bool
}

// flags devolve os marcadores de governança aplicáveis ao estado da revisão de dono.
func (s ownerReviewState) flags() []string {
	flags := make([]string, 0, 2)
	if s.HasResolution && s.ResolverInactive {
		flags = append(flags, flagResolvedorInativoKanban)
	}
	if s.HasResolution && s.IgnoreReview {
		flags = append(flags, flagIgnorarRevisaoDono)
	}
	return flags
}

// closedWithHumanResolution indica conversa encerrada cuja última resolução veio de um
// atendente humano (sem reabertura posterior). É o gatilho da revisão de dono.
func closedWithHumanResolution(c *ticketCandidate) bool {
	if c == nil {
		return false
	}
	status := strings.ToLower(strings.TrimSpace(c.conversation.Status))
	if status != "resolved" && status != "closed" {
		return false
	}
	info := c.analysis.Resolution
	return info.Resolved && !info.EndsReopened && info.ResolverIsHuman()
}

// atendenteResponsavelFor resolve (uma única vez por candidato) o responsável do ticket.
func (r *Runner) atendenteResponsavelFor(c *ticketCandidate) *int {
	if c == nil {
		return nil
	}
	if !c.atendenteResolvido {
		c.atendenteResponsavelID, c.atendenteReview = r.resolveAtendenteResponsavel(c)
		c.atendenteResolvido = true
	}
	return c.atendenteResponsavelID
}

// resolveAtendenteResponsavel mapeia o atendente humano final para o ID do responsável no
// Kanban: cache -> match exato -> aproximação alta sem ambiguidade -> default_responsavel_id.
// Em conversa encerrada com resolução humana, classifica o resolvedor para a governança
// (resolvedor inativo no Kanban x usuário existente apenas aguardando pareamento).
func (r *Runner) resolveAtendenteResponsavel(c *ticketCandidate) (*int, ownerReviewState) {
	agentName := ""
	if c != nil {
		agentName = strings.TrimSpace(c.analysis.FinalAgentName)
	}
	state := ownerReviewState{AgentName: agentName, Tier: erp.ResponsavelMatchNone}

	fallback := 0
	if r.cfg != nil {
		fallback = r.cfg.DefaultResponsavelID
	}

	// Resolver de conversa encerrada (autor humano da última resolução).
	var resolverName string
	if closedWithHumanResolution(c) {
		state.HasResolution = true
		resolverName = strings.TrimSpace(c.analysis.Resolution.LastResolver)
		state.ResolverName = resolverName
	}

	// 1. Cache persistente (apenas IDs ainda existentes no catálogo atual).
	if id, tier, ok := r.cachedResponsavel(agentName); ok {
		state.MatchedID = id
		state.Tier = tier
		matched := id
		return &matched, state
	}

	// 2. Match exato / aproximado / ambíguo.
	match := erp.MatchResponsavel(agentName, r.responsaveis)
	state.Tier = match.Tier
	if match.ID != nil {
		state.MatchedID = *match.ID
		r.rememberResponsavel(agentName, *match.ID, match.Tier)
		matched := *match.ID
		return &matched, state
	}

	// 3. Classificar o resolvedor quando o dono não foi encontrado no Kanban.
	if state.HasResolution {
		exists, known := r.chatwootAgentExists(resolverName)
		switch {
		case known && !exists:
			state.ResolverInactive = true
			log.Printf("[REVISÃO DONO] Conversa %d: resolvedor %q não está ativo no Chatwoot/Kanban.", c.conversation.ID, resolverName)
		case known && exists:
			state.PendingPairing = true
			log.Printf("[REVISÃO DONO] Conversa %d: resolvedor %q existe no Chatwoot mas ainda não tem pareamento no Kanban.", c.conversation.ID, resolverName)
		}
	}

	// 4. Fallback default_responsavel_id.
	if fallback > 0 {
		state.UsedFallback = true
		state.FallbackID = fallback
		fallbackID := fallback
		if state.HasResolution && state.ResolverInactive {
			log.Printf("[REVISÃO DONO] Conversa %d: aplicando default_responsavel_id=%d para resolvedor inativo %q (%s).",
				c.conversation.ID, fallback, resolverName, flagResolvedorInativoKanban)
		}
		return &fallbackID, state
	}

	// 5. Sem fallback configurado: só marca revisão ignorada quando o dono é indeterminável.
	if state.HasResolution {
		switch {
		case state.ResolverInactive:
			state.IgnoreReview = true
		case state.PendingPairing:
			// Usuário existe na empresa, apenas aguardando pareamento: não ignorar.
		case match.Tier == erp.ResponsavelMatchAmbiguous:
			state.IgnoreReview = true
		}
		if state.IgnoreReview {
			log.Printf("[REVISÃO DONO] Conversa %d: dono indeterminável (resolvedor %q); marcando %s sem fallback configurado.",
				c.conversation.ID, resolverName, flagIgnorarRevisaoDono)
		}
	}
	return nil, state
}

// defaultDepartmentLabel é o rótulo usado quando nenhum departamento real é identificado.
// Mantém paridade com o rótulo padrão emitido pelo motor de SLA.
const defaultDepartmentLabel = "Sem departamento"

// botDepartmentMarkers identificam contas de integração/bot na timeline de SLA.
var botDepartmentMarkers = []string{"zapeficaz", "bot", "chatbot"}

// isBotTimelineEntry indica a passagem de uma conta de integração/bot (não humana) pela
// timeline de SLA; tais passagens não definem departamento nem responsável.
func isBotTimelineEntry(entry storage.DepartmentSLA) bool {
	if entry.AgentID == 1 {
		return true
	}
	name := normalizeAgentName(entry.AgentName)
	if name == "" {
		return false
	}
	for _, marker := range botDepartmentMarkers {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

// validDepartmentLabel descarta rótulos vazios ou apenas o rótulo padrão do motor de SLA.
func validDepartmentLabel(department string) string {
	trimmed := strings.TrimSpace(department)
	if trimmed == "" || strings.EqualFold(trimmed, defaultDepartmentLabel) {
		return ""
	}
	return trimmed
}

// departmentFromTimeline devolve o último departamento real da timeline de SLA,
// percorrendo-a de trás para frente e ignorando passagens de bots e rótulos padrão.
func departmentFromTimeline(timeline []storage.DepartmentSLA) string {
	for i := len(timeline) - 1; i >= 0; i-- {
		if isBotTimelineEntry(timeline[i]) {
			continue
		}
		if dept := validDepartmentLabel(timeline[i].Department); dept != "" {
			return dept
		}
	}
	return ""
}

// atendenteEmFallbackDefault indica que a resolução de dono caiu no fallback configurado
// (ex.: default_responsavel_id = 1), sinal de que o departamento do motor de SLA não é
// confiável e deve ser reconfirmado pela timeline.
func (r *Runner) atendenteEmFallbackDefault(c *ticketCandidate) bool {
	if c == nil {
		return false
	}
	_ = r.atendenteResponsavelFor(c)
	return c.atendenteReview.UsedFallback && c.atendenteReview.FallbackID > 0
}

// departamentoFinalFor decide o departamentoFinal da conversa. O valor do motor de SLA é
// usado quando identifica um departamento real e o responsável foi pareado sem fallback.
// Quando o dono caiu no default_responsavel_id (ex.: 1) ou o motor só devolveu o rótulo
// padrão, o departamento é reconfirmado pela timeline de SLA (último departamento humano).
func (r *Runner) departamentoFinalFor(c *ticketCandidate) string {
	if c == nil {
		return defaultDepartmentLabel
	}
	final := strings.TrimSpace(c.analysis.FinalDepartment)
	if dept := validDepartmentLabel(final); dept != "" && !r.atendenteEmFallbackDefault(c) {
		return dept
	}
	if dept := departmentFromTimeline(c.analysis.Timeline); dept != "" {
		return dept
	}
	if final != "" {
		return final
	}
	return defaultDepartmentLabel
}

// cachedResponsavel reutiliza o mapeamento atendente -> responsável persistido no BadgerDB.
// O cache só é aceito quando o ID ainda existe no catálogo atual de responsáveis; se o
// catálogo estiver vazio (falha de fetch), o cache é ignorado para não vincular dono errado.
func (r *Runner) cachedResponsavel(agentName string) (int, erp.ResponsavelMatchTier, bool) {
	if r == nil || r.store == nil || len(r.responsaveis) == 0 {
		return 0, erp.ResponsavelMatchNone, false
	}
	key := erp.ResponsavelCacheKey(agentName)
	if key == "" {
		return 0, erp.ResponsavelMatchNone, false
	}
	rec, err := r.store.GetResponsavelCache(key)
	if err != nil {
		log.Printf("[AVISO STORAGE] Falha ao ler cache de responsável %q: %v", key, err)
		return 0, erp.ResponsavelMatchNone, false
	}
	if rec == nil || rec.ResponsavelID <= 0 {
		return 0, erp.ResponsavelMatchNone, false
	}
	if !erp.ResponsavelExists(rec.ResponsavelID, r.responsaveis) {
		return 0, erp.ResponsavelMatchNone, false
	}
	tier := erp.ResponsavelMatchTier(rec.Tier)
	if tier == "" {
		tier = erp.ResponsavelMatchExact
	}
	return rec.ResponsavelID, tier, true
}

// rememberResponsavel persiste apenas mapeamentos confiáveis (exato/aproximado) no cache.
func (r *Runner) rememberResponsavel(agentName string, id int, tier erp.ResponsavelMatchTier) {
	if r == nil || r.store == nil || r.dryRunActive || id <= 0 {
		return
	}
	if tier != erp.ResponsavelMatchExact && tier != erp.ResponsavelMatchApprox {
		return
	}
	key := erp.ResponsavelCacheKey(agentName)
	if key == "" {
		return
	}
	if err := r.store.SaveResponsavelCache(storage.ResponsavelCacheRecord{
		NameKey:       key,
		ResponsavelID: id,
		Tier:          string(tier),
	}); err != nil {
		log.Printf("[AVISO STORAGE] Falha ao persistir cache de responsável %q -> %d: %v", key, id, err)
	}
}

// chatwootAgentExists verifica se o nome existe entre os agentes ativos da conta. known
// falso indica mapa indisponível (não permite afirmar inatividade).
func (r *Runner) chatwootAgentExists(name string) (exists bool, known bool) {
	if r == nil || r.orgMap == nil || len(r.orgMap.AgentsByID) == 0 {
		return false, false
	}
	target := erp.ResponsavelCacheKey(name)
	if target == "" {
		return false, true
	}
	for _, agent := range r.orgMap.AgentsByID {
		if erp.ResponsavelCacheKey(agent) == target {
			return true, true
		}
	}
	return false, true
}

// stripGeneratedBlocks remove da descrição tudo a partir do primeiro bloco gerado por
// este fluxo (histórico de reabertura, revisão de dono ou observação automática do ERP),
// garantindo que a decoração seja regravada de forma idempotente entre ciclos.
func stripGeneratedBlocks(descricao string) string {
	clean := strings.TrimSpace(descricao)
	earliest := -1
	for _, marker := range []string{marcadorObservacaoAutomatica, marcadorRevisaoDono, marcadorHistoricoReabertura} {
		if idx := strings.Index(clean, marker); idx >= 0 && (earliest < 0 || idx < earliest) {
			earliest = idx
		}
	}
	if earliest >= 0 {
		clean = strings.TrimSpace(clean[:earliest])
	}
	return clean
}

// reopenHistoryBlock materializa os eventos de reabertura (quando, quem, motivo) em um
// bloco textual determinístico para a descrição do ERP.
func reopenHistoryBlock(info sla.ResolutionInfo) string {
	events := info.ReopenEvents()
	if len(events) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(marcadorHistoricoReabertura)
	added := 0
	for _, ev := range events {
		when := ev.At
		if when.IsZero() {
			continue
		}
		line := "\n- Reaberta em " + when.In(config.BrLocation).Format("02/01/2006 15:04")
		if author := strings.TrimSpace(ev.Author); author != "" {
			line += " por " + author
		}
		if reason := strings.TrimSpace(ev.Reason); reason != "" {
			line += " — evento: \"" + reason + "\""
		}
		sb.WriteString(line)
		added++
	}
	if added == 0 {
		return ""
	}
	return sb.String()
}

// ownerReviewBlock materializa os marcadores de governança da revisão de dono.
func ownerReviewBlock(state ownerReviewState) string {
	flags := state.flags()
	if len(flags) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(marcadorRevisaoDono)
	for _, flag := range flags {
		sb.WriteString("\n[" + flag + "]")
	}
	if state.ResolverInactive {
		sb.WriteString("\nResolvedor \"" + state.ResolverName + "\" não está ativo no Kanban")
		if state.UsedFallback {
			sb.WriteString("; atendenteResponsavel atribuído ao padrão " + strconv.Itoa(state.FallbackID))
		}
		sb.WriteString(".")
	} else if state.IgnoreReview {
		sb.WriteString("\nDono indeterminado para \"" + state.ResolverName + "\"; revisão de dono ignorada por falta de default_responsavel_id.")
	}
	return sb.String()
}

// decoratedDescricao compõe a descrição final do atendimento: texto base (sem blocos
// gerados) + histórico de reabertura + marcadores de revisão de dono.
func (r *Runner) decoratedDescricao(c *ticketCandidate, base string) string {
	cleaned := stripGeneratedBlocks(base)
	if c == nil {
		return cleaned
	}
	r.atendenteResponsavelFor(c)
	parts := make([]string, 0, 3)
	if cleaned != "" {
		parts = append(parts, cleaned)
	}
	if block := reopenHistoryBlock(c.analysis.Resolution); block != "" {
		parts = append(parts, block)
	}
	if block := ownerReviewBlock(c.atendenteReview); block != "" {
		parts = append(parts, block)
	}
	return strings.Join(parts, "\n\n")
}

// ignoreFlagInRecord identifica atendimentos ERP já marcados por este fluxo para não
// serem alterados em ciclos seguintes (governança definida manualmente ou por fallback
// ausente). Somente atendimentos já lançados no ERP (ERPTicketID > 0) são ignorados.
func ignoreFlagInRecord(existing *storage.TicketRecord) (string, bool) {
	if existing == nil || existing.ERPTicketID <= 0 {
		return "", false
	}
	lower := strings.ToLower(existing.Descricao)
	if strings.Contains(lower, flagResolvedorInativoKanban) {
		return flagResolvedorInativoKanban, true
	}
	if strings.Contains(lower, flagIgnorarRevisaoDono) {
		return flagIgnorarRevisaoDono, true
	}
	return "", false
}

// cachedCNPJ consulta o CNPJ persistido para o contato: primeiro o cache em memória do
// processo, depois o BadgerDB. Só devolve valores que continuam válidos (14 dígitos).
func (r *Runner) cachedCNPJ(contactID int) string {
	if r == nil || contactID <= 0 {
		return ""
	}
	r.cnpjCacheMu.RLock()
	value := r.cnpjCache[contactID]
	r.cnpjCacheMu.RUnlock()
	if llm.ValidateCNPJ(value) {
		return value
	}
	if r.store == nil {
		return ""
	}
	rec, err := r.store.GetCNPJCache(contactID)
	if err != nil {
		log.Printf("[AVISO STORAGE] Falha ao ler cache de CNPJ do contato %d: %v", contactID, err)
		return ""
	}
	if rec == nil || !llm.ValidateCNPJ(rec.CNPJ) {
		return ""
	}
	r.cnpjCacheMu.Lock()
	if r.cnpjCache == nil {
		r.cnpjCache = make(map[int]string)
	}
	r.cnpjCache[contactID] = rec.CNPJ
	r.cnpjCacheMu.Unlock()
	return rec.CNPJ
}

// rememberCNPJ atualiza o cache em memória e persiste no BadgerDB (exceto em dry-run).
func (r *Runner) rememberCNPJ(contactID int, cnpj, source string) {
	if r == nil || contactID <= 0 || !llm.ValidateCNPJ(cnpj) {
		return
	}
	r.cnpjCacheMu.Lock()
	if r.cnpjCache == nil {
		r.cnpjCache = make(map[int]string)
	}
	previous := r.cnpjCache[contactID]
	r.cnpjCache[contactID] = cnpj
	r.cnpjCacheMu.Unlock()
	if r.store == nil || r.dryRunActive || previous == cnpj {
		return
	}
	if err := r.store.SaveCNPJCache(storage.CNPJCacheRecord{
		ContactID: contactID,
		CNPJ:      cnpj,
		Source:    source,
	}); err != nil {
		log.Printf("[AVISO STORAGE] Falha ao persistir cache de CNPJ do contato %d: %v", contactID, err)
	}
}

// resolveCandidateTranscript resolve o CNPJ do candidato na ordem: conversa atual -> cache
// persistente por contact_id -> histórico do contato (Chatwoot). Devolve a transcrição
// compactada coerente com o CNPJ resolvido.
func (r *Runner) resolveCandidateTranscript(conv chatwoot.Conversation, messages []chatwoot.Message, historyLookup llm.HistoryLookup) (llm.SanitizedConversation, llm.CNPJResolution) {
	resolution := llm.ResolveCNPJ(conv, messages, nil)
	if resolution.Found() {
		return llm.BuildSanitizedConversationWithCNPJ(conv, messages, resolution.CNPJ, resolution.Source), resolution
	}
	if cached := r.cachedCNPJ(resolution.ContactID); cached != "" {
		log.Printf("[CNPJ] Conversa %d: usando %s recuperado do cache persistente do contato %d.",
			conv.ID, llm.FormatCNPJ(cached), resolution.ContactID)
		sanitized := llm.BuildSanitizedConversationWithCNPJ(conv, messages, cached, llm.CNPJSourcePersistentCache)
		return sanitized, llm.CNPJResolution{
			CNPJ:          cached,
			FormattedCNPJ: llm.FormatCNPJ(cached),
			Source:        llm.CNPJSourcePersistentCache,
			ContactID:     resolution.ContactID,
		}
	}
	return llm.BuildCompactTranscriptWithFallback(conv, messages, historyLookup)
}

// dryRunERPTicketID devolve o ID do atendimento já vinculado no Kanban para o relatório de
// dry-run. Quando a conversa ainda não foi lançada (POST_NOVO) ou o ID é inválido, retorna
// nil para não poluir o JSON com um identificador inexistente.
func dryRunERPTicketID(existing *storage.TicketRecord) *int {
	if existing == nil || existing.ERPTicketID <= 0 {
		return nil
	}
	id := existing.ERPTicketID
	return &id
}

// candidateReopened informa se a conversa tem reabertura evidenciada após a resolução
// (evento de sistema de reabertura registrado no ResolutionInfo).
func candidateReopened(c *ticketCandidate) bool {
	if c == nil {
		return false
	}
	return c.analysis.Resolution.EndsReopened
}

// decisionFor classifica o cenário do funil para a conversa.
func (r *Runner) decisionFor(c *ticketCandidate, hashUnchanged bool) decisionScenario {
	if c == nil || c.existing == nil || c.existing.ERPTicketID <= 0 {
		return scenarioPostNovo
	}
	if !hashUnchanged {
		// Auditoria de estado terminal: se o chamado já está encerrado no ERP (RESOLVIDO) e
		// o status desejado permanece terminal, a mudança de hash é correção de
		// transcrição/descrição sobre um chamado terminal — não retomada de atendimento —
		// então a atualização é roteada como timeline-only, sem transição de status.
		if erp.IsTerminalStatus(c.existing.Status) && erp.IsTerminalStatus(c.status) && !candidateReopened(c) {
			return scenarioPatchSomenteTimeline
		}
		return scenarioPatchEmAndamento
	}
	desiredID := 0
	if id := r.atendenteResponsavelFor(c); id != nil {
		desiredID = *id
	}
	if desiredID > 0 && desiredID != c.existing.AtendenteResponsavelID {
		return scenarioPatchCorrecaoDono
	}
	return scenarioPatchSomenteTimeline
}

func bumpScenario(stats *cycleStats, scenario decisionScenario) {
	if stats == nil {
		return
	}
	switch scenario {
	case scenarioPostNovo:
		stats.scenarioPostNovo++
	case scenarioPatchSomenteTimeline:
		stats.scenarioPatchTimeline++
	case scenarioPatchEmAndamento:
		stats.scenarioPatchAndamento++
	case scenarioPatchCorrecaoDono:
		stats.scenarioPatchDono++
	}
}

// retryBackoff devolve o intervalo de espera após N falhas consecutivas (5min, 10min,
// 20min, 40min, 80min, 160min, 320min...), com teto de 6h para nunca congelar o chamado.
func retryBackoff(attempts int) time.Duration {
	if attempts <= 0 {
		return 0
	}
	shift := attempts - 1
	if shift > 7 {
		shift = 7
	}
	d := 5 * time.Minute << uint(shift)
	const teto = 6 * time.Hour
	if d <= 0 || d > teto {
		return teto
	}
	return d
}

// shouldBackoff indica se o chamado ainda está no intervalo de espera do cache negativo.
func shouldBackoff(rec *storage.TicketRecord, now time.Time) bool {
	if rec == nil || rec.Attempts <= 0 || rec.LastAttemptAt == nil || rec.LastAttemptAt.IsZero() {
		return false
	}
	return now.Before(rec.LastAttemptAt.Add(retryBackoff(rec.Attempts)))
}

// recordFailure persiste o cache negativo (Attempts/LastError/LastAttemptAt) para que o
// próximo ciclo respeite o backoff. Com cacheFields=true a classificação da LLM é mantida,
// permitindo reprocessar o ERP no ciclo seguinte com 0 tokens.
func (r *Runner) recordFailure(c *ticketCandidate, fields ticketFields, cacheFields bool, cause error) {
	// Dry-run é somente leitura: nenhuma falha simulada é gravada no BadgerDB.
	if r.store == nil || c == nil || r.dryRunActive {
		return
	}

	rec := storage.TicketRecord{}
	if c.existing != nil {
		rec = *c.existing
	}

	rec.ChatwootID = c.conversation.ID
	if rec.CNPJ == "" {
		rec.CNPJ = c.sanitized.FormattedCNPJ
	}
	if rec.Status == "" {
		rec.Status = c.status
	}
	if rec.ChatwootUpdatedAt == 0 {
		rec.ChatwootUpdatedAt = chatwootUpdatedAt(c.conversation)
	}

	if cacheFields {
		rec.NomePessoaAtendida = fields.NomePessoaAtendida
		rec.Descricao = fields.Descricao
		rec.Motivo = fields.Motivo
		rec.Motivos = append([]string(nil), fields.Motivos...)
		rec.Rede = fields.Rede

		assuntos := fields.Assuntos
		if len(assuntos) == 0 {
			assuntos = map[string][]string{}
		}
		if raw, err := json.Marshal(assuntos); err == nil {
			rec.Assuntos = raw
		}
		rec.ContentHash = c.sanitized.ContentHash
		rec.SLATimeline = c.analysis.Timeline
	}

	rec.Attempts++
	rec.LastError = truncateFailure(cause)
	agora := time.Now()
	rec.LastAttemptAt = &agora

	if err := r.store.SaveTicket(rec); err != nil {
		log.Printf("[ERRO STORAGE] Falha ao registrar o cache negativo da conversa %d: %v", c.conversation.ID, err)
	}
}

// truncateFailure limita a mensagem persistida para manter o BadgerDB compacto.
func truncateFailure(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	const limite = 500
	runes := []rune(msg)
	if len(runes) > limite {
		return string(runes[:limite]) + "..."
	}
	return msg
}

// cycleContext deriva o contexto do lote da LLM do contexto base do runner, aplicando
// um teto de segurança e permitindo cancelamento imediato no encerramento do processo.
func (r *Runner) cycleContext() (context.Context, context.CancelFunc) {
	base := r.ctx
	if base == nil {
		base = context.Background()
	}
	return context.WithTimeout(base, maxBatchDuration)
}

// workerPoolSize dimensiona um pool de workers: usa worker_thread_percent (com o alias
// legado worker_cpu_percent) para calcular o percentual das threads disponíveis, com
// mínimo 1 e teto max_workers, e mantém o valor fixo legado informado em fixedFallback
// quando o percentual não está configurado.
func (r *Runner) workerPoolSize(fixedFallback int) int {
	if fixedFallback < 1 {
		fixedFallback = 1
	}
	if r == nil || r.cfg == nil {
		return fixedFallback
	}
	return r.cfg.WorkerPoolSize(fixedFallback)
}

func (r *Runner) ExecuteCycle(opts config.CLIOptions) error {
	if !r.mu.TryLock() {
		log.Println("[WORKER] Uma execução já está em andamento. Ciclo ignorado.")
		return fmt.Errorf("um ciclo de sincronização já está em andamento")
	}
	defer r.mu.Unlock()

	fileLock, lockErr := r.acquireFileLock()
	if lockErr != nil {
		log.Printf("[WORKER] Outro processo já executa o ciclo (%v); execução ignorada.", lockErr)
		return fmt.Errorf("ciclo em execução em outro processo: %w", lockErr)
	}
	defer func() { _ = fileLock.Release() }()

	dryRun := opts.DryRun || r.cfg.DryRun
	r.corrigirDono = opts.CorrigirDono
	// dryRunActive é definido antes de qualquer etapa para que nenhum cache/registro
	// persistente do BadgerDB seja gravado durante o ciclo simulado.
	r.dryRunActive = dryRun
	// Modo opcional --dry-run-sem-llm (CLI ou config): só vale em dry-run.
	r.dryRunSkipLLM = dryRunSkipLLMEnabled(dryRun, opts, r.cfg)

	r.dryRunMu.Lock()
	r.dryRunItems = nil
	r.dryRunMu.Unlock()
	r.pendingMu.Lock()
	r.pendingItems = nil
	r.pendingMu.Unlock()

	startTime := time.Now().In(config.BrLocation)
	state, err := r.store.GetSyncState()
	if err != nil {
		log.Printf("[ERRO STORAGE] Falha ao ler estado anterior: %v", err)
	}

	// Checkpoint incremental separado (data/state): fonte preferencial da janela
	// automática; o estado do BadgerDB permanece como fallback.
	var lastSuccess *time.Time
	if checkpoint, cpErr := statefile.Load(r.stateFilePath()); cpErr != nil {
		log.Printf("[AVISO STATE] Falha ao ler checkpoint incremental: %v", cpErr)
	} else if checkpoint != nil && !checkpoint.LastSuccessAt.IsZero() {
		lastSuccess = &checkpoint.LastSuccessAt
	}
	if lastSuccess == nil && state != nil && !state.LastSuccessAt.IsZero() {
		lastSuccess = &state.LastSuccessAt
	}

	window, err := r.cfg.ResolveWindow(opts, lastSuccess)
	if err != nil {
		log.Printf("[ERRO JANELA] %v", err)
		return err
	}

	log.Println("==================================================")
	log.Printf("[CICLO INICIADO] Modo: %s | Dry-Run (Arquivo JSON): %v | Dry-Run sem LLM: %v", window.Source, dryRun, r.dryRunSkipLLM)
	log.Printf("Janela: %s até %s",
		window.Start.Format("2006-01-02 15:04:05"),
		window.End.Format("2006-01-02 15:04:05"))
	log.Println("==================================================")

	currentState := storage.SyncState{
		LastRunAt:  startTime,
		LastStatus: cycleRunning,
	}
	if lastSuccess != nil {
		currentState.LastSuccessAt = *lastSuccess
	}
	if !dryRun {
		_ = r.store.SaveSyncState(currentState)
	}

	abort := func(step string, cause error) error {
		log.Printf("[ERRO %s] %v", step, cause)
		log.Printf("[ALERTA FALHA] Ciclo interrompido em %s: %v", step, cause)
		r.writeFailureAlert(step, cause)
		if !dryRun {
			currentState.LastStatus = cycleError
			currentState.LastErrorMessage = cause.Error()
			_ = r.store.SaveSyncState(currentState)
		}
		return fmt.Errorf("%s: %w", step, cause)
	}

	// 1. Autenticação no ERP Interno (apenas leitura de catálogos e consulta de clientes em dry-run)
	log.Println("1. Autenticando no sistema interno (ERP)...")
	if err := r.authManager.LoginERP(); err != nil {
		return abort("ERP LOGIN", err)
	}
	log.Println("✔ Login no ERP efetuado com sucesso!")

	// 1.1. Carregamento do catálogo oficial de Motivos, Assuntos e Redes do ERP
	motivos, errMotivos := r.erpClient.FetchMotivos()
	if errMotivos != nil {
		log.Printf("[AVISO ERP] Não foi possível carregar motivos: %v", errMotivos)
	}
	redes, errRedes := r.erpClient.FetchRedes()
	if errRedes != nil {
		log.Printf("[AVISO ERP] Não foi possível carregar redes: %v", errRedes)
	}
	r.llmClient.SetCatalog(motivos, redes)
	log.Printf("✔ Catálogo ERP carregado (%d motivos | %d redes).", len(motivos), len(redes))

	responsaveis, errResponsaveis := r.erpClient.FetchResponsaveis()
	if errResponsaveis != nil {
		log.Printf("[AVISO ERP] Não foi possível carregar responsáveis: %v", errResponsaveis)
	}
	r.responsaveis = responsaveis
	log.Printf("✔ Responsáveis ERP carregados (%d).", len(responsaveis))

	// 2. Mapa organizacional do Chatwoot (departamentos e agentes) para o SLA multi-área
	log.Println("2. Mapeando departamentos e agentes do Chatwoot...")
	orgCtx, cancelOrg := r.cycleContext()
	orgMap, err := r.cwClient.FetchOrganizationMapContext(orgCtx)
	cancelOrg()
	if err != nil {
		return abort("CHATWOOT ORG", err)
	}
	log.Printf("✔ Mapeados %d departamentos e %d agentes.", len(orgMap.TeamsByID), len(orgMap.AgentsByID))

	// 3. Coleta global de conversas (todos os status e atendentes)
	log.Println("3. Buscando conversas globais no Chatwoot...")
	stage3Started := time.Now()
	fetchCtx, cancelFetch := r.cycleContext()
	conversations, listStats, err := r.cwClient.FetchConversationsContextWithStats(fetchCtx, window)
	cancelFetch()
	if err != nil {
		return abort("CHATWOOT LIST", err)
	}

	statusCount := make(map[string]int)
	for _, conv := range conversations {
		statusCount[conv.Status]++
	}
	log.Printf("✔ Capturadas %d conversas na janela (Resumo por status: %v)", len(conversations), statusCount)
	// A etapa 3 só pagina a listagem global; mensagens por conversa são lidas na etapa 5.
	log.Printf("[ETAPA 3 BREAKDOWN] paginação da listagem: %s | páginas buscadas: %d (avaliadas: %d, descartadas por lookahead: %d) | soma das requisições de página: %s | página mais lenta: %s | leitura por conversa na etapa 3: 0 chamadas (0s; mensagens são lidas na etapa 5) | total etapa 3: %s",
		formatDuration(listStats.Duration), listStats.PagesFetched, listStats.PagesEvaluated, listStats.PagesDiscarded,
		formatDuration(listStats.RequestDuration), formatSlowestPage(listStats), formatDuration(time.Since(stage3Started)))
	// Diagnóstico da parada: ordenação pedida ao Chatwoot (last_activity_at_desc, mais
	// recente primeiro), critério que encerrou a paginação, página/itens avaliados e a
	// atividade mais antiga vista, comparada com o início da janela.
	log.Printf("[ETAPA 3 PARADA] ordenação: status=all&sort_by=last_activity_at_desc (decrescente) | critério: %s (%s) | página avaliada: %d | itens na última página: %d | atividade mais antiga avaliada: %s | janela: %s até %s",
		listStats.StopReason, formatListStopReason(listStats.StopReason), listStats.StopPage, listStats.LastPageItems,
		formatWindowTime(listStats.OldestActivity), formatWindowTime(window.Start), formatWindowTime(window.End))

	// 4. Higienização do ERP (em dryRun=true apenas lê/contabiliza sem excluir nem alterar BadgerDB)
	r.orgMap = orgMap
	log.Println("4. Sincronizando chamados existentes no ERP...")
	syncResult, err := r.erpClient.SyncAndCleanRange(r.store, window.Start, window.End, dryRun)
	if err != nil {
		return abort("ERP SYNC", err)
	}
	log.Printf("✔ ERP: %d páginas, %d analisados, %d indexados, %d órfãos do fluxo excluídos, %d preservados, %d fora da janela ignorados.",
		syncResult.PagesScanned, syncResult.Scanned, syncResult.Indexed, syncResult.Deleted, syncResult.Protected, syncResult.OutsideWindow)

	// 5. Funil determinístico: Coleta paralela (todos os status) -> CNPJ -> SLA -> Filtro Falso-Positivo -> SHA-256 -> (LLM) -> Dry-Run JSON ou Upsert ERP
	log.Println("5. Executando funil determinístico (Todos os Status + Filtro Falso-Positivo + CNPJ + SLA + Hash SHA-256)...")
	stats := r.runFunnel(conversations, orgMap, dryRun)

	// Pendências de cadastro: conversas cujo cliente não existe no ERP são registradas em
	// artefato JSON/CSV ao final do ciclo (nunca viram POST com codigoCliente vazio).
	if written, pendingCount, pendingErr := r.writePendingRegistrationFile(); pendingErr != nil {
		log.Printf("[AVISO PENDÊNCIA CADASTRO] Falha ao gravar artefato de pendências de cadastro: %v", pendingErr)
	} else if pendingCount > 0 {
		log.Printf("✔ [PENDÊNCIAS CADASTRO] %d conversa(s) sem cliente no ERP registradas em %s.", pendingCount, written)
	}

	if dryRun {
		filename, writeErr := r.writeDryRunFile(window, stats)
		if writeErr != nil {
			log.Printf("[ERRO DRY-RUN] Falha ao gravar arquivo JSON: %v", writeErr)
			return writeErr
		}
		log.Printf("✔ [DRY-RUN CONCLUÍDO] %d atendimento(s) salvo(s) em %s (prontos: %d = criados %d + atualizados %d | pendências de cadastro: %d | sem classificação LLM: %d | nenhum POST enviado ao Kanban).",
			dryRunExpectedItems(stats), filename, stats.created+stats.updated, stats.created, stats.updated,
			stats.skippedUnregisteredClient, stats.dryRunSemLLM)
	} else {
		endTime := time.Now().In(config.BrLocation)
		currentState.LastStatus = cycleSuccess
		currentState.LastErrorMessage = ""
		currentState.LastSkippedCount = stats.skipped
		currentState.LastUpdatedCount = stats.updated
		currentState.LastCreatedCount = stats.created
		if isAutomaticWindow(window.Source) || currentState.LastSuccessAt.IsZero() {
			currentState.LastSuccessAt = endTime
		}
		if err := r.store.SaveSyncState(currentState); err != nil {
			log.Printf("[ERRO STORAGE] Falha ao salvar estado final: %v", err)
			return err
		}
		if isAutomaticWindow(window.Source) {
			if err := statefile.Save(r.stateFilePath(), statefile.State{
				LastSuccessAt: endTime,
				LastRunAt:     currentState.LastRunAt,
				LastStatus:    cycleSuccess,
				Source:        window.Source,
			}); err != nil {
				log.Printf("[AVISO STATE] Falha ao gravar checkpoint incremental: %v", err)
			}
		}
		r.store.RunGC()
	}

	log.Printf("[FUNIL] Conversas: %d | falsos-positivos ignorados: %d | com CNPJ: %d | sem CNPJ: %d | ignoradas (hash): %d | em backoff: %d | pendências de cadastro: %d | prontas/criadas: %d | atualizadas: %d | falhas LLM: %d | falhas ERP: %d | falhas mensagens: %d",
		stats.captured, stats.skippedFalsePositive, stats.withCNPJ, stats.withoutCNPJ, stats.skipped, stats.skippedBackoff, stats.skippedUnregisteredClient, stats.created, stats.updated,
		stats.llmFailed, stats.erpFailed, stats.messagesFailed)
	log.Printf("[FUNIL 3 ESTÁGIOS] E1 (mesmo hash + mesmo status, 0 tokens / 0 escritas): %d | E2 (mesmo hash + status novo, 0 tokens + PATCH/PUT): %d | E3 (hash novo/alterado, LLM + ERP + BadgerDB): %d",
		stats.stage1Skip, stats.stage2Refresh, stats.stage3LLM)
	if r.dryRunSkipLLM {
		log.Printf("[FUNIL DRY-RUN SEM LLM] %d conversa(s) do estágio 3 registradas no relatório sem chamar a LLM (0 tokens).", stats.dryRunSemLLM)
	}
	log.Printf("[CENÁRIOS] POST_NOVO: %d | PATCH_SOMENTE_TIMELINE: %d | PATCH_EM_ANDAMENTO: %d | PATCH_CORRECAO_DONO: %d",
		stats.scenarioPostNovo, stats.scenarioPatchTimeline, stats.scenarioPatchAndamento, stats.scenarioPatchDono)
	log.Printf("[CICLO CONCLUÍDO] Duração total: %v\n", time.Since(startTime).Round(time.Millisecond))

	return nil
}

// dryRunExpectedItems é a quantidade de entradas esperada no relatório de dry-run a partir
// dos contadores do funil: cada atendimento apto (criado/atualizado), cada pendência de
// cadastro e cada conversa sem classificação LLM gera exatamente uma entrada.
// Usado para conferir a consistência entre o arquivo gerado e as métricas do funil.
func dryRunExpectedItems(stats cycleStats) int {
	return stats.created + stats.updated + stats.skippedUnregisteredClient + stats.dryRunSemLLM
}

// buildDryRunReport monta o relatório de dry-run a partir dos contadores do funil e das
// entradas coletadas. TotalProntos é sempre created+updated (nunca len(itens)), de modo que
// total e métricas do funil não podem divergir.
func (r *Runner) buildDryRunReport(window config.ExecutionWindow, stats cycleStats, items []dryRunEntry) dryRunReport {
	if items == nil {
		items = []dryRunEntry{}
	}
	return dryRunReport{
		GeneratedAt:                time.Now().In(config.BrLocation).Format(time.RFC3339),
		WindowStart:                window.Start.Format("2006-01-02 15:04:05"),
		WindowEnd:                  window.End.Format("2006-01-02 15:04:05"),
		TotalCapturado:             stats.captured,
		TotalIgnoradoFalsoPositivo: stats.skippedFalsePositive,
		TotalComCNPJ:               stats.withCNPJ,
		TotalSemCNPJ:               stats.withoutCNPJ,
		TotalProntos:               stats.created + stats.updated,
		TotalPendenciaCadastro:     stats.skippedUnregisteredClient,
		TotalSemClassificacaoLLM:   stats.dryRunSemLLM,
		TotalIgnoradoHash:          stats.skipped,
		TotalIgnoradoBackoff:       stats.skippedBackoff,
		TotalFalhasLLM:             stats.llmFailed,
		TotalFalhasERP:             stats.erpFailed,
		TotalFalhasMensagens:       stats.messagesFailed,
		Estagio1Skip:               stats.stage1Skip,
		Estagio2Reuso:              stats.stage2Refresh,
		Estagio3LLM:                stats.stage3LLM,
		CenarioPostNovo:            stats.scenarioPostNovo,
		CenarioPatchTimeline:       stats.scenarioPatchTimeline,
		CenarioPatchAndamento:      stats.scenarioPatchAndamento,
		CenarioPatchDono:           stats.scenarioPatchDono,
		DryRunSkipLLM:              r.dryRunSkipLLM,
		Atendimentos:               items,
	}
}

// dryRunSkipLLMEnabled resolve o modo opcional de dry-run sem LLM: só tem efeito em
// dry-run e aceita tanto a flag CLI (--dry-run-sem-llm) quanto dry_run_skip_llm no config.
func dryRunSkipLLMEnabled(dryRun bool, opts config.CLIOptions, cfg *config.Config) bool {
	if !dryRun {
		return false
	}
	if opts.DryRunSkipLLM {
		return true
	}
	return cfg != nil && cfg.DryRunSkipLLM
}

func (r *Runner) writeDryRunFile(window config.ExecutionWindow, stats cycleStats) (string, error) {
	r.dryRunMu.Lock()
	items := make([]dryRunEntry, len(r.dryRunItems))
	copy(items, r.dryRunItems)
	r.dryRunMu.Unlock()

	// Consistência funil x relatório: TotalProntos vem dos contadores (nunca de
	// len(items)) e a diferença entre os dois é reportada como aviso, sem abortar.
	ready := stats.created + stats.updated
	if expected := dryRunExpectedItems(stats); expected != len(items) {
		log.Printf("[AVISO DRY-RUN] Inconsistência de métricas: %d entrada(s) no arquivo, %d esperada(s) pelos contadores (criados=%d, atualizados=%d, pendências=%d, sem LLM=%d).",
			len(items), expected, stats.created, stats.updated, stats.skippedUnregisteredClient, stats.dryRunSemLLM)
	} else {
		log.Printf("[DRY-RUN FUNIL] %d entrada(s) no arquivo = %d pronto(s) (criados %d + atualizados %d) + %d pendência(s) de cadastro + %d sem classificação LLM.",
			len(items), ready, stats.created, stats.updated, stats.skippedUnregisteredClient, stats.dryRunSemLLM)
	}

	report := r.buildDryRunReport(window, stats, items)

	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", err
	}

	filename := fmt.Sprintf("dry_run_atendimentos_%s.json", time.Now().In(config.BrLocation).Format("20060102_150405"))
	if err := os.WriteFile(filename, raw, 0644); err != nil {
		return "", err
	}
	return filename, nil
}

// messageFetchStats consolida o custo da leitura de mensagens por conversa (etapa 5),
// separando o tempo total do lote paralelo da soma das chamadas individuais.
type messageFetchStats struct {
	Conversations int
	Failed        int
	Messages      int
	Calls         timingSnapshot
	Duration      time.Duration
}

// defaultMessageFetchConcurrency é a concorrência padrão da leitura de mensagens por
// conversa quando worker_thread_percent não está configurado.
const defaultMessageFetchConcurrency = 8

func (r *Runner) fetchAllMessagesParallel(ctx context.Context, conversas []chatwoot.Conversation) ([]fetchedConversation, messageFetchStats) {
	results := make([]fetchedConversation, len(conversas))
	stats := messageFetchStats{Conversations: len(conversas)}
	if len(conversas) == 0 {
		return results, stats
	}
	if ctx == nil {
		ctx = context.Background()
	}

	maxConcurrentFetches := r.workerPoolSize(defaultMessageFetchConcurrency)
	sem := make(chan struct{}, maxConcurrentFetches)
	var wg sync.WaitGroup
	var calls timingCounter
	startedAt := time.Now()

	for i, conv := range conversas {
		if ctx.Err() != nil {
			results[i] = fetchedConversation{conv: conv, err: ctx.Err()}
			continue
		}
		wg.Add(1)
		go func(idx int, c chatwoot.Conversation) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = fetchedConversation{conv: c, err: ctx.Err()}
				return
			}

			callStarted := time.Now()
			msgs, err := r.cwClient.FetchMessagesContext(ctx, c.ID)
			calls.observe(time.Since(callStarted), fmt.Sprintf("conversa %d", c.ID))
			results[idx] = fetchedConversation{conv: c, messages: msgs, err: err}
		}(i, conv)
	}
	wg.Wait()

	stats.Duration = time.Since(startedAt)
	stats.Calls = calls.snapshot()
	for _, res := range results {
		if res.err != nil {
			stats.Failed++
			continue
		}
		stats.Messages += len(res.messages)
	}
	return results, stats
}

// describeCNPJWarnings resume os avisos da busca de CNPJ para o log do ciclo.
func describeCNPJWarnings(warnings []string) string {
	if len(warnings) == 0 {
		return "sem avisos"
	}
	return strings.Join(warnings, "; ")
}

func (r *Runner) runFunnel(conversas []chatwoot.Conversation, orgMap *chatwoot.OrganizationMap, dryRun bool) cycleStats {
	stats := cycleStats{captured: len(conversas)}
	// Marco inicial do funil pré-LLM, usado no breakdown de timing da etapa 5.
	preLLMStarted := time.Now()

	// Contexto único para as buscas de mensagens e histórico de contato: cancela junto no
	// fim do funil e respeita o teto de duração do ciclo.
	lookupCtx, cancelLookup := r.cycleContext()
	defer cancelLookup()

	fetched, msgStats := r.fetchAllMessagesParallel(lookupCtx, conversas)

	// Cache em memória por contact_id + buscas concorrentes (concorrência limitada pelo
	// worker_thread_percent/valor fixo) do fallback de CNPJ: resultados positivos e negativos
	// ficam memorizados e a varredura sequencial do funil apenas consulta o cache.
	var historyCache *contactHistoryCache
	if r.cwClient != nil {
		historyCache = newContactHistoryCache(r.cwClient, lookupCtx, r.workerPoolSize(defaultHistoryLookupConcurrency))
		historyCache.Prefetch(collectContactHistoryRequests(fetched))
	}

	// Lookup do fallback de CNPJ respaldado pelo cache (positivo e negativo) já prefetchado;
	// fica nil quando não há cliente do Chatwoot disponível.
	var historyLookup llm.HistoryLookup
	if historyCache != nil {
		historyLookup = historyCache.Lookup()
	}

	jobs := make([]llm.AnalysisJob, 0, len(conversas))
	candidates := make([]*ticketCandidate, 0, len(conversas))

	for _, item := range fetched {
		conv := item.conv
		if item.err != nil {
			stats.messagesFailed++
			log.Printf("[AVISO CHATWOOT] Falha ao carregar as mensagens da conversa %d: %v", conv.ID, item.err)
			continue
		}

		// Mantém todas as conversas de todos os status (open, pending, resolved, snoozed).
		analysis := sla.AnalyzeConversation(conv, item.messages, orgMap)

		// CNPJ: conversa atual -> cache persistente por contact_id -> histórico do contato
		// (Chatwoot, via cache por contact_id). O descarte só acontece depois de esgotadas
		// todas as fontes (resolution.ShouldDiscard()).
		sanitized, cnpj := r.resolveCandidateTranscript(conv, item.messages, historyLookup)
		if cnpj.CNPJ == "" {
			stats.withoutCNPJ++
			log.Printf("[AVISO CNPJ] Conversa %d descartada: CNPJ ausente na conversa e no histórico do contato %d (%s).",
				conv.ID, cnpj.ContactID, describeCNPJWarnings(cnpj.Warnings))
			continue
		}
		if cnpj.Source == llm.CNPJSourceHistory {
			log.Printf("[CNPJ] Conversa %d: usando %s recuperado do histórico do contato %d.",
				conv.ID, cnpj.FormattedCNPJ, cnpj.ContactID)
		}
		r.rememberCNPJ(cnpj.ContactID, cnpj.CNPJ, cnpj.Source)
		stats.withCNPJ++

		// Leitura do BadgerDB é somente consulta: também é feita em dry-run para que o
		// relatório e os cenários de decisão reflitam o estado real do mapeamento.
		var existing *storage.TicketRecord
		if r.store != nil {
			rec, err := r.store.GetTicket(conv.ID)
			if err != nil {
				stats.storageFailed++
				log.Printf("[ERRO STORAGE] Falha ao ler o chamado %d do BadgerDB: %v", conv.ID, err)
				continue
			}
			existing = rec
		}

		// Governança: atendimento já lançado no ERP e marcado para revisão/ignorado não é
		// alterado em ciclos seguintes (flag resolvedor_inativo_kanban ou ignorar_revisao_dono).
		if flag, ignored := ignoreFlagInRecord(existing); ignored {
			stats.skipped++
			log.Printf("[FUNIL IGNORADO] Conversa %d: atendimento ERP %d marcado com %s; sem alterações neste ciclo.",
				conv.ID, existing.ERPTicketID, flag)
			continue
		}

		// Cache negativo: falhas recentes entram em backoff para não gastar LLM/ERP a cada ciclo.
		if !dryRun && shouldBackoff(existing, time.Now()) {
			stats.skippedBackoff++
			ultimoErro := ""
			if existing != nil {
				ultimoErro = existing.LastError
			}
			log.Printf("[FUNIL BACKOFF] Conversa %d: %d tentativa(s) falha(s) recente(s); aguardando backoff. Último erro: %s",
				conv.ID, existing.Attempts, ultimoErro)
			continue
		}

		initialMotivo := ""
		initialDescricao := ""
		if existing != nil {
			initialMotivo = existing.Motivo
			initialDescricao = existing.Descricao
		}
		status := effectiveERPStatus(resolveERPStatus(conv.Status, initialMotivo, sanitized.CompactPrompt, initialDescricao), analysis.Resolution)
		hasERPTicket := existing != nil && existing.ERPTicketID > 0

		// Filtra conversas falso-positivo apenas na criação (sem chamado no ERP): tickets já
		// existentes precisam ter o status/SLA propagados via PUT em vez de ficarem congelados.
		if !hasERPTicket && isFalsePositiveOpen(conv.Status, status, sanitized.CompactPrompt, initialDescricao) {
			stats.skippedFalsePositive++
			continue
		}

		candidate := &ticketCandidate{
			conversation: conv,
			messages:     item.messages,
			sanitized:    sanitized,
			analysis:     analysis,
			status:       status,
			existing:     existing,
			contactName:  contactName(conv),
		}

		// Modo --corrigir-dono: atua apenas em chamados já existentes e somente quando
		// o responsável resolvido difere do último persistido (sem acionar a LLM).
		if r.corrigirDono {
			if !hasERPTicket {
				stats.skipped++
				continue
			}
			candidate.decision = r.decisionFor(candidate, true)
			if candidate.decision != scenarioPatchCorrecaoDono {
				stats.skipped++
				continue
			}
			bumpScenario(&stats, candidate.decision)
			if dryRun {
				if err := r.persistTicket(candidate, fieldsFromRecord(existing), true); err != nil {
					stats.erpFailed++
					log.Printf("[ERRO ERP] Falha ao simular correção de dono da conversa %d: %v", conv.ID, err)
					continue
				}
				if candidate.deferredPending {
					stats.skippedUnregisteredClient++
					continue
				}
				stats.updated++
				continue
			}
			if err := r.persistTicket(candidate, fieldsFromRecord(existing), false); err != nil {
				stats.erpFailed++
				log.Printf("[ERRO ERP] Falha ao corrigir dono da conversa %d: %v", conv.ID, err)
				r.recordFailure(candidate, fieldsFromRecord(existing), true, err)
				continue
			}
			stats.updated++
			log.Printf("[MODO CORRIGIR DONO] Conversa %d: atendenteResponsavel atualizado (PATCH_CORRECAO_DONO).", conv.ID)
			continue
		}

		// O funil determinístico (E1/E2) vale também em dry-run: sem isso o relatório não
		// mostrava quantas conversas seriam ignoradas por hash nem quais seriam
		// reaproveitadas, e os contadores do funil divergiam do arquivo gerado.
		stage := decideFunnelStage(existing, sanitized.ContentHash, status)
		// Tentativa anterior falhou no ERP: força o reprocessamento com os campos já
		// classificados (0 tokens) em vez de tratar como skip definitivo.
		if stage == stageSkip && existing != nil && existing.Attempts > 0 {
			stage = stageRefresh
		}
		// Pendência de cadastro (cliente ainda inexistente no ERP): reavalia a cada
		// ciclo com os campos já classificados (0 tokens) até o cliente ser cadastrado.
		if stage == stageSkip && isPendingRegistration(existing) {
			stage = stageRefresh
		}
		switch stage {
		case stageSkip:
			// Estágio 1: mesmo ContentHash (SHA-256) e mesmo status -> 0 tokens e 0 escritas.
			stats.skipped++
			stats.stage1Skip++
			continue

		case stageRefresh:
			// Estágio 2: mesmo ContentHash -> reaproveita a classificação da LLM,
			// atualiza SLA/status e envia PATCH/PUT ao ERP (0 tokens de LLM).
			candidate.decision = r.decisionFor(candidate, true)
			bumpScenario(&stats, candidate.decision)
			if err := r.persistTicket(candidate, fieldsFromRecord(existing), dryRun); err != nil {
				stats.erpFailed++
				log.Printf("[ERRO ERP] Falha ao atualizar a conversa %d (status %s): %v", conv.ID, status, err)
				if !dryRun {
					r.recordFailure(candidate, fieldsFromRecord(existing), true, err)
				}
				continue
			}
			if candidate.deferredPending {
				// Cliente ainda não cadastrado no ERP: nada foi enviado; a pendência
				// continua registrada no artefato e será reavaliada no próximo ciclo.
				stats.skippedUnregisteredClient++
				continue
			}
			stats.stage2Refresh++
			if hasERPTicket {
				stats.updated++
			} else {
				stats.created++
			}
			log.Printf("[FUNIL E2] Conversa %d: hash inalterado, classificação reaproveitada (0 tokens) | status ERP: %s | tempo efetivo: %s.",
				conv.ID, status, effectiveStart(analysis).Format("2006-01-02 15:04:05"))
			continue
		}

		// Modo opcional --dry-run-sem-llm: nenhuma chamada à LLM é feita. A conversa é
		// registrada no relatório com a decisão DRY_RUN_SEM_LLM, reaproveitando o payload
		// já persistido quando existe (mesmo comportamento de diff do E2, mas sem ERP).
		if dryRun && r.dryRunSkipLLM {
			stats.stage3LLM++
			candidate.decision = scenarioDryRunSemLLM
			candidate.semClassificacaoLLM = true
			if err := r.persistTicket(candidate, fieldsFromRecord(existing), true); err != nil {
				stats.erpFailed++
				log.Printf("[ERRO DRY-RUN SEM LLM] Falha ao registrar a conversa %d: %v", conv.ID, err)
				continue
			}
			if candidate.deferredPending {
				stats.skippedUnregisteredClient++
				continue
			}
			stats.dryRunSemLLM++
			continue
		}

		// Estágio 3: conversa nova ou com conteúdo alterado -> dispatch para o pool da LLM.
		stats.stage3LLM++
		jobs = append(jobs, llm.AnalysisJob{
			ChatwootID:      conv.ID,
			CNPJ:            sanitized.CNPJ,
			ContentHash:     sanitized.ContentHash,
			CompactPrompt:   sanitized.CompactPrompt,
			TransferSummary: candidate.analysis.TransferSummary,
		})
		candidates = append(candidates, candidate)
	}

	// Breakdown da etapa 5: separa a leitura de mensagens por conversa e o fallback de
	// CNPJ no histórico do contato do restante do funil determinístico (SLA, hash,
	// filtro de falso-positivo, BadgerDB e E2/ERP).
	//
	// O "restante" é calculado subtraindo do total apenas os tempos de PAREDE
	// (wall-clock) de cada fase. A soma das chamadas HTTP de cada fase é concorrente e
	// pode exceder o wall-clock do lote inteiro; por isso é impressa à parte, como custo
	// acumulado das chamadas, e nunca entra na conta do restante nem no total.
	preLLMDuration := time.Since(preLLMStarted)
	historyStats := historyCache.Snapshot()
	deterministicRest := preLLMRest(preLLMDuration, msgStats.Duration, historyStats.Duration)
	log.Printf("[ETAPA 5 PRÉ-LLM BREAKDOWN] total pré-LLM (wall-clock): %s | leitura de mensagens por conversa: wall-clock %s (%d conversas, %d mensagens, %d falhas) | chamadas de mensagens (soma concorrente, mais lenta: %s): %s | histórico de contato (fallback de CNPJ): wall-clock %s (%d contatos, %d chamadas ao Chatwoot, %d hits de cache) | chamadas de histórico (soma concorrente, mais lento: %s): %s | restante sequencial do funil determinístico (SLA, CNPJ, hash, filtro, Badger e E2): %s | observação: as somas de chamadas concorrentes são custo acumulado e não somam para o total",
		formatDuration(preLLMDuration),
		formatDuration(msgStats.Duration), msgStats.Conversations, msgStats.Messages, msgStats.Failed,
		msgStats.Calls.formatSlowest(), formatDuration(msgStats.Calls.Total),
		formatDuration(historyStats.Duration), historyStats.Contacts, historyStats.Calls, historyStats.Hits,
		historyStats.Timing.formatSlowest(), formatDuration(historyStats.Timing.Total),
		formatDuration(deterministicRest))

	if len(jobs) == 0 {
		return stats
	}

	log.Printf("5.1. Enviando %d conversa(s) ao worker pool da LLM (%d workers)...",
		len(jobs), r.llmClient.Workers())
	llmCtx, cancelLLM := r.cycleContext()
	outputs := r.llmClient.ProcessBatch(llmCtx, jobs)
	cancelLLM()

	for idx, out := range outputs {
		if idx >= len(candidates) {
			break
		}
		candidate := candidates[idx]

		if out.Err != nil {
			stats.llmFailed++
			if llm.IsPermanent(out.Err) {
				log.Printf("[AVISO LLM] Conversa %d falhou na LLM (falha permanente, reavaliada só após o backoff): %v", out.ChatwootID, out.Err)
			} else {
				log.Printf("[AVISO LLM] Conversa %d falhou na LLM: %v", out.ChatwootID, out.Err)
			}
			// Dead-letter compacto (não-bloqueante) antes do cache negativo: preserva a
			// falha para reprocessamento manual sem depender do BadgerDB.
			r.writeLLMDeadLetter(candidate, out.Err, out.Attempts, out.Duration)
			// Sem classificação não há campos para cachear; o backoff evita repetir a LLM.
			r.recordFailure(candidate, ticketFields{}, false, out.Err)
			continue
		}

		fields := fieldsFromOutput(out, candidate.conversation)
		candidate.status = effectiveERPStatus(resolveERPStatus(candidate.conversation.Status, fields.Motivo, candidate.sanitized.CompactPrompt, fields.Descricao), candidate.analysis.Resolution)

		// Filtro pós-LLM de falso-positivo: barra apenas a criação de chamados novos. Tickets já
		// existentes no ERP precisam receber o status/SLA atualizados, sem bloquear o upsert.
		if isFalsePositiveOpen(candidate.conversation.Status, candidate.status, candidate.sanitized.CompactPrompt, fields.Descricao) &&
			(candidate.existing == nil || candidate.existing.ERPTicketID == 0) {
			stats.skippedFalsePositive++
			continue
		}

		hashUnchanged := candidate.existing != nil &&
			sameContentHash(candidate.existing.ContentHash, candidate.sanitized.ContentHash)
		candidate.decision = r.decisionFor(candidate, hashUnchanged)
		bumpScenario(&stats, candidate.decision)

		if err := r.persistTicket(candidate, fields, dryRun); err != nil {
			stats.erpFailed++
			log.Printf("[ERRO ERP] Falha ao processar a conversa %d: %v", candidate.conversation.ID, err)
			// Mantém a classificação da LLM no cache negativo: o próximo ciclo retenta o
			// ERP com 0 tokens (o POST deduplica por linkWhatsapp).
			r.recordFailure(candidate, fields, true, err)
			continue
		}

		if candidate.deferredPending {
			stats.skippedUnregisteredClient++
			continue
		}
		if candidate.existing == nil || candidate.existing.ERPTicketID == 0 {
			stats.created++
		} else {
			stats.updated++
		}
	}

	return stats
}

func (r *Runner) persistTicket(c *ticketCandidate, fields ticketFields, dryRun bool) error {
	codigoCliente := ""
	if c.existing != nil {
		codigoCliente = strings.TrimSpace(c.existing.CodigoCliente)
	}

	semCadastro := false
	if codigoCliente == "" {
		code, unregistered, err := r.erpClient.EnsureClientByCNPJ(c.sanitized.FormattedCNPJ, c.contactName, dryRun)
		if err != nil {
			return err
		}
		codigoCliente = code
		semCadastro = unregistered
	}

	// Cliente inexistente no ERP (sem cadastro aproveitável): o chamado NÃO é criado com
	// codigoCliente vazio. A conversa vira pendência de cadastro em artefato próprio
	// (JSON + CSV) e é reavaliada nos próximos ciclos. Atendimentos já existentes no ERP
	// (ERPTicketID > 0) seguem o fluxo normal de atualização para não perder o vínculo.
	if (semCadastro || strings.TrimSpace(codigoCliente) == "") &&
		(c.existing == nil || c.existing.ERPTicketID == 0) {
		r.deferPendingRegistration(c, fields, dryRun)
		return nil
	}

	payload := r.buildPayload(c, codigoCliente, semCadastro, fields)

	if dryRun {
		r.dryRunMu.Lock()
		r.dryRunItems = append(r.dryRunItems, dryRunEntry{
			ChatwootID:           c.conversation.ID,
			ERPTicketID:          dryRunERPTicketID(c.existing),
			ChatwootStatus:       c.conversation.Status,
			AtendenteResponsavel: strings.TrimSpace(c.analysis.FinalAgentName),
			DepartamentoFinal:    r.departamentoFinalFor(c),
			ClienteExiste:        !semCadastro && codigoCliente != "",
			TransferSummary:      c.analysis.TransferSummary,
			Decisao:              string(c.decision),
			SemClassificacaoLLM:  c.semClassificacaoLLM,
			PayloadERP:           payload,
		})
		r.dryRunMu.Unlock()
		return nil
	}

	ticketID, err := r.erpClient.UpsertTicket(c.existing, payload)
	if err != nil {
		return err
	}
	if ticketID == 0 && c.existing != nil {
		ticketID = c.existing.ERPTicketID
	}

	record := r.buildRecord(c, ticketID, codigoCliente, fields)
	if payload.AtendenteResponsavel != nil {
		record.AtendenteResponsavelID = *payload.AtendenteResponsavel
	}
	return r.store.SaveTicket(record)
}

func (r *Runner) buildPayload(c *ticketCandidate, codigoCliente string, semCadastro bool, fields ticketFields) erp.TicketPayload {
	ts := c.analysis.Timestamps
	chamadoAt, startedAt := resolveInteractionWindow(c.analysis, c.messages)

	var cnpj *string
	if formatted := strings.TrimSpace(c.sanitized.FormattedCNPJ); formatted != "" {
		cnpj = payloadStringPtr(formatted)
	}

	var nomePessoa *string
	if nome := strings.TrimSpace(fields.NomePessoaAtendida); nome != "" {
		nomePessoa = payloadStringPtr(nome)
	}

	var rede *string
	if fields.Rede != nil {
		if trimmed := strings.TrimSpace(*fields.Rede); trimmed != "" {
			rede = payloadStringPtr(trimmed)
		}
	}

	// Assuntos e motivos nunca podem ir como null: o ERP rejeita o payload (400/422).
	assuntos := fields.Assuntos
	if len(assuntos) == 0 {
		assuntos = map[string][]string{}
	}
	motivos := fields.Motivos
	if len(motivos) == 0 {
		motivos = []string{}
	}

	if chamadoAt.IsZero() || startedAt.IsZero() {
		log.Printf("[AVISO TIMESTAMP] Conversa %d sem marcos temporais confiáveis; dataChamado/horaChamado/dataInicioEfetivo/horaInicioEfetivo ficarão vazios.", c.conversation.ID)
	}

	var dataFinalizacao, horaFinalizacao *string
	if c.status == statusResolvidoERP {
		// Finalização = encerramento efetivo do motor de SLA (horário da resolução
		// humana quando existe; nil em conversa reaberta).
		finalizedAt := time.Time{}
		switch {
		case c.analysis.Timestamps.FinalizadoAt != nil && !c.analysis.Timestamps.FinalizadoAt.IsZero():
			finalizedAt = *c.analysis.Timestamps.FinalizadoAt
		case ts.ClosedAt != nil && !ts.ClosedAt.IsZero():
			finalizedAt = *ts.ClosedAt
		case !c.analysis.Resolution.EndsReopened:
			finalizedAt = ts.LastActivityAt
		}
		if data := formatDayOrEmpty(finalizedAt); data != "" {
			dataFinalizacao = payloadStringPtr(data)
			if hora := formatClockOrEmpty(finalizedAt); hora != "" {
				horaFinalizacao = payloadStringPtr(hora)
			}
		}
	}

	var linkWhatsapp *string
	if link := strings.TrimSpace(r.conversationLink(c.conversation.ID)); link != "" {
		linkWhatsapp = payloadStringPtr(link)
	}

	// dataAtendimento: usa o marco de abertura da interação (chamadoAt), cobrindo
	// conversas outbound em que a criação do registro no Chatwoot difere da interação real.
	dataAtendimentoAt := chamadoAt
	if dataAtendimentoAt.IsZero() {
		dataAtendimentoAt = ts.CreatedAt
	}
	if dataAtendimentoAt.IsZero() {
		dataAtendimentoAt = startedAt
	}

	return erp.TicketPayload{
		CodigoCliente:        codigoCliente,
		ClienteSemCadastro:   semCadastro || codigoCliente == "",
		CNPJ:                 cnpj,
		NomePessoaAtendida:   nomePessoa,
		DataAtendimento:      formatDayOrEmpty(dataAtendimentoAt),
		DataChamado:          formatDayOrEmpty(chamadoAt),
		HoraChamado:          formatClockOrEmpty(chamadoAt),
		DataInicioEfetivo:    formatDayOrEmpty(startedAt),
		HoraInicioEfetivo:    formatClockOrEmpty(startedAt),
		DataFinalizacao:      dataFinalizacao,
		HoraFinalizacao:      horaFinalizacao,
		Motivo:               fields.Motivo,
		Motivos:              motivos,
		Assuntos:             assuntos,
		Descricao:            r.decoratedDescricao(c, fields.Descricao),
		LinkWhatsapp:         linkWhatsapp,
		Status:               c.status,
		LojaEhRede:           rede != nil,
		Rede:                 rede,
		SLATimeline:          erp.BuildSLATimeline(c.analysis.Timeline),
		AtendenteResponsavel: r.atendenteResponsavelFor(c),
	}
}

func payloadStringPtr(value string) *string {
	return &value
}

// formatDayOrEmpty formata a data no layout do ERP, sinalizando ausência com string vazia.
func formatDayOrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(dateLayout)
}

// formatClockOrEmpty formata o horário no layout do ERP, sinalizando ausência com string vazia.
func formatClockOrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(timeLayout)
}

func (r *Runner) buildRecord(c *ticketCandidate, ticketID int, codigoCliente string, fields ticketFields) storage.TicketRecord {
	record := storage.TicketRecord{
		ChatwootID:         c.conversation.ID,
		ERPTicketID:        ticketID,
		CNPJ:               c.sanitized.FormattedCNPJ,
		CodigoCliente:      codigoCliente,
		Status:             c.status,
		ChatwootUpdatedAt:  chatwootUpdatedAt(c.conversation),
		ContentHash:        c.sanitized.ContentHash,
		NomePessoaAtendida: fields.NomePessoaAtendida,
		Descricao:          r.decoratedDescricao(c, fields.Descricao),
		Motivo:             fields.Motivo,
		Motivos:            fields.Motivos,
		Rede:               fields.Rede,
		SLATimeline:        c.analysis.Timeline,
	}

	// Assuntos nunca podem ser persistidos como null: mantém {} quando o chamado não
	// possui assuntos classificados, evitando payloads inválidos em replays do BadgerDB.
	assuntos := fields.Assuntos
	if len(assuntos) == 0 {
		assuntos = map[string][]string{}
	}
	if raw, err := json.Marshal(assuntos); err == nil {
		record.Assuntos = raw
	}

	return record
}

func fieldsFromRecord(rec *storage.TicketRecord) ticketFields {
	if rec == nil {
		return ticketFields{}
	}

	fields := ticketFields{
		NomePessoaAtendida: rec.NomePessoaAtendida,
		Descricao:          rec.Descricao,
		Motivo:             rec.Motivo,
		Motivos:            append([]string(nil), rec.Motivos...),
		Rede:               rec.Rede,
	}

	if len(rec.Assuntos) > 0 {
		var assuntos map[string][]string
		if err := json.Unmarshal(rec.Assuntos, &assuntos); err == nil {
			fields.Assuntos = assuntos
		}
	}

	return fields
}

func fieldsFromOutput(out llm.AnalysisOutput, conv chatwoot.Conversation) ticketFields {
	llmName := ""
	if out.NomePessoaAtendida != nil {
		llmName = *out.NomePessoaAtendida
	}

	return ticketFields{
		NomePessoaAtendida: resolveCustomerNameFinal(llmName, conv),
		Descricao:          out.Descricao,
		Motivo:             out.Motivo,
		Motivos:            out.Motivos,
		Assuntos:           out.Assuntos,
		Rede:               out.Rede,
	}
}

func resolveCustomerNameFinal(llmName string, conv chatwoot.Conversation) string {
	cleaned := strings.TrimSpace(llmName)
	lower := strings.ToLower(cleaned)

	invalidTerms := []string{"null", "none", "", "bom dia", "boa tarde", "boa noite", "cliente", "suporte", "atendimento", "loja"}
	isValid := true
	for _, term := range invalidTerms {
		if lower == term || strings.HasPrefix(lower, "bom dia") || strings.HasPrefix(lower, "boa tarde") || strings.HasPrefix(lower, "boa noite") {
			isValid = false
			break
		}
	}

	if isValid && len(cleaned) >= 2 {
		return cleaned
	}

	if name := strings.TrimSpace(conv.Meta.Contact.Name); name != "" && !strings.Contains(strings.ToLower(name), "drogaria") && !strings.Contains(strings.ToLower(name), "farmacia") && !strings.Contains(strings.ToLower(name), "farmácia") {
		return name
	}

	if name := strings.TrimSpace(conv.Meta.Sender.Name); name != "" && !strings.Contains(strings.ToLower(name), "drogaria") && !strings.Contains(strings.ToLower(name), "farmacia") && !strings.Contains(strings.ToLower(name), "farmácia") {
		return name
	}

	// Sem nome confiável: retorna vazio para o payload enviar null em vez de "Cliente".
	return ""
}

func isFalsePositiveOpen(chatwootStatus, erpStatus, transcript, descricao string) bool {
	cw := strings.ToLower(strings.TrimSpace(chatwootStatus))
	if cw != "open" {
		return false
	}

	if erpStatus == statusResolvidoERP {
		return true
	}

	lowerText := strings.ToLower(transcript + "\n" + descricao)
	closureMarkers := []string{
		"cliente inativo por mais de 30 minutos, conversa encerrada",
		"conversa encerrada por inatividade",
		"conversa foi marcada como resolvida",
		"conversation was resolved",
		"atendimento encerrado",
		"chamado encerrado",
		"protocolo encerrado",
	}
	for _, marker := range closureMarkers {
		if strings.Contains(lowerText, marker) {
			return true
		}
	}

	return false
}

// effectiveERPStatus garante que conversa reaberta após resolução não permaneça como
// RESOLVIDO no ERP (o status efetivo volta a EM_ANDAMENTO e a finalização é limpa).
func effectiveERPStatus(status string, info sla.ResolutionInfo) string {
	if status == statusResolvidoERP && info.EndsReopened {
		return statusEmAndamentoERP
	}
	return status
}

func resolveERPStatus(chatwootStatus, motivo, transcript, descricao string) string {
	switch strings.ToLower(strings.TrimSpace(chatwootStatus)) {
	case "resolved", "closed":
		return statusResolvidoERP
	}

	if strings.EqualFold(strings.TrimSpace(motivo), "Inatividade") {
		return statusResolvidoERP
	}

	lowerText := strings.ToLower(transcript + "\n" + descricao)
	if strings.Contains(lowerText, "cliente inativo por mais de 30 minutos, conversa encerrada") ||
		strings.Contains(lowerText, "conversa encerrada por inatividade") {
		return statusResolvidoERP
	}

	return statusEmAndamentoERP
}

func contactName(conv chatwoot.Conversation) string {
	if name := strings.TrimSpace(conv.Meta.Contact.Name); name != "" {
		return name
	}
	return strings.TrimSpace(conv.Meta.Sender.Name)
}

func chatwootUpdatedAt(conv chatwoot.Conversation) int64 {
	if conv.LastActivityAt > 0 {
		return conv.LastActivityAt
	}
	if conv.UpdatedAt > 0 {
		return int64(conv.UpdatedAt)
	}
	return conv.CreatedAt
}

// effectiveStart devolve o fallback de início efetivo a partir do SLA da conversa.
func effectiveStart(analysis sla.AnalysisResult) time.Time {
	if analysis.Timestamps.FirstResponseAt != nil && !analysis.Timestamps.FirstResponseAt.IsZero() {
		return *analysis.Timestamps.FirstResponseAt
	}
	if !analysis.Timestamps.StartedAt.IsZero() {
		return analysis.Timestamps.StartedAt
	}
	return analysis.Timestamps.CreatedAt
}

// resolveInteractionWindow alinha os marcos do payload com a interação real: o início
// efetivo (horaInicioEfetivo) é a primeira resposta do atendente humano final e a
// abertura do chamado (horaChamado) é a mensagem do cliente imediatamente anterior a
// ela. Sem esses marcos, recai para a criação da conversa e para a primeira resposta
// humana, garantindo sempre HoraInicioEfetivo >= HoraChamado.
func resolveInteractionWindow(analysis sla.AnalysisResult, messages []chatwoot.Message) (time.Time, time.Time) {
	// O motor de SLA já alinha os marcos do atendente humano ativo (ChamadoAt/
	// InicioEfetivoAt); quando presentes, são a fonte única da verdade.
	if !analysis.Timestamps.ChamadoAt.IsZero() {
		return clampTemporalOrder(analysis.Timestamps.ChamadoAt, effectiveStart(analysis))
	}

	openedAt := interactionStartFallback(analysis.Timestamps)
	startedAt := effectiveStart(analysis)

	agentID, agentName := finalAgentReference(analysis)
	replyAt, replyIdx, ok := finalAgentFirstReply(messages, agentID, agentName)
	if !ok {
		return clampTemporalOrder(openedAt, startedAt)
	}

	triggerAt, found := customerTriggerBefore(messages, replyIdx)
	if !found {
		// Conversa iniciada pelo atendente (outbound): o chamado começa na própria
		// primeira resposta, não na criação do registro no Chatwoot.
		if firstNonSystemMessageIsOutgoing(messages) {
			return clampTemporalOrder(replyAt, replyAt)
		}
		// Atendente respondeu sem mensagem do cliente imediatamente anterior (ex.: follow-up):
		// mantém a abertura na criação da conversa e o início efetivo na resposta humana.
		return clampTemporalOrder(openedAt, replyAt)
	}

	return clampTemporalOrder(triggerAt, replyAt)
}

// firstNonSystemMessageIsOutgoing indica se a primeira mensagem não-sistema partiu do
// atendente (conversa outbound, iniciada pelo próprio atendimento).
func firstNonSystemMessageIsOutgoing(messages []chatwoot.Message) bool {
	for _, msg := range messages {
		if msg.MessageType == messageTypeSystem {
			continue
		}
		return msg.MessageType == messageTypeOutgoing
	}
	return false
}

// interactionStartFallback define a abertura do chamado quando não há mensagem do cliente.
func interactionStartFallback(ts sla.ConversationTimestamps) time.Time {
	switch {
	case !ts.CreatedAt.IsZero():
		return ts.CreatedAt.In(config.BrLocation)
	case !ts.StartedAt.IsZero():
		return ts.StartedAt.In(config.BrLocation)
	case !ts.LastActivityAt.IsZero():
		return ts.LastActivityAt.In(config.BrLocation)
	default:
		// Não inventa timestamp: devolve zero para o payload sinalizar ausência.
		return time.Time{}
	}
}

// clampTemporalOrder garante HoraInicioEfetivo >= HoraChamado e elimina marcos zerados.
func clampTemporalOrder(openedAt, startedAt time.Time) (time.Time, time.Time) {
	if startedAt.IsZero() {
		startedAt = openedAt
	}
	if openedAt.IsZero() {
		openedAt = startedAt
	}
	if startedAt.Before(openedAt) {
		startedAt = openedAt
	}
	return openedAt, startedAt
}

// finalAgentReference devolve ID e nome do atendente humano final da conversa.
func finalAgentReference(analysis sla.AnalysisResult) (int, string) {
	name := strings.TrimSpace(analysis.FinalAgentName)
	if name == "" {
		return 0, ""
	}
	for i := len(analysis.Timeline) - 1; i >= 0; i-- {
		entry := analysis.Timeline[i]
		if entry.AgentID <= 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(entry.AgentName), name) {
			return entry.AgentID, name
		}
	}
	return 0, name
}

// finalAgentFirstReply localiza a primeira resposta enviada ao cliente pelo atendente
// final, ignorando mensagens de sistema, do cliente e de integrações/bots.
func finalAgentFirstReply(messages []chatwoot.Message, agentID int, agentName string) (time.Time, int, bool) {
	target := normalizeAgentName(agentName)
	if target == "" && agentID <= 0 {
		return time.Time{}, -1, false
	}

	for idx, msg := range messages {
		if !isHumanOutgoing(msg) {
			continue
		}
		if agentID > 0 && msg.Sender.ID == agentID {
			if at := messageTimestamp(msg); !at.IsZero() {
				return at, idx, true
			}
			continue
		}
		if target != "" && normalizeAgentName(msg.Sender.Name) == target {
			if at := messageTimestamp(msg); !at.IsZero() {
				return at, idx, true
			}
		}
	}

	return time.Time{}, -1, false
}

// customerTriggerBefore busca a mensagem do cliente imediatamente anterior à resposta.
func customerTriggerBefore(messages []chatwoot.Message, replyIdx int) (time.Time, bool) {
	for idx := replyIdx - 1; idx >= 0; idx-- {
		if !isCustomerMessage(messages[idx]) {
			continue
		}
		if at := messageTimestamp(messages[idx]); !at.IsZero() {
			return at, true
		}
	}
	return time.Time{}, false
}

// messageTimestamp converte o epoch (segundos) da mensagem para o fuso oficial de operação.
func messageTimestamp(msg chatwoot.Message) time.Time {
	if msg.CreatedAt <= 0 {
		return time.Time{}
	}
	return time.Unix(msg.CreatedAt, 0).In(config.BrLocation)
}

// isHumanOutgoing indica mensagem de saída de um atendente humano (não bot/cliente).
func isHumanOutgoing(msg chatwoot.Message) bool {
	if msg.MessageType != messageTypeOutgoing {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(msg.Sender.Type)) {
	case "contact", "agent_bot", "agentbot", "bot":
		return false
	}
	return true
}

// isCustomerMessage indica mensagem recebida do cliente no WhatsApp.
func isCustomerMessage(msg chatwoot.Message) bool {
	if msg.MessageType != messageTypeIncoming {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(msg.Sender.Type)) {
	case "user", "agent_bot", "agentbot", "bot":
		return false
	}
	return true
}

// normalizeAgentName padroniza nomes para comparação tolerante (caixa e espaços).
func normalizeAgentName(name string) string {
	return strings.Join(strings.Fields(strings.ToLower(name)), " ")
}

func (r *Runner) conversationLink(conversationID int) string {
	base := strings.TrimRight(r.cfg.ChatwootURL, "/")
	if base == "" {
		log.Println("[AVISO] chatwoot_url não configurada: linkWhatsapp será gravado vazio.")
		return ""
	}
	if r.cfg.ChatwootTeamID > 0 {
		return fmt.Sprintf(teamConversationLinkLayout, base, r.cfg.ChatwootAccountID, r.cfg.ChatwootTeamID, conversationID)
	}
	return fmt.Sprintf(conversationLinkLayout, base, r.cfg.ChatwootAccountID, conversationID)
}

const fileLockStaleAfter = 6 * time.Hour

// acquireFileLock garante exclusão mútua entre processos via arquivo de lock.
func (r *Runner) acquireFileLock() (*lock.FileLock, error) {
	lockDir := "./data/locks"
	if r.cfg != nil && strings.TrimSpace(r.cfg.LockDir) != "" {
		lockDir = strings.TrimSpace(r.cfg.LockDir)
	}
	return lock.AcquireWithStale(filepath.Join(lockDir, "autochamados.lock"), fileLockStaleAfter)
}

// stateFilePath devolve o caminho do checkpoint incremental (fora do BadgerDB).
func (r *Runner) stateFilePath() string {
	stateDir := "./data/state"
	if r.cfg != nil && strings.TrimSpace(r.cfg.StateDir) != "" {
		stateDir = strings.TrimSpace(r.cfg.StateDir)
	}
	return filepath.Join(stateDir, "auto_checkpoint.json")
}

// isAutomaticWindow indica janelas geradas pelo agendamento incremental (não manuais).
func isAutomaticWindow(source string) bool {
	switch strings.TrimSpace(source) {
	case "incremental", "incremental-capped", "bootstrap-24h", "default-start-date":
		return true
	}
	return false
}

// writeFailureAlert registra a falha em logs_dir/falhas.log sem bloquear o ciclo.
func (r *Runner) writeFailureAlert(step string, cause error) {
	if r.cfg == nil {
		return
	}
	logsDir := strings.TrimSpace(r.cfg.LogsDir)
	if logsDir == "" {
		logsDir = "./logs"
	}
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		return
	}
	file, err := os.OpenFile(filepath.Join(logsDir, "falhas.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer file.Close()
	line := fmt.Sprintf("%s [ALERTA] %s: %v\n", time.Now().In(config.BrLocation).Format(time.RFC3339), step, cause)
	_, _ = file.WriteString(line)
}

func main() {
	opts := config.ParseCLI()

	cfg, err := config.Load(opts.ConfigPath)
	if err != nil {
		log.Fatalf("[FATAL] %v", err)
	}

	store, err := storage.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("[FATAL] Falha ao abrir BadgerDB: %v", err)
	}
	defer func() {
		log.Println("Encerrando BadgerDB...")
		_ = store.Close()
	}()

	authManager, err := auth.NewManager(cfg)
	if err != nil {
		log.Fatalf("[FATAL] Falha ao inicializar autenticação: %v", err)
	}

	llmClient := llm.NewClient(cfg)
	defer func() {
		log.Println("Encerrando o pool de workers da LLM...")
		llmClient.Close()
	}()

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()

	runner := &Runner{
		cfg:         cfg,
		store:       store,
		authManager: authManager,
		cwClient:    chatwoot.NewClient(authManager.ChatwootClient, cfg),
		erpClient:   erp.NewClient(authManager, cfg),
		llmClient:   llmClient,
		ctx:         runCtx,
	}

	if opts.Manual || opts.Pontual || opts.Retroativo || opts.CorrigirDono || opts.DryRun || opts.StartDate != "" || opts.EndDate != "" {
		if err := runner.ExecuteCycle(opts); err != nil {
			log.Printf("[ERRO CICLO MANUAL] %v", err)
		}
		return
	}

	apiServer := api.NewServer(cfg, store, func(inicio, fim time.Time) error {
		return runner.ExecuteCycle(config.CLIOptions{
			Manual:    true,
			DryRun:    cfg.DryRun,
			StartDate: inicio.In(config.BrLocation).Format(dateLayout),
			EndDate:   fim.In(config.BrLocation).Format(dateLayout),
		})
	})

	if err := apiServer.Start(); err != nil {
		log.Printf("[AVISO API] %v", err)
	} else {
		defer func() {
			if err := apiServer.Shutdown(context.Background()); err != nil {
				log.Printf("[AVISO API] %v", err)
			}
		}()
	}

	c := cron.New(
		cron.WithLocation(config.BrLocation),
		cron.WithChain(cron.SkipIfStillRunning(cron.DefaultLogger)),
	)

	if _, err := c.AddFunc(cfg.CronSchedule, func() {
		if err := runner.ExecuteCycle(config.CLIOptions{DryRun: cfg.DryRun}); err != nil {
			log.Printf("[ERRO CICLO AGENDADO] %v", err)
		}
	}); err != nil {
		log.Fatalf("[FATAL] Expressão Cron inválida (%q): %v", cfg.CronSchedule, err)
	}

	c.Start()
	log.Printf("=== SERVIÇO AUTOCHAMADOS ATIVO ===")
	log.Printf("Agendamento Cron: %q (Fuso: %s)", cfg.CronSchedule, config.BrLocation.String())
	log.Printf("Banco BadgerDB: %s", cfg.DBPath)
	log.Printf("API do Kanban: http://%s", apiServer.Addr())
	log.Printf("Worker Pool LLM: %d workers | %d requisições/minuto | Dry-Run: %v",
		llmClient.Workers(), cfg.LLMRequestsPerMinute, cfg.DryRun)
	if percent := cfg.EffectiveWorkerThreadPercent(); percent > 0 {
		log.Printf("Workers por threads: %d%% de %d threads (mín. 1 | teto max_workers=%d | 0 = sem teto)",
			percent, runtime.NumCPU(), cfg.MaxWorkers)
	}
	log.Println("Aguardando próximo agendamento (pressione Ctrl+C para encerrar)...")

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	<-sigChan

	log.Println("Sinal de encerramento recebido. Cancelando ciclo em andamento e finalizando agendador...")
	// Cancela um eventual lote da LLM em execução antes de parar o agendador.
	cancelRun()
	ctx := c.Stop()
	<-ctx.Done()
	log.Println("Serviço finalizado com segurança.")
}
