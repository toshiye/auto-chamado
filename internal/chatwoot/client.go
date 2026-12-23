package chatwoot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"autochamados/internal/config"
)

// Client encapsula todas as chamadas à API do Chatwoot.
type Client struct {
	httpClient *http.Client
	baseURL    string
	accountID  int
	teamID     int
	// requestGate limita as requisições HTTP simultâneas ao Chatwoot (rate limit
	// cooperativo entre o worker pool principal e as buscas de histórico).
	requestGate chan struct{}
	// pageLookahead sobrescreve conversationPageLookahead quando > 0 (ver
	// SetConversationPageLookahead). Zero mantém o default especulativo.
	pageLookahead int
}

// maxConversationPageLookahead limita o lookahead configurável: lotes muito grandes
// desperdiçam requisições quando a paginação para no meio deles.
const maxConversationPageLookahead = 4

// SetConversationPageLookahead ajusta quantas páginas seguintes podem ser buscadas em
// paralelo depois de uma página cheia. Use 1 para paginação estritamente sequencial
// (menor gasto de rate limit, maior latência); valores acima de maxConversationPageLookahead
// são limitados. Zero/negativo restaura o default (conversationPageLookahead).
//
// A parada antecipada e o descarte de páginas especulativas continuam valendo, então o
// resultado da listagem não muda — só o custo/latência da paginação.
func (c *Client) SetConversationPageLookahead(pages int) {
	if pages <= 0 {
		c.pageLookahead = 0
		return
	}
	if pages > maxConversationPageLookahead {
		pages = maxConversationPageLookahead
	}
	c.pageLookahead = pages
}

// effectivePageLookahead devolve o lookahead em vigor (configurado ou default).
func (c *Client) effectivePageLookahead() int {
	if c.pageLookahead > 0 {
		return c.pageLookahead
	}
	return conversationPageLookahead
}

func NewClient(httpClient *http.Client, cfg *config.Config) *Client {
	// worker_cpu_percent (quando configurado) dimensiona o gate; senão mantém o valor fixo.
	gateSize := cfg.WorkerPoolSize(chatwootMaxConcurrentRequests)
	return &Client{
		httpClient:  httpClient,
		baseURL:     strings.TrimRight(cfg.ChatwootURL, "/"),
		accountID:   cfg.ChatwootAccountID,
		teamID:      cfg.ChatwootTeamID,
		requestGate: make(chan struct{}, gateSize),
	}
}

// Team representa um departamento no Chatwoot (ex: Suporte, Fiscal, Dev, Administrativo).
type Team struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Agent representa um atendente humano cadastrado no Chatwoot.
type Agent struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
	Role  string `json:"role"`
}

// OrganizationMap guarda o relacionamento em memória entre departamentos e atendentes.
type OrganizationMap struct {
	TeamsByID        map[int]string   // team_id -> nome do departamento
	TeamsByName      map[string]int   // nome do departamento (lowercase) -> team_id
	AgentsByID       map[int]string   // agent_id -> nome do agente
	AgentDepartments map[int][]string // agent_id -> lista de departamentos a que pertence
}

// ResolveDepartment retorna o departamento principal de um agente (ou fallback informado).
func (o *OrganizationMap) ResolveDepartment(agentID int, fallbackTeamName string) string {
	if fallbackTeamName != "" {
		return fallbackTeamName
	}
	if depts, ok := o.AgentDepartments[agentID]; ok && len(depts) > 0 {
		return depts[0]
	}
	return "Geral"
}

type ConversationMeta struct {
	Assignee struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"assignee"`
	Team struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"team"`
	Sender struct {
		ID                   int    `json:"id"` // contact_id do remetente quando a conversa é do cliente
		Name                 string `json:"name"`
		Type                 string `json:"type"`
		AdditionalAttributes struct {
			Description string `json:"description"`
		} `json:"additional_attributes"`
	} `json:"sender"`
	Contact struct {
		ID          int    `json:"id"`
		Name        string `json:"name"`
		PhoneNumber string `json:"phone_number"`
		Email       string `json:"email"`
	} `json:"contact"`
}

type Conversation struct {
	ID             int              `json:"id"`
	ContactID      int              `json:"contact_id"` // presente em algumas versões do Chatwoot
	Status         string           `json:"status"`     // "open", "resolved", "pending", "snoozed"
	CreatedAt      int64            `json:"created_at"`
	UpdatedAt      float64          `json:"updated_at"`
	LastActivityAt int64            `json:"last_activity_at"`
	Meta           ConversationMeta `json:"meta"`
}

type listResponse struct {
	Data struct {
		Payload []Conversation `json:"payload"`
	} `json:"data"`
}

type MessageSender struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"` // "user", "agent_bot", "contact"
}

type Message struct {
	ID          int           `json:"id"`
	Content     string        `json:"content"`
	MessageType int           `json:"message_type"` // 0 = cliente, 1 = atendente/bot, 2 = sistema (transferências/status)
	CreatedAt   int64         `json:"created_at"`
	Sender      MessageSender `json:"sender"`
}

type messagesResponse struct {
	Payload []Message `json:"payload"`
}

// Limites defensivos aplicados às varreduras de histórico do contato.
const (
	// defaultHistoryConversations é quantas conversas anteriores são varridas por padrão.
	defaultHistoryConversations = 10
	// maxHistoryConversations evita varreduras ilimitadas quando o chamador pede muitas conversas.
	maxHistoryConversations = 50
	// maxHistoryMessages limita quantas mensagens históricas são carregadas para a busca de CNPJ.
	maxHistoryMessages = 500
	// contactConversationsPageSize é o tamanho de página esperado na API do Chatwoot.
	// É apenas o valor inicial: cada listagem calibra o tamanho efetivo com o que a API
	// realmente devolve (ver advanceContactPageSize), como já ocorre na listagem global.
	contactConversationsPageSize = 20
	// maxContactConversationPages limita a paginação das listagens usadas no histórico.
	maxContactConversationPages = 20
	// maxResponseBytes limita o corpo lido por GET (defesa contra payloads gigantes).
	maxResponseBytes = 8 << 20
	// teamMembersConcurrency limita as consultas paralelas de membros por time.
	teamMembersConcurrency = 4
	// historyFetchConcurrency limita as buscas paralelas de mensagens no histórico.
	historyFetchConcurrency = 4
	// chatwootMaxConcurrentRequests limita as requisições HTTP simultâneas ao Chatwoot
	// (proteção de rate limit compartilhada por todos os fluxos de leitura).
	chatwootMaxConcurrentRequests = 8
	// conversationPageLookahead é quantas páginas seguintes podem ser buscadas em paralelo
	// depois que uma página cheia foi processada. A parada antecipada continua valendo:
	// páginas especulativas além do ponto de parada são descartadas. É o default: o valor
	// pode ser ajustado por SetConversationPageLookahead (1 = sequencial, sem descarte).
	conversationPageLookahead = 2
)

// ContactAttributes guarda os atributos cadastrais do contato no Chatwoot
// (additional_attributes e custom_attributes), usados na busca histórica de CNPJ.
type ContactAttributes struct {
	ID                   int                    `json:"id"`
	Name                 string                 `json:"name"`
	AdditionalAttributes map[string]interface{} `json:"additional_attributes"`
	CustomAttributes     map[string]interface{} `json:"custom_attributes"`
}

// Flatten devolve os valores textuais dos atributos cadastrais prontos para varredura de CNPJ.
// Chaves de mapa são ordenadas para manter a busca determinística entre execuções.
func (a *ContactAttributes) Flatten() []string {
	if a == nil {
		return nil
	}

	sources := make([]string, 0, 8)

	appendValues := func(values map[string]interface{}) {
		if len(values) == 0 {
			return
		}
		keys := make([]string, 0, len(values))
		for k := range values {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, k := range keys {
			switch v := values[k].(type) {
			case string:
				if text := strings.TrimSpace(v); text != "" {
					sources = append(sources, text)
				}
			case bool, float64, int, int64:
				sources = append(sources, fmt.Sprintf("%v", v))
			}
		}
	}

	appendValues(a.AdditionalAttributes)
	appendValues(a.CustomAttributes)

	if name := strings.TrimSpace(a.Name); name != "" {
		sources = append(sources, name)
	}

	return sources
}

// ContactHistoryMessage relaciona uma mensagem histórica à conversa de origem.
type ContactHistoryMessage struct {
	ConversationID        int
	ConversationStatus    string
	ConversationCreatedAt int64
	Message               Message
}

// ContactHistory consolida tudo o que pode conter o CNPJ de um contato: atributos cadastrais,
// conversas anteriores e as mensagens dessas conversas (mais recentes primeiro).
type ContactHistory struct {
	ContactID             int
	SkippedConversationID int
	Attributes            *ContactAttributes
	Conversations         []Conversation
	Messages              []ContactHistoryMessage
	ScannedConversations  int
	Warnings              []string
}

// TextSources devolve os textos históricos na ordem de busca: atributos cadastrais primeiro e,
// em seguida, as mensagens das conversas mais recentes para as mais antigas.
func (h *ContactHistory) TextSources() []string {
	if h == nil {
		return nil
	}

	sources := make([]string, 0, 16+len(h.Messages))
	sources = append(sources, h.Attributes.Flatten()...)

	for _, item := range h.Messages {
		if text := strings.TrimSpace(item.Message.Content); text != "" {
			sources = append(sources, text)
		}
	}

	return sources
}

// FetchOrganizationMap carrega os times, agentes e vínculos entre eles para cálculo preciso de SLA por área.
func (c *Client) FetchOrganizationMap() (*OrganizationMap, error) {
	return c.FetchOrganizationMapContext(context.Background())
}

// FetchOrganizationMapContext é a versão cancelável de FetchOrganizationMap. As consultas
// independentes (agentes, times e membros por time) respeitam o contexto e o limite de
// concorrência compartilhado do client.
func (c *Client) FetchOrganizationMapContext(ctx context.Context) (*OrganizationMap, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	org := &OrganizationMap{
		TeamsByID:        make(map[int]string),
		TeamsByName:      make(map[string]int),
		AgentsByID:       make(map[int]string),
		AgentDepartments: make(map[int][]string),
	}

	// 1. Busca todos os agentes da conta
	agentsURL := fmt.Sprintf("%s/api/v1/accounts/%d/agents", c.baseURL, c.accountID)
	var agents []Agent
	if err := c.getJSONContext(ctx, agentsURL, &agents); err != nil {
		return nil, fmt.Errorf("falha ao buscar agentes do Chatwoot: %w", err)
	}
	for _, a := range agents {
		org.AgentsByID[a.ID] = a.Name
	}

	// 2. Busca todos os departamentos (teams)
	teamsURL := fmt.Sprintf("%s/api/v1/accounts/%d/teams", c.baseURL, c.accountID)
	var teams []Team
	if err := c.getJSONContext(ctx, teamsURL, &teams); err != nil {
		return nil, fmt.Errorf("falha ao buscar times/departamentos do Chatwoot: %w", err)
	}

	for _, team := range teams {
		org.TeamsByID[team.ID] = team.Name
		org.TeamsByName[strings.ToLower(strings.TrimSpace(team.Name))] = team.ID
	}

	// 3. Mapeia quais agentes pertencem a cada departamento em paralelo limitado,
	// eliminando a sequência serial de N+1 requisições (uma por time).
	membersByTeam := make([][]Agent, len(teams))
	runBoundedWorkers(teamMembersConcurrency, len(teams), func(idx int) {
		team := teams[idx]
		membersURL := fmt.Sprintf("%s/api/v1/accounts/%d/teams/%d/team_members", c.baseURL, c.accountID, team.ID)
		var members []Agent
		if err := c.getJSONContext(ctx, membersURL, &members); err != nil {
			log.Printf("[AVISO CHATWOOT] Não foi possível listar membros do time %q (ID %d): %v", team.Name, team.ID, err)
			return
		}
		membersByTeam[idx] = members
	})

	// Montagem sequencial garante ordem determinística dos departamentos por agente.
	for idx, team := range teams {
		for _, m := range membersByTeam[idx] {
			org.AgentDepartments[m.ID] = append(org.AgentDepartments[m.ID], team.Name)
		}
	}

	return org, nil
}

// conversationPageURL monta a URL de listagem global de conversas (status=all).
func (c *Client) conversationPageURL(page int) string {
	// status=all e sem filtro assignee_type=me para capturar toda a operação da empresa
	url := fmt.Sprintf("%s/api/v1/accounts/%d/conversations?status=all&page=%d&sort_by=last_activity_at_desc",
		c.baseURL, c.accountID, page)
	if c.teamID > 0 {
		url = fmt.Sprintf("%s&team_id=%d", url, c.teamID)
	}
	return url
}

// fetchConversationPage baixa uma página da listagem global respeitando o contexto.
func (c *Client) fetchConversationPage(ctx context.Context, page int) ([]Conversation, error) {
	var listResp listResponse
	if err := c.getJSONContext(ctx, c.conversationPageURL(page), &listResp); err != nil {
		return nil, err
	}
	return listResp.Data.Payload, nil
}

// FetchConversations busca conversas de TODOS os status (abertos, pendentes, resolvidos) e TODOS os atendentes
// cuja última atividade tenha ocorrido dentro da janela especificada.
func (c *Client) FetchConversations(window config.ExecutionWindow) ([]Conversation, error) {
	return c.FetchConversationsContext(context.Background(), window)
}

// ConversationStopReason identifica o critério que encerrou a paginação global de
// conversas. É usado apenas em log de diagnóstico na etapa 3.
type ConversationStopReason string

const (
	// ConversationStopNone indica que a paginação ainda não avaliou nenhuma parada.
	ConversationStopNone ConversationStopReason = ""
	// ConversationStopPageEmpty indica parada por página sem itens.
	ConversationStopPageEmpty ConversationStopReason = "pagina_vazia"
	// ConversationStopPageIncomplete indica parada por página com menos itens que o tamanho real.
	ConversationStopPageIncomplete ConversationStopReason = "pagina_incompleta"
	// ConversationStopPageRepeated indica parada por página cheia sem nenhum ID novo: a API
	// repetiu conteúdo já avaliado (ex.: ignora o parâmetro page ou o ordenamento por
	// last_activity_at_desc empata e devolve as mesmas conversas). Sem esse critério a
	// paginação seguiria gastando requisições sem ganho, já que não há teto artificial de
	// páginas — o volume é controlado pela janela e pelos critérios naturais de parada.
	ConversationStopPageRepeated ConversationStopReason = "pagina_repetida_sem_novos_ids"
	// ConversationStopBeforeWindow indica parada por atividade anterior ao início da janela.
	ConversationStopBeforeWindow ConversationStopReason = "atividade_anterior_a_janela"
	// ConversationStopContextCancelled indica que o contexto foi cancelado durante a paginação.
	ConversationStopContextCancelled ConversationStopReason = "contexto_cancelado"
	// ConversationStopRequestError indica falha de requisição numa página avaliada.
	ConversationStopRequestError ConversationStopReason = "erro_de_requisicao"
)

// ConversationListStats consolida o custo e os critérios de parada da paginação da
// listagem global de conversas (etapa 3). Os campos de parada são diagnóstico: o
// resultado da listagem continua idêntico ao da paginação ordenada por atividade.
type ConversationListStats struct {
	// PagesFetched é quantas requisições de página foram disparadas (inclui lookahead).
	PagesFetched int
	// PagesEvaluated é quantas páginas foram efetivamente processadas antes da parada.
	PagesEvaluated int
	// PagesDiscarded é quantas páginas especulativas foram buscadas e descartadas após a parada.
	PagesDiscarded int
	// StopReason é o critério que encerrou a paginação (ver constantes ConversationStop*).
	StopReason ConversationStopReason
	// StopPage é a última página efetivamente avaliada antes da parada.
	StopPage int
	// LastPageItems é o tamanho da última página avaliada (diagnóstico de page size).
	LastPageItems int
	// OldestActivity é a atividade mais antiga vista na última página avaliada.
	OldestActivity time.Time
	// RequestDuration é a soma das durações individuais das requisições de página.
	RequestDuration time.Duration
	// Duration é o tempo total (wall-clock) da paginação.
	Duration time.Duration
	// SlowestPage e SlowestPageDuration identificam a página mais lenta do lote.
	SlowestPage         int
	SlowestPageDuration time.Duration
}

// FetchConversationsContext é a versão cancelável de FetchConversations.
//
// A primeira página é sempre buscada isolada; quando ela vem cheia e sem atividade
// anterior à janela, as páginas seguintes são buscadas em lotes paralelos limitados
// (conversationPageLookahead) para reduzir a latência da paginação. Os resultados são
// processados sempre na ordem original das páginas: a parada antecipada por página
// incompleta ou atividade mais antiga que a janela continua valendo, e páginas
// especulativas além do ponto de parada são descartadas (sem propagar erro).
func (c *Client) FetchConversationsContext(ctx context.Context, window config.ExecutionWindow) ([]Conversation, error) {
	conversations, _, err := c.FetchConversationsContextWithStats(ctx, window)
	return conversations, err
}

// FetchConversationsContextWithStats é a versão de FetchConversationsContext que também
// devolve o breakdown de tempo da paginação (páginas buscadas, soma das requisições e
// página mais lenta) e o critério de parada (stats.StopReason). Resultado, ordem e parada
// antecipada são idênticos aos da versão sem estatísticas.
//
// Critérios de parada, avaliados em ordem por página: página vazia, atividade anterior ao
// início da janela (a listagem é pedida com sort_by=last_activity_at_desc), página cheia
// sem nenhum ID novo (conteúdo repetido pela API) e página incompleta. Não há teto
// artificial de páginas: a paginação é controlada pela janela de execução e pelos
// critérios naturais de parada acima; enquanto o Chatwoot devolver páginas cheias com
// atividade dentro da janela, a varredura continua.
//
// Semântica da janela: uma conversa é capturada apenas quando sua atividade
// (last_activity_at, com fallback updated_at/created_at) cai em [window.Start, window.End].
// A atividade posterior a window.End é ignorada (ex.: conversa reaberta depois do período
// auditado) sem interromper a varredura, que só para ao alcançar atividade anterior a
// window.Start.
func (c *Client) FetchConversationsContextWithStats(ctx context.Context, window config.ExecutionWindow) ([]Conversation, ConversationListStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	startedAt := time.Now()
	stats := ConversationListStats{}
	finish := func(convs []Conversation, err error) ([]Conversation, ConversationListStats, error) {
		stats.Duration = time.Since(startedAt)
		discarded := stats.PagesFetched - stats.PagesEvaluated
		if discarded < 0 {
			discarded = 0
		}
		stats.PagesDiscarded = discarded
		return convs, stats, err
	}

	var validConversations []Conversation
	seen := make(map[int]bool)
	const pageSize = 20
	// effectivePageSize acompanha o tamanho real da página devolvida pelo Chatwoot: se a
	// API devolver mais que pageSize itens, a página final (parcial) passa a ser detectada
	// por esse tamanho real, em vez de seguir paginando sem nunca ver página incompleta.
	effectivePageSize := pageSize

	page := 1
	for {
		if err := ctx.Err(); err != nil {
			stats.StopReason = ConversationStopContextCancelled
			stats.StopPage = page
			return finish(nil, fmt.Errorf("falha ao consultar página %d de conversas: %w", page, err))
		}

		batchSize := c.effectivePageLookahead()
		if page == 1 || batchSize < 1 {
			// Só compensa especular páginas depois de confirmar que a página 1 veio cheia.
			batchSize = 1
		}
		batchEnd := page + batchSize - 1

		type pageResult struct {
			page     int
			payload  []Conversation
			err      error
			duration time.Duration
		}
		results := make([]pageResult, batchEnd-page+1)
		if len(results) == 1 {
			pageStarted := time.Now()
			payload, err := c.fetchConversationPage(ctx, page)
			results[0] = pageResult{page: page, payload: payload, err: err, duration: time.Since(pageStarted)}
		} else {
			runBoundedWorkers(len(results), len(results), func(i int) {
				p := page + i
				pageStarted := time.Now()
				payload, err := c.fetchConversationPage(ctx, p)
				results[i] = pageResult{page: p, payload: payload, err: err, duration: time.Since(pageStarted)}
			})
		}

		// O custo de todas as páginas do lote entra nas estatísticas, inclusive o
		// lookahead que pode ser descartado caso a parada antecipada dispare neste lote.
		for _, res := range results {
			stats.PagesFetched++
			stats.RequestDuration += res.duration
			if res.duration > stats.SlowestPageDuration {
				stats.SlowestPageDuration = res.duration
				stats.SlowestPage = res.page
			}
		}

		stop := false
		for _, res := range results {
			// Páginas especulativas além de uma parada já identificada não são avaliadas.
			stats.PagesEvaluated++
			stats.StopPage = res.page
			if res.err != nil {
				stats.StopReason = ConversationStopRequestError
				return finish(nil, fmt.Errorf("falha ao consultar página %d de conversas: %w", res.page, res.err))
			}

			payload := res.payload
			stats.LastPageItems = len(payload)
			if len(payload) > effectivePageSize {
				effectivePageSize = len(payload)
			}
			if len(payload) == 0 {
				stats.StopReason = ConversationStopPageEmpty
				stop = true
				break
			}

			reachedOlderThanWindow := false
			oldestActivity := time.Time{}
			newIDs := 0

			for _, conv := range payload {
				activityUnix := conv.LastActivityAt
				if activityUnix == 0 {
					activityUnix = int64(conv.UpdatedAt)
				}
				if activityUnix == 0 {
					activityUnix = conv.CreatedAt
				}

				activityTime := time.Unix(activityUnix, 0).In(config.BrLocation)
				if oldestActivity.IsZero() || activityTime.Before(oldestActivity) {
					oldestActivity = activityTime
				}

				if seen[conv.ID] {
					continue
				}
				seen[conv.ID] = true
				newIDs++

				// Como a listagem vem ordenada por last_activity_at_desc, se a atividade for anterior ao início da janela,
				// todas as páginas seguintes também serão mais antigas.
				if activityTime.Before(window.Start) {
					reachedOlderThanWindow = true
					continue
				}

				// Teto da janela: a atividade (last_activity_at, com fallback updated_at/created_at)
				// precisa cair em [Start, End]. Conversas com atividade posterior a End (ex.: reabertas
				// depois do período auditado) ainda não pertencem à varredura e são ignoradas; a
				// paginação continua descendo (ordem decrescente) até alcançar o piso Start.
				if activityTime.After(window.End) {
					continue
				}

				validConversations = append(validConversations, conv)
			}
			if !oldestActivity.IsZero() {
				stats.OldestActivity = oldestActivity
			}

			if reachedOlderThanWindow {
				stats.StopReason = ConversationStopBeforeWindow
				stop = true
				break
			}
			if len(payload) >= effectivePageSize && newIDs == 0 {
				// Página cheia sem nenhum ID novo: o Chatwoot repetiu conteúdo já avaliado
				// (parâmetro page ignorado ou ordenamento por last_activity_at_desc instável
				// em empates). Sem esse critério a paginação seguiria sem fim, gastando
				// requisições sem ganho, pois não há teto artificial de páginas.
				stats.StopReason = ConversationStopPageRepeated
				stop = true
				break
			}
			if len(payload) < effectivePageSize {
				stats.StopReason = ConversationStopPageIncomplete
				stop = true
				break
			}
		}
		if stop {
			break
		}
		page = batchEnd + 1
	}

	return finish(validConversations, nil)
}

// FetchMessages carrega todo o histórico de mensagens (incluindo eventos de sistema) em ordem cronológica.
func (c *Client) FetchMessages(conversationID int) ([]Message, error) {
	return c.FetchMessagesContext(context.Background(), conversationID)
}

// FetchMessagesContext é a versão cancelável de FetchMessages.
func (c *Client) FetchMessagesContext(ctx context.Context, conversationID int) ([]Message, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	var allMessages []Message
	beforeID := 0

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		url := fmt.Sprintf("%s/api/v1/accounts/%d/conversations/%d/messages",
			c.baseURL, c.accountID, conversationID)

		if beforeID > 0 {
			url = fmt.Sprintf("%s?before=%d", url, beforeID)
		}

		var msgResp messagesResponse
		if err := c.getJSONContext(ctx, url, &msgResp); err != nil {
			return nil, err
		}

		if len(msgResp.Payload) == 0 {
			break
		}

		allMessages = append(msgResp.Payload, allMessages...)

		firstID := msgResp.Payload[0].ID
		if beforeID == firstID {
			break
		}
		beforeID = firstID

		if len(msgResp.Payload) < 20 {
			break
		}
	}

	sort.Slice(allMessages, func(i, j int) bool {
		if allMessages[i].CreatedAt == allMessages[j].CreatedAt {
			return allMessages[i].ID < allMessages[j].ID
		}
		return allMessages[i].CreatedAt < allMessages[j].CreatedAt
	})

	return allMessages, nil
}

// ContactIDOf resolve o identificador do contato (contact_id) de uma conversa do Chatwoot.
func ContactIDOf(conv Conversation) int {
	if conv.ContactID > 0 {
		return conv.ContactID
	}
	if conv.Meta.Sender.ID > 0 {
		return conv.Meta.Sender.ID
	}
	if conv.Meta.Contact.ID > 0 {
		return conv.Meta.Contact.ID
	}
	return 0
}

// conversationActivityUnix devolve a referência temporal de atividade de uma conversa.
func conversationActivityUnix(conv Conversation) int64 {
	if conv.LastActivityAt > 0 {
		return conv.LastActivityAt
	}
	if conv.UpdatedAt > 0 {
		return int64(conv.UpdatedAt)
	}
	return conv.CreatedAt
}

// parseConversationList aceita os dois formatos de envelope usados pela API do Chatwoot
// ({"data":{"payload":[...]}} e {"payload":[...]}) para listagens de conversas.
func parseConversationList(raw json.RawMessage) []Conversation {
	if len(raw) == 0 {
		return nil
	}

	var wrapped listResponse
	if err := json.Unmarshal(raw, &wrapped); err == nil && len(wrapped.Data.Payload) > 0 {
		return wrapped.Data.Payload
	}

	var flat struct {
		Payload []Conversation `json:"payload"`
	}
	if err := json.Unmarshal(raw, &flat); err == nil && len(flat.Payload) > 0 {
		return flat.Payload
	}

	return nil
}

// FetchContactAttributes busca os atributos cadastrais do contato (additional + custom attributes)
// para que o CNPJ possa ser recuperado do cadastro quando a conversa atual não o informa.
func (c *Client) FetchContactAttributes(contactID int) (*ContactAttributes, error) {
	return c.FetchContactAttributesContext(context.Background(), contactID)
}

// FetchContactAttributesContext é a versão cancelável de FetchContactAttributes.
func (c *Client) FetchContactAttributesContext(ctx context.Context, contactID int) (*ContactAttributes, error) {
	if contactID <= 0 {
		return nil, fmt.Errorf("contact_id inválido para busca de atributos: %d", contactID)
	}

	url := fmt.Sprintf("%s/api/v1/accounts/%d/contacts/%d", c.baseURL, c.accountID, contactID)

	var raw json.RawMessage
	if err := c.getJSONContext(ctx, url, &raw); err != nil {
		return nil, err
	}

	// Algumas versões respondem {"payload": {...}} e outras o objeto do contato na raiz.
	var envelope struct {
		Payload json.RawMessage `json:"payload"`
	}
	_ = json.Unmarshal(raw, &envelope)

	body := raw
	if len(envelope.Payload) > 0 {
		body = envelope.Payload
	}

	var attrs ContactAttributes
	if err := json.Unmarshal(body, &attrs); err != nil {
		return nil, fmt.Errorf("falha ao decodificar atributos do contato %d: %w", contactID, err)
	}

	return &attrs, nil
}

// FetchContactConversations lista as conversas anteriores de um mesmo contato (todos os status),
// da mais recente para a mais antiga, para servir de base ao fallback histórico de CNPJ.
func (c *Client) FetchContactConversations(contactID, maxConversations int) ([]Conversation, error) {
	return c.FetchContactConversationsContext(context.Background(), contactID, maxConversations)
}

// FetchContactConversationsContext é a versão cancelável de FetchContactConversations.
func (c *Client) FetchContactConversationsContext(ctx context.Context, contactID, maxConversations int) ([]Conversation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if contactID <= 0 {
		return nil, fmt.Errorf("contact_id inválido para busca de conversas: %d", contactID)
	}
	if maxConversations <= 0 {
		maxConversations = defaultHistoryConversations
	}
	if maxConversations > maxHistoryConversations {
		maxConversations = maxHistoryConversations
	}

	conversations := make([]Conversation, 0, maxConversations)
	seen := make(map[int]bool, maxConversations)
	var lastErr error
	effectivePageSize := contactConversationsPageSize

	for page := 1; page <= maxContactConversationPages && len(conversations) < maxConversations; page++ {
		if err := ctx.Err(); err != nil {
			lastErr = err
			break
		}

		url := fmt.Sprintf("%s/api/v1/accounts/%d/contacts/%d/conversations?page=%d",
			c.baseURL, c.accountID, contactID, page)

		var raw json.RawMessage
		if err := c.getJSONContext(ctx, url, &raw); err != nil {
			lastErr = err
			break
		}

		payload := parseConversationList(raw)
		if len(payload) == 0 {
			break
		}
		effectivePageSize = advanceContactPageSize(effectivePageSize, len(payload))

		for _, conv := range payload {
			if seen[conv.ID] {
				continue
			}
			seen[conv.ID] = true
			conversations = append(conversations, conv)
			if len(conversations) >= maxConversations {
				break
			}
		}

		if len(payload) < effectivePageSize {
			break
		}
	}

	if len(conversations) == 0 && lastErr != nil {
		return nil, lastErr
	}

	return conversations, nil
}

// advanceContactPageSize calibra o tamanho de página esperado da listagem por contato com o
// tamanho real devolvido pelo Chatwoot (mesma ideia do effectivePageSize da listagem global).
// Numa API que devolve 25 itens por página, parar apenas em "< 20" faria a varredura pedir
// uma página extra inútil quando a última página viesse com 20..24 itens. Usando o maior
// tamanho já visto como referência, a página final é detectada corretamente e a paginação
// para na hora — menos requisições no fallback histórico de CNPJ.
func advanceContactPageSize(effective, returned int) int {
	if returned > effective {
		return returned
	}
	return effective
}

// scanConversationsByContact é o fallback para instalações do Chatwoot que não expõem a listagem
// de conversas por contato: percorre a listagem global (status=all) por um número limitado de
// páginas e filtra apenas as conversas do contact_id informado.
func (c *Client) scanConversationsByContact(ctx context.Context, contactID, maxConversations int) []Conversation {
	if contactID <= 0 || maxConversations <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	conversations := make([]Conversation, 0, maxConversations)
	seen := make(map[int]bool, maxConversations)
	effectivePageSize := contactConversationsPageSize

	for page := 1; page <= maxContactConversationPages && len(conversations) < maxConversations; page++ {
		if ctx.Err() != nil {
			break
		}

		url := fmt.Sprintf("%s/api/v1/accounts/%d/conversations?status=all&page=%d&sort_by=last_activity_at_desc",
			c.baseURL, c.accountID, page)

		var listResp listResponse
		if err := c.getJSONContext(ctx, url, &listResp); err != nil {
			log.Printf("[AVISO CHATWOOT] Fallback de histórico do contato %d interrompido na página %d: %v", contactID, page, err)
			break
		}

		payload := listResp.Data.Payload
		if len(payload) == 0 {
			break
		}
		effectivePageSize = advanceContactPageSize(effectivePageSize, len(payload))

		for _, conv := range payload {
			if seen[conv.ID] || ContactIDOf(conv) != contactID {
				continue
			}
			seen[conv.ID] = true
			conversations = append(conversations, conv)
			if len(conversations) >= maxConversations {
				break
			}
		}

		if len(payload) < effectivePageSize {
			break
		}
	}

	return conversations
}

// FetchContactHistory monta o histórico de um contato para o fallback de CNPJ: atributos
// cadastrais + conversas anteriores (excluindo a conversa atual) + mensagens dessas conversas,
// sempre das mais recentes para as mais antigas. Falhas parciais não abortam a varredura;
// elas são acumuladas em ContactHistory.Warnings para diagnóstico.
func (c *Client) FetchContactHistory(contactID, excludeConversationID, maxConversations int) (*ContactHistory, error) {
	return c.FetchContactHistoryContext(context.Background(), contactID, excludeConversationID, maxConversations)
}

// FetchContactHistoryContext é a versão cancelável de FetchContactHistory. Atributos do
// contato e listagem de conversas são independentes e buscados em paralelo; as mensagens
// seguem em lotes paralelos limitados com ordem determinística.
func (c *Client) FetchContactHistoryContext(ctx context.Context, contactID, excludeConversationID, maxConversations int) (*ContactHistory, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	history := &ContactHistory{
		ContactID:             contactID,
		SkippedConversationID: excludeConversationID,
	}

	if contactID <= 0 {
		return history, fmt.Errorf("contact_id inválido para busca de histórico: %d", contactID)
	}
	if maxConversations <= 0 {
		maxConversations = defaultHistoryConversations
	}
	if maxConversations > maxHistoryConversations {
		maxConversations = maxHistoryConversations
	}

	var (
		attrs         *ContactAttributes
		attrsErr      error
		conversations []Conversation
		convErr       error
		wg            sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		attrs, attrsErr = c.FetchContactAttributesContext(ctx, contactID)
	}()
	go func() {
		defer wg.Done()
		conversations, convErr = c.FetchContactConversationsContext(ctx, contactID, maxConversations)
	}()
	wg.Wait()

	if attrsErr != nil {
		history.Warnings = append(history.Warnings,
			fmt.Sprintf("atributos do contato %d indisponíveis: %v", contactID, attrsErr))
	} else {
		history.Attributes = attrs
	}

	if convErr != nil {
		history.Warnings = append(history.Warnings,
			fmt.Sprintf("conversas do contato %d indisponíveis: %v", contactID, convErr))

		if fallback := c.scanConversationsByContact(ctx, contactID, maxConversations); len(fallback) > 0 {
			conversations = fallback
		}
	}

	filtered := make([]Conversation, 0, len(conversations))
	for _, conv := range conversations {
		if excludeConversationID > 0 && conv.ID == excludeConversationID {
			continue
		}
		filtered = append(filtered, conv)
	}

	sort.SliceStable(filtered, func(i, j int) bool {
		return conversationActivityUnix(filtered[i]) > conversationActivityUnix(filtered[j])
	})
	history.Conversations = filtered

	// Busca as mensagens em lotes paralelos limitados: reduz o custo N+1 sem perder
	// o corte antecipado quando maxHistoryMessages já foi atingido.
	type conversationFetch struct {
		messages []Message
		err      error
	}

	for start := 0; start < len(filtered); start += historyFetchConcurrency {
		if len(history.Messages) >= maxHistoryMessages || ctx.Err() != nil {
			break
		}

		end := start + historyFetchConcurrency
		if end > len(filtered) {
			end = len(filtered)
		}
		batch := filtered[start:end]
		results := make([]conversationFetch, len(batch))

		runBoundedWorkers(len(batch), len(batch), func(i int) {
			messages, err := c.FetchMessagesContext(ctx, batch[i].ID)
			results[i] = conversationFetch{messages: messages, err: err}
		})

		for i, conv := range batch {
			if len(history.Messages) >= maxHistoryMessages {
				break
			}

			history.ScannedConversations++

			if results[i].err != nil {
				history.Warnings = append(history.Warnings,
					fmt.Sprintf("mensagens da conversa %d indisponíveis: %v", conv.ID, results[i].err))
				continue
			}

			// Mantém a ordem "mais recentes primeiro" para priorizar dados cadastrais atualizados.
			for j := len(results[i].messages) - 1; j >= 0; j-- {
				msg := results[i].messages[j]
				if strings.TrimSpace(msg.Content) == "" {
					continue
				}
				history.Messages = append(history.Messages, ContactHistoryMessage{
					ConversationID:        conv.ID,
					ConversationStatus:    conv.Status,
					ConversationCreatedAt: conv.CreatedAt,
					Message:               msg,
				})
				if len(history.Messages) >= maxHistoryMessages {
					break
				}
			}
		}
	}

	return history, nil
}

// FindInContactHistory percorre os atributos cadastrais e as mensagens de conversas anteriores do
// contato e devolve o primeiro valor aceito por extract (normalmente o extrator/validador de CNPJ).
//
// O documento vazio indica que o histórico foi esgotado sem um CNPJ válido — somente nesse caso o
// chamador deve descartar a conversa por falta de CNPJ. extract pode ser nil, situação em que
// apenas o histórico é retornado para inspeção.
func (c *Client) FindInContactHistory(contactID, excludeConversationID, maxConversations int, extract func(string) (string, bool)) (*ContactHistory, string, error) {
	return c.FindInContactHistoryContext(context.Background(), contactID, excludeConversationID, maxConversations, extract)
}

// FindInContactHistoryContext é a versão cancelável de FindInContactHistory.
func (c *Client) FindInContactHistoryContext(ctx context.Context, contactID, excludeConversationID, maxConversations int, extract func(string) (string, bool)) (*ContactHistory, string, error) {
	history, err := c.FetchContactHistoryContext(ctx, contactID, excludeConversationID, maxConversations)
	if err != nil {
		return history, "", err
	}
	if extract == nil {
		return history, "", nil
	}

	for _, text := range history.TextSources() {
		value, ok := extract(text)
		value = strings.TrimSpace(value)
		if ok && value != "" {
			return history, value, nil
		}
	}

	return history, "", nil
}

// Limites de retry aplicados aos GETs (idempotentes) do Chatwoot. São variáveis para
// permitir testes rápidos; em produção usam 3 tentativas com backoff de 250ms/500ms.
var (
	getRetryAttempts  = 3
	getRetryBaseDelay = 250 * time.Millisecond
)

// httpStatusError preserva status, URL e corpo de uma resposta HTTP de erro.
type httpStatusError struct {
	StatusCode int
	URL        string
	Body       string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("HTTP %d em %s: %s", e.StatusCode, e.URL, e.Body)
}

// permanentGetError marca falhas que não devem ser repetidas (ex.: URL inválida).
type permanentGetError struct {
	err error
}

func (e *permanentGetError) Error() string { return e.err.Error() }

func (e *permanentGetError) Unwrap() error { return e.err }

// retryableGetStatus indica status transitórios que merecem nova tentativa no GET.
func retryableGetStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// isRetryableGetError separa falhas transitórias (rede/5xx/corpo truncado) de erros
// definitivos (4xx, JSON inválido, URL inválida, contexto cancelado).
func isRetryableGetError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var permanent *permanentGetError
	if errors.As(err, &permanent) {
		return false
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		return retryableGetStatus(statusErr.StatusCode)
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
		return false
	}
	// Falhas de rede/timeout e leituras truncadas são transitórias.
	return true
}

// getJSON executa um GET idempotente com retry/backoff limitado em falhas transitórias.
func (c *Client) getJSON(url string, target interface{}) error {
	return c.getJSONContext(context.Background(), url, target)
}

// getJSONContext é a versão cancelável de getJSON: o contexto é propagado à requisição
// HTTP, ao backoff entre tentativas e à espera pelo limite de concorrência do client.
func (c *Client) getJSONContext(ctx context.Context, url string, target interface{}) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var lastErr error
	for attempt := 1; attempt <= getRetryAttempts; attempt++ {
		err := c.doGetJSONContext(ctx, url, target)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isRetryableGetError(err) || attempt == getRetryAttempts {
			break
		}

		delay := getRetryBaseDelay * time.Duration(1<<(attempt-1))
		log.Printf("[AVISO CHATWOOT] GET %s falhou (tentativa %d/%d), repetindo em %v: %v",
			url, attempt, getRetryAttempts, delay, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	return lastErr
}

// doGetJSON faz uma única tentativa de GET e só decodifica o corpo quando a resposta é 2xx,
// evitando deixar o target parcialmente preenchido em respostas de erro.
func (c *Client) doGetJSON(url string, target interface{}) error {
	return c.doGetJSONContext(context.Background(), url, target)
}

// doGetJSONContext é a versão cancelável de doGetJSON. Quando o client possui requestGate,
// cada requisição reserva uma vaga antes de sair, limitando a concorrência total ao Chatwoot.
func (c *Client) doGetJSONContext(ctx context.Context, url string, target interface{}) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.requestGate != nil {
		select {
		case c.requestGate <- struct{}{}:
			defer func() { <-c.requestGate }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return &permanentGetError{err: err}
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode >= 400 {
		return &httpStatusError{StatusCode: resp.StatusCode, URL: url, Body: strings.TrimSpace(string(body))}
	}
	if readErr != nil {
		return fmt.Errorf("falha ao ler resposta de %s: %w", url, readErr)
	}
	if err := json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("resposta JSON inválida de %s: %w", url, err)
	}
	return nil
}

// runBoundedWorkers executa fn(0..count-1) com no máximo maxConcurrent goroutines ativas,
// aguardando todas terminarem antes de retornar. Os índices são distribuídos em ordem
// crescente; cada worker escreve apenas no seu índice, preservando a ordem determinística
// dos resultados quando o chamador os coleta por índice.
func runBoundedWorkers(maxConcurrent, count int, fn func(index int)) {
	if count <= 0 {
		return
	}
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}
	if maxConcurrent > count {
		maxConcurrent = count
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	wg.Add(maxConcurrent)
	for w := 0; w < maxConcurrent; w++ {
		go func() {
			defer wg.Done()
			for idx := range jobs {
				fn(idx)
			}
		}()
	}
	for idx := 0; idx < count; idx++ {
		jobs <- idx
	}
	close(jobs)
	wg.Wait()
}
