package erp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"autochamados/internal/auth"
	"autochamados/internal/config"
	"autochamados/internal/storage"
)

const (
	// paginatedPageSize é o tamanho de página exigido pelo endpoint paginado
	// /api/atendimentos/pagina (tamanhoPagina).
	paginatedPageSize = 50
	// defaultPageSize é o tamanho de página usado pelo endpoint legado /api/atendimentos.
	defaultPageSize = 100

	dateLayout = "2006-01-02"

	maxSafetyPages      = 250
	maxResponseBodySize = 64 << 20 // 64 MB

	// maxNetworkAttempts limita as repetições de uma mesma requisição idempotente
	// quando ocorre erro de rede transitório (timeout, conexão resetada/recusada).
	maxNetworkAttempts = 3
	// networkRetryBaseDelay é o atraso base do backoff linear entre tentativas.
	networkRetryBaseDelay = 300 * time.Millisecond
)

// Client encapsula todas as chamadas autenticadas às APIs do ERP interno.
type Client struct {
	authManager *auth.Manager
	httpClient  *http.Client
	baseURL     string
}

// TicketPayload representa o contrato JSON para criação e atualização de chamados no ERP.
type TicketPayload struct {
	CodigoCliente      string              `json:"codigoCliente"`
	ClienteSemCadastro bool                `json:"clienteSemCadastro"`
	CNPJ               *string             `json:"cnpj"`
	NomePessoaAtendida *string             `json:"nomePessoaAtendida"`
	DataAtendimento    string              `json:"dataAtendimento"`
	DataChamado        string              `json:"dataChamado"`
	HoraChamado        string              `json:"horaChamado"`
	DataInicioEfetivo  string              `json:"dataInicioEfetivo"`
	HoraInicioEfetivo  string              `json:"horaInicioEfetivo"`
	DataFinalizacao    *string             `json:"dataFinalizacao"`
	HoraFinalizacao    *string             `json:"horaFinalizacao"`
	Motivos            []string            `json:"motivos"`
	Assuntos           map[string][]string `json:"assuntos"`
	Descricao          string              `json:"descricao"`
	LinkWhatsapp       *string             `json:"linkWhatsapp"`
	Status             string              `json:"status"`
	LojaEhRede         bool                `json:"lojaEhRede"`
	Rede               *string             `json:"rede"`
	SLATimeline        []SLATimelineEntry  `json:"slaTimeline"`
	// AtendenteResponsavel é o ID numérico do responsável no Kanban (resolvido via
	// GET /api/responsaveis). Nil serializa null e o ERP decide o padrão.
	AtendenteResponsavel *int `json:"atendenteResponsavel"`
	// Motivo é apenas uma dica interna para alinhar motivos/assuntos; não é
	// serializado (o schema do ERP não possui o campo singular "motivo").
	Motivo string `json:"-"`
}

// SyncResult resume a varredura e limpeza de chamados no ERP dentro de uma janela.
type SyncResult struct {
	PagesScanned   int
	Scanned        int
	Indexed        int
	Deleted        int
	DeletionErrors int
	// Protected conta atendimentos sem linkWhatsapp que foram preservados por não
	// haver evidência de que tenham sido criados por este fluxo de sincronização
	// (podem ser atendimentos manuais lançados diretamente no ERP).
	Protected int
	// OutsideWindow conta atendimentos (com ou sem linkWhatsapp) cuja dataChamado caiu
	// fora da janela solicitada — mais recentes que endDate ou anteriores a startDate,
	// inclusive com data ausente/inválida. Nunca são indexados nem excluídos.
	OutsideWindow int
}

// Assunto representa um assunto vinculado a um motivo no ERP.
type Assunto struct {
	ID        int    `json:"id"`
	Descricao string `json:"descricao"`
}

// Motivo representa um motivo oficial de atendimento no ERP.
type Motivo struct {
	ID        int       `json:"id"`
	Descricao string    `json:"descricao"`
	Assuntos  []Assunto `json:"assuntos"`
}

type apiError struct {
	Method     string
	URL        string
	StatusCode int
	Body       string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("ERP respondeu HTTP %d em %s %s: %s", e.StatusCode, e.Method, e.URL, e.Body)
}

func (e *apiError) isNotFound() bool {
	return e.StatusCode == http.StatusNotFound
}

// isRouteUnavailable indica que o endpoint consultado não existe/ não aceita o método,
// cenário no qual a listagem deve cair para o endpoint legado /api/atendimentos.
func (e *apiError) isRouteUnavailable() bool {
	return e.StatusCode == http.StatusNotFound || e.StatusCode == http.StatusMethodNotAllowed
}

type clienteItem struct {
	CodigoCli string `json:"codigoCli"`
	CodigoAlt string `json:"codigoCliente"`
	Codigo    string `json:"codigo"`
	ID        int    `json:"id"`
	Razao     string `json:"razaoSocial"`
	Nome      string `json:"nomeCli"`
	CNPJ      string `json:"cnpj"`
	CPFCNPJ   string `json:"cpfCnpj"`
}

type clientePayload struct {
	CNPJ    string `json:"cnpj"`
	NomeCli string `json:"nomeCli,omitempty"`
}

// atendimentoPage cobre os diferentes envelopes de paginação usados pelo ERP
// (items/results/data + totalPaginas/totalPages/lastPage/hasMore).
// O contrato oficial de /api/atendimentos/pagina devolve items + totalPaginas; "data" é
// mantido como RawMessage porque ora vem como lista, ora como objeto paginado.
type atendimentoPage struct {
	Data         json.RawMessage   `json:"data"`
	Items        []atendimentoItem `json:"items"`
	Results      []atendimentoItem `json:"results"`
	Page         int               `json:"page"`
	Pagina       int               `json:"pagina"`
	TotalPages   int               `json:"totalPages"`
	TotalPaginas int               `json:"totalPaginas"`
	LastPage     int               `json:"lastPage"`
	HasMore      *bool             `json:"hasMore"`
}

// effectiveTotalPages resolve o total de páginas entre os nomes de campo do ERP.
func (p atendimentoPage) effectiveTotalPages() int {
	if p.TotalPages > 0 {
		return p.TotalPages
	}
	if p.TotalPaginas > 0 {
		return p.TotalPaginas
	}
	return p.LastPage
}

type atendimentoItem struct {
	ID                 int             `json:"id"`
	CodigoCliente      string          `json:"codigoCliente"`
	CNPJ               *string         `json:"cnpj"`
	NomePessoaAtendida string          `json:"nomePessoaAtendida"`
	Motivo             string          `json:"motivo"`
	Motivos            []string        `json:"motivos"`
	Assuntos           json.RawMessage `json:"assuntos"`
	Descricao          string          `json:"descricao"`
	LinkWhatsapp       *string         `json:"linkWhatsapp"`
	Status             string          `json:"status"`
	Rede               *string         `json:"rede"`
	// DataChamado (YYYY-MM-DD, eventualmente com hora) é usado para interromper a
	// paginação assim que a listagem decrescente passa da janela solicitada.
	DataChamado string `json:"dataChamado"`
}

type redeItem struct {
	Descricao string `json:"descricao"`
	Nome      string `json:"nome"`
}

// NewClient cria um cliente para o ERP reutilizando o gerenciador de sessão.
func NewClient(authManager *auth.Manager, cfg *config.Config) *Client {
	return &Client{
		authManager: authManager,
		httpClient:  authManager.ERPClient,
		baseURL:     strings.TrimRight(cfg.InternalBaseURL, "/"),
	}
}

// FetchMotivos carrega o catálogo oficial de motivos e assuntos do ERP.
func (c *Client) FetchMotivos() ([]Motivo, error) {
	endpoint := fmt.Sprintf("%s/api/atendimentos/motivos", c.baseURL)
	var motivos []Motivo
	if err := c.getJSON(endpoint, &motivos); err != nil {
		return nil, fmt.Errorf("falha ao carregar motivos do ERP: %w", err)
	}
	return motivos, nil
}

// FetchRedes carrega a lista oficial de redes cadastradas no ERP.
func (c *Client) FetchRedes() ([]string, error) {
	endpoint := fmt.Sprintf("%s/api/atendimentos/redes", c.baseURL)
	body, err := c.doRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("falha ao carregar redes do ERP: %w", err)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}

	var plain []string
	if err := json.Unmarshal(body, &plain); err == nil {
		return cleanStrings(plain), nil
	}

	var objects []redeItem
	if err := json.Unmarshal(body, &objects); err == nil {
		names := make([]string, 0, len(objects))
		for _, item := range objects {
			if strings.TrimSpace(item.Descricao) != "" {
				names = append(names, item.Descricao)
			} else if strings.TrimSpace(item.Nome) != "" {
				names = append(names, item.Nome)
			}
		}
		return cleanStrings(names), nil
	}

	return nil, nil
}

// LookupClientByCNPJ apenas consulta se o cliente já existe no ERP (sem efetuar POST).
func (c *Client) LookupClientByCNPJ(cnpj string) (string, bool, error) {
	cleanCNPJ := onlyDigits(cnpj)
	if len(cleanCNPJ) != 14 {
		return "", false, fmt.Errorf("CNPJ inválido (%q): são necessários 14 dígitos", cnpj)
	}

	query := url.Values{}
	query.Set("cnpj", cleanCNPJ)
	endpoint := fmt.Sprintf("%s/api/clientes?%s", c.baseURL, query.Encode())

	var clientes []clienteItem
	err := c.getJSON(endpoint, &clientes)
	if err == nil {
		if codigo := firstCodigoCli(clientes); codigo != "" {
			return codigo, false, nil
		}
		return "", true, nil
	}

	var httpErr *apiError
	if errors.As(err, &httpErr) && httpErr.isNotFound() {
		return "", true, nil
	}

	return "", false, fmt.Errorf("falha ao consultar o CNPJ %s no ERP: %w", cleanCNPJ, err)
}

// EnsureClientByCNPJ garante que o cliente exista no ERP e devolve (codigoCli, semCadastro, error).
// Se dryRun for true, realiza apenas a consulta sem enviar POST /api/clientes.
func (c *Client) EnsureClientByCNPJ(cnpj, contactName string, dryRun bool) (string, bool, error) {
	codigo, semCadastro, err := c.LookupClientByCNPJ(cnpj)
	if err != nil {
		return "", false, err
	}
	if codigo != "" || dryRun {
		return codigo, semCadastro, nil
	}

	cleanCNPJ := onlyDigits(cnpj)
	formattedCNPJ := formatCNPJ(cleanCNPJ)
	payload, err := json.Marshal(clientePayload{
		CNPJ:    formattedCNPJ,
		NomeCli: strings.TrimSpace(contactName),
	})
	if err != nil {
		return "", false, fmt.Errorf("falha ao serializar o cadastro do cliente %s: %w", formattedCNPJ, err)
	}

	createEndpoint := fmt.Sprintf("%s/api/clientes", c.baseURL)
	body, err := c.doRequest(http.MethodPost, createEndpoint, payload)
	if err != nil {
		var httpErr *apiError
		if errors.As(err, &httpErr) {
			switch {
			case httpErr.StatusCode == http.StatusForbidden || httpErr.StatusCode == http.StatusUnauthorized:
				// Sem permissão administrativa: segue com clienteSemCadastro=true para não
				// impedir o registro do atendimento nem gravar um codigoCliente inválido.
				log.Printf("[AVISO ERP] Sem permissão administrativa para cadastrar CNPJ %s (HTTP %d); usando clienteSemCadastro=true.",
					formattedCNPJ, httpErr.StatusCode)
				return "", true, nil
			case httpErr.isRouteUnavailable() || httpErr.StatusCode == http.StatusNotImplemented:
				log.Printf("[AVISO ERP] Cadastro de clientes indisponível (HTTP %d) para o CNPJ %s; usando clienteSemCadastro=true.",
					httpErr.StatusCode, formattedCNPJ)
				return "", true, nil
			case httpErr.StatusCode == http.StatusConflict || httpErr.StatusCode == http.StatusUnprocessableEntity:
				// O cliente provavelmente já existe (ou o payload foi recusado): tenta reler
				// antes de assumir clienteSemCadastro, preservando o estado do ERP.
				if code, _, lookupErr := c.LookupClientByCNPJ(cleanCNPJ); lookupErr == nil && code != "" {
					log.Printf("[ERP] Cliente %s já existia no ERP (HTTP %d); reutilizando o código %s.",
						formattedCNPJ, httpErr.StatusCode, code)
					return code, false, nil
				}
				log.Printf("[AVISO ERP] ERP recusou o cadastro do CNPJ %s (HTTP %d); usando clienteSemCadastro=true.",
					formattedCNPJ, httpErr.StatusCode)
				return "", true, nil
			}
		}
		return "", false, fmt.Errorf("falha ao cadastrar o cliente %s no ERP: %w", formattedCNPJ, err)
	}

	if codigo := extractCodigoCli(body); codigo != "" {
		log.Printf("[ERP] Cliente %s cadastrado com o código %s.", formattedCNPJ, codigo)
		return codigo, false, nil
	}

	if code, _, lookupErr := c.LookupClientByCNPJ(cleanCNPJ); lookupErr == nil && code != "" {
		return code, false, nil
	}

	// O cadastro foi aceito pelo ERP, mas o código não pôde ser resolvido: seguir com
	// clienteSemCadastro=true evita gravar um codigoCliente inventado no atendimento.
	log.Printf("[AVISO ERP] Cliente %s criado, mas o ERP não retornou o codigoCli; usando clienteSemCadastro=true.", formattedCNPJ)
	return "", true, nil
}

// SyncAndCleanRange varre os chamados da janela no ERP, indexa os que já possuem linkWhatsapp
// e (quando dryRun=false) remove apenas os registros órfãos sem linkWhatsapp que comprovadamente
// foram criados por este fluxo de sincronização. Atendimentos manuais nunca são excluídos.
func (c *Client) SyncAndCleanRange(store *storage.Store, start, end time.Time, dryRun bool) (SyncResult, error) {
	result := SyncResult{}
	startDate := start.In(config.BrLocation).Format(dateLayout)
	endDate := end.In(config.BrLocation).Format(dateLayout)
	lister := c.newAtendimentosLister()

	for page := 1; page <= maxSafetyPages; page++ {
		items, totalPages, hasMore, err := lister.fetch(page, startDate, endDate)
		if err != nil {
			return result, fmt.Errorf("falha ao listar atendimentos (página %d): %w", page, err)
		}

		result.PagesScanned++
		if len(items) == 0 {
			break
		}

		// A listagem do ERP é decrescente por dataChamado: assim que a página alcança
		// registros anteriores à janela, não vale continuar paginando histórico antigo.
		reachedOlderThanWindow := false

		for _, item := range items {
			result.Scanned++
			// A listagem do ERP é decrescente por dataChamado: ao alcançar registros
			// anteriores ao piso startDate, a paginação pode parar depois desta página.
			if isBeforeDate(item.DataChamado, startDate) {
				reachedOlderThanWindow = true
			}

			// Teto da janela: itens mais recentes que endDate (topo da listagem decrescente)
			// ou com data ausente/inválida não pertencem à varredura solicitada. São contados
			// como fora da janela e ignorados — sem indexar e sem excluir —, enquanto a
			// paginação segue descendo até o piso startDate.
			if !isWithinWindow(item.DataChamado, startDate, endDate) {
				result.OutsideWindow++
				continue
			}

			link := ""
			if item.LinkWhatsapp != nil {
				link = strings.TrimSpace(*item.LinkWhatsapp)
			}

			if link == "" {
				// Nunca apagar "no escuro": um atendimento sem linkWhatsapp pode ter sido
				// lançado manualmente no ERP. A limpeza só considera registros com
				// evidência de origem no próprio fluxo de sincronização.
				record, managed := c.managedTicketRecord(store, item)
				if !managed {
					result.Protected++
					continue
				}
				if dryRun {
					result.Deleted++
					continue
				}
				if err := c.DeleteTicket(item.ID); err != nil {
					result.DeletionErrors++
					log.Printf("[AVISO ERP] Não foi possível excluir o atendimento %d sem linkWhatsapp: %v", item.ID, err)
					continue
				}
				if store != nil {
					if err := store.DeleteTicketMapping(record.ChatwootID); err != nil {
						log.Printf("[AVISO STORAGE] Atendimento %d excluído, mas o mapeamento local da conversa %d não foi limpo: %v",
							item.ID, record.ChatwootID, err)
					}
				}
				result.Deleted++
				continue
			}

			chatwootID, ok := extractConversationID(link)
			if !ok || item.ID <= 0 || dryRun {
				continue
			}

			if err := c.indexExistingTicket(store, chatwootID, item); err != nil {
				log.Printf("[AVISO STORAGE] Falha ao indexar atendimento %d (conversa %d): %v", item.ID, chatwootID, err)
				continue
			}
			result.Indexed++
		}

		if reachedOlderThanWindow {
			log.Printf("[ERP] Página %d alcançou atendimentos anteriores a %s; paginação interrompida para não varrer histórico antigo.", page, startDate)
			break
		}
		if totalPages > 0 && page >= totalPages {
			break
		}
		if hasMore != nil && !*hasMore {
			break
		}
		if totalPages == 0 && hasMore == nil && len(items) < lister.pageSize() {
			break
		}
	}

	log.Printf("[ERP] Sincronização concluída (%s a %s): %d páginas, %d analisados, %d indexados, %d órfãos do fluxo excluídos, %d preservados, %d fora da janela ignorados (dryRun=%v).",
		startDate, endDate, result.PagesScanned, result.Scanned, result.Indexed, result.Deleted, result.Protected, result.OutsideWindow, dryRun)
	return result, nil
}

// atendimentosLister pagina a listagem de atendimentos do ERP priorizando o endpoint
// oficial /api/atendimentos/pagina e caindo para o legado /api/atendimentos quando o
// principal não existir (HTTP 404/405) ou responder algo que não seja uma página válida.
type atendimentosLister struct {
	client      *Client
	useFallback bool
}

// newAtendimentosLister cria um paginador novo (o estado de fallback é por varredura).
func (c *Client) newAtendimentosLister() *atendimentosLister {
	return &atendimentosLister{client: c}
}

// pageSize devolve o tamanho de página efetivamente usado pelo endpoint ativo.
func (l *atendimentosLister) pageSize() int {
	if l.useFallback {
		return defaultPageSize
	}
	return paginatedPageSize
}

// fetch busca uma página, alternando automaticamente para o endpoint legado.
func (l *atendimentosLister) fetch(page int, startDate, endDate string) ([]atendimentoItem, int, *bool, error) {
	if !l.useFallback {
		items, totalPages, hasMore, err := l.client.fetchAtendimentosPaginated(page, startDate, endDate)
		if err == nil {
			return items, totalPages, hasMore, nil
		}

		var httpErr *apiError
		if errors.As(err, &httpErr) && httpErr.isRouteUnavailable() {
			log.Printf("[ERP] Endpoint /api/atendimentos/pagina indisponível (HTTP %d); usando /api/atendimentos.", httpErr.StatusCode)
			l.useFallback = true
		} else if page == 1 && isAtendimentosDecodeError(err) {
			log.Printf("[ERP] Endpoint /api/atendimentos/pagina respondeu um payload não paginado (%v); usando /api/atendimentos.", err)
			l.useFallback = true
		} else {
			return nil, 0, nil, err
		}
	}

	return l.client.fetchAtendimentosLegacy(page, startDate, endDate)
}

// fetchAtendimentosPaginated consulta /api/atendimentos/pagina?escopo=todos&pagina=N&tamanhoPagina=50.
func (c *Client) fetchAtendimentosPaginated(page int, startDate, endDate string) ([]atendimentoItem, int, *bool, error) {
	query := url.Values{}
	query.Set("escopo", "todos")
	query.Set("pagina", strconv.Itoa(page))
	query.Set("tamanhoPagina", strconv.Itoa(paginatedPageSize))
	if startDate != "" {
		query.Set("dataInicio", startDate)
	}
	if endDate != "" {
		query.Set("dataFim", endDate)
	}

	endpoint := fmt.Sprintf("%s/api/atendimentos/pagina?%s", c.baseURL, query.Encode())
	body, err := c.doRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, nil, err
	}

	items, totalPages, hasMore, err := decodeAtendimentosPage(bytes.TrimSpace(body), fmt.Sprintf("página %d (%s)", page, endpoint))
	if err != nil {
		return nil, 0, nil, &atendimentosDecodeError{err: err}
	}
	return items, totalPages, hasMore, nil
}

// fetchAtendimentosLegacy consulta o endpoint legado /api/atendimentos (page/pageSize).
func (c *Client) fetchAtendimentosLegacy(page int, startDate, endDate string) ([]atendimentoItem, int, *bool, error) {
	query := url.Values{}
	query.Set("dataInicio", startDate)
	query.Set("dataFim", endDate)
	query.Set("page", strconv.Itoa(page))
	query.Set("pageSize", strconv.Itoa(defaultPageSize))

	endpoint := fmt.Sprintf("%s/api/atendimentos?%s", c.baseURL, query.Encode())
	body, err := c.doRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, nil, err
	}
	return decodeAtendimentosPage(bytes.TrimSpace(body), fmt.Sprintf("página %d (%s)", page, endpoint))
}

// atendimentosDecodeError marca respostas cujo corpo não é uma página de atendimentos,
// sinal usado para acionar o fallback de endpoint sem mascarar erros de rede/HTTP.
type atendimentosDecodeError struct {
	err error
}

func (e *atendimentosDecodeError) Error() string { return e.err.Error() }

func (e *atendimentosDecodeError) Unwrap() error { return e.err }

func isAtendimentosDecodeError(err error) bool {
	var decodeErr *atendimentosDecodeError
	return errors.As(err, &decodeErr)
}

// decodeAtendimentosPage interpreta o corpo de uma página de atendimentos.
func decodeAtendimentosPage(trimmed []byte, label string) ([]atendimentoItem, int, *bool, error) {
	if len(trimmed) == 0 {
		return nil, 0, nil, nil
	}

	items, totalPages, hasMore, err := parseAtendimentosPage(trimmed)
	if err != nil {
		preview := string(trimmed)
		if len(preview) > 200 {
			preview = preview[:200] + "..."
		}
		return nil, 0, nil, fmt.Errorf("falha ao interpretar atendimentos (%s, payload=%q): %w", label, preview, err)
	}
	return items, totalPages, hasMore, nil
}

// DeleteTicket exclui um chamado específico no ERP.
// Só deve ser chamado para registros comprovadamente originados por este fluxo
// (ver managedTicketRecord), nunca para atendimentos manuais.
func (c *Client) DeleteTicket(ticketID int) error {
	endpoint := fmt.Sprintf("%s/api/atendimentos/%d", c.baseURL, ticketID)
	_, err := c.doRequest(http.MethodDelete, endpoint, nil)
	if err != nil {
		var httpErr *apiError
		if errors.As(err, &httpErr) && httpErr.isNotFound() {
			return nil
		}
		return err
	}
	return nil
}

// managedTicketRecord decide se um atendimento do ERP pertence ao fluxo de sincronização.
// Retorna o registro local que o referencia. Sem essa evidência, o atendimento é tratado
// como manual/legítimo e jamais é excluído.
func (c *Client) managedTicketRecord(store *storage.Store, item atendimentoItem) (*storage.TicketRecord, bool) {
	if store == nil || item.ID <= 0 {
		return nil, false
	}

	record, err := store.GetTicketByERPTicketID(item.ID)
	if err != nil {
		log.Printf("[AVISO STORAGE] Falha ao consultar o mapeamento do atendimento %d: %v", item.ID, err)
		return nil, false
	}
	if record == nil || record.ChatwootID <= 0 || record.ERPTicketID != item.ID {
		return nil, false
	}
	// Apenas registros que passaram pelo pipeline (possuem ContentHash) são artefatos do fluxo.
	if strings.TrimSpace(record.ContentHash) == "" {
		return nil, false
	}
	// Proteção contra reutilização de IDs no ERP: dados cadastrais divergentes indicam
	// que o identificador agora pertence a outro atendimento (possivelmente manual).
	itemCNPJ := onlyDigits(stringValue(item.CNPJ))
	recordCNPJ := onlyDigits(record.CNPJ)
	if itemCNPJ != "" && recordCNPJ != "" && itemCNPJ != recordCNPJ {
		return nil, false
	}
	itemCodigo := strings.TrimSpace(item.CodigoCliente)
	recordCodigo := strings.TrimSpace(record.CodigoCliente)
	if itemCodigo != "" && recordCodigo != "" && itemCodigo != recordCodigo {
		return nil, false
	}

	return record, true
}

// UpsertTicket cria um novo chamado (POST) ou atualiza um existente (PUT), preservando o
// ERPTicketID do registro local para que o mapeamento no BadgerDB permaneça consistente.
// A criação usa o baseline completo do monólito; a atualização envia apenas o diff contra o
// estado atual do ERP (datas/horas e campos inalterados são preservados).
func (c *Client) UpsertTicket(existing *storage.TicketRecord, payload TicketPayload) (int, error) {
	if existing != nil && existing.ERPTicketID > 0 {
		return c.updateTicket(existing, payload)
	}
	return c.createTicket(payload)
}

// createTicket envia o POST /api/atendimentos com o payload canônico completo.
func (c *Client) createTicket(payload TicketPayload) (int, error) {
	createPayload := buildCreatePayload(payload)

	// Idempotência: se já existe atendimento com o mesmo linkWhatsapp na janela,
	// reaproveita o ID em vez de criar duplicata (POST anterior sem ID no corpo ou
	// resposta perdida por falha de rede). O link contém o ID da conversa, logo é único.
	link := stringValue(createPayload.LinkWhatsapp)
	if id, lookupErr := c.findTicketIDByLink(link, createPayload.DataAtendimento); lookupErr != nil {
		log.Printf("[AVISO ERP] Não foi possível verificar duplicidade antes do POST: %v", lookupErr)
	} else if id > 0 {
		log.Printf("[ERP] Atendimento já existe para linkWhatsapp=%q; reutilizando ID %d sem duplicar.", link, id)
		return id, nil
	}

	bodyBytes, err := json.Marshal(createPayload)
	if err != nil {
		return 0, fmt.Errorf("falha ao serializar payload de atendimento: %w", err)
	}

	endpoint := fmt.Sprintf("%s/api/atendimentos", c.baseURL)
	respBody, err := c.doRequest(http.MethodPost, endpoint, bodyBytes)
	if err != nil {
		return 0, fmt.Errorf("falha ao criar o atendimento no ERP: %w", err)
	}

	if id := extractTicketID(respBody); id > 0 {
		return id, nil
	}

	// Alguns ERPs respondem 201 Created sem corpo: recupera o ID pelo linkWhatsapp.
	// Tenta algumas vezes porque a indexação do ERP pode levar um instante.
	for tentativa := 1; tentativa <= 3; tentativa++ {
		if id, lookupErr := c.findTicketIDByLink(link, createPayload.DataAtendimento); lookupErr != nil {
			log.Printf("[AVISO ERP] Atendimento criado, mas o ID não pôde ser recuperado (tentativa %d, linkWhatsapp=%q): %v", tentativa, link, lookupErr)
		} else if id > 0 {
			log.Printf("[ERP] Atendimento criado sem ID no corpo; mapeado para o registro %d pelo linkWhatsapp.", id)
			return id, nil
		}
		if tentativa < 3 {
			time.Sleep(networkRetryBaseDelay * time.Duration(tentativa))
		}
	}

	return 0, nil
}

// updateTicket envia a atualização do atendimento (PATCH /api/atendimentos/{id}, com
// fallback para PUT quando o ERP não aceita PATCH) apenas com os campos que mudaram.
// O estado atual é lido do ERP (best-effort) e complementado pelo último estado persistido
// no BadgerDB, de modo que datas/horas e demais campos inalterados permaneçam intactos.
func (c *Client) updateTicket(existing *storage.TicketRecord, payload TicketPayload) (int, error) {
	current, err := c.fetchTicketDetail(existing.ERPTicketID)
	if err != nil {
		log.Printf("[AVISO ERP] Não foi possível ler o atendimento %d antes da atualização (%v); diff usando apenas o estado local.",
			existing.ERPTicketID, err)
		current = nil
	}

	update, notes := buildUpdatePayload(existing, current, payload)
	if len(notes) > 0 {
		log.Printf("[ERP] Atendimento %d: %d nota(s) automática(s) anexada(s) à descrição.", existing.ERPTicketID, len(notes))
	}
	if update.empty() {
		log.Printf("[ERP] Atendimento %d sem alterações em relação ao estado atual; atualização ignorada.", existing.ERPTicketID)
		return existing.ERPTicketID, nil
	}

	bodyBytes, err := json.Marshal(update)
	if err != nil {
		return existing.ERPTicketID, fmt.Errorf("falha ao serializar payload de atualização do atendimento %d: %w", existing.ERPTicketID, err)
	}

	return c.patchOrPutTicket(existing.ERPTicketID, bodyBytes, payload)
}

// patchOrPutTicket envia a atualização pelo verbo primário PATCH e cai para PUT quando o
// ERP não aceita PATCH (HTTP 404/405). Se o atendimento não existir mais (404 no PUT),
// cria um novo registro via POST, preservando a recuperação após exclusão externa.
func (c *Client) patchOrPutTicket(ticketID int, body []byte, payload TicketPayload) (int, error) {
	endpoint := fmt.Sprintf("%s/api/atendimentos/%d", c.baseURL, ticketID)
	respBody, err := c.doRequest(http.MethodPatch, endpoint, body)
	if err == nil {
		if id := extractTicketID(respBody); id > 0 {
			return id, nil
		}
		return ticketID, nil
	}

	var httpErr *apiError
	if !errors.As(err, &httpErr) || !httpErr.isRouteUnavailable() {
		return ticketID, fmt.Errorf("falha ao atualizar o atendimento %d no ERP (PATCH): %w", ticketID, err)
	}

	log.Printf("[ERP] PATCH indisponível no atendimento %d (HTTP %d); tentando PUT.", ticketID, httpErr.StatusCode)
	respBody, putErr := c.doRequest(http.MethodPut, endpoint, body)
	if putErr == nil {
		if id := extractTicketID(respBody); id > 0 {
			return id, nil
		}
		return ticketID, nil
	}

	var putHTTP *apiError
	if errors.As(putErr, &putHTTP) && putHTTP.isNotFound() {
		log.Printf("[ERP] Atendimento %d não existe mais no ERP (HTTP 404); um novo registro será criado.", ticketID)
		return c.createTicket(payload)
	}
	return ticketID, fmt.Errorf("falha ao atualizar o atendimento %d no ERP (PUT): %w", ticketID, putErr)
}

// findTicketIDByLink localiza o ID de um atendimento recém-criado a partir do linkWhatsapp.
func (c *Client) findTicketIDByLink(link, dataAtendimento string) (int, error) {
	target := normalizeLink(link)
	if target == "" {
		return 0, nil
	}
	startDate, endDate := linkLookupWindow(dataAtendimento)
	lister := c.newAtendimentosLister()

	for page := 1; page <= maxSafetyPages; page++ {
		items, totalPages, hasMore, err := lister.fetch(page, startDate, endDate)
		if err != nil {
			return 0, err
		}
		if len(items) == 0 {
			return 0, nil
		}

		reachedOlderThanWindow := false
		for _, item := range items {
			if item.ID > 0 && normalizeLink(stringValue(item.LinkWhatsapp)) == target {
				return item.ID, nil
			}
			if isBeforeDate(item.DataChamado, startDate) {
				reachedOlderThanWindow = true
			}
		}
		if reachedOlderThanWindow {
			break
		}

		if totalPages > 0 && page >= totalPages {
			break
		}
		if hasMore != nil && !*hasMore {
			break
		}
		if totalPages == 0 && hasMore == nil && len(items) < lister.pageSize() {
			break
		}
	}

	return 0, nil
}

func (c *Client) indexExistingTicket(store *storage.Store, chatwootID int, item atendimentoItem) error {
	if store == nil || chatwootID <= 0 || item.ID <= 0 {
		return fmt.Errorf("mapeamento inválido para o atendimento %d (conversa %d)", item.ID, chatwootID)
	}

	existing, err := store.GetTicket(chatwootID)
	if err != nil {
		return err
	}

	record := storage.TicketRecord{
		ChatwootID:         chatwootID,
		ERPTicketID:        item.ID,
		CodigoCliente:      strings.TrimSpace(item.CodigoCliente),
		Status:             strings.TrimSpace(item.Status),
		NomePessoaAtendida: strings.TrimSpace(item.NomePessoaAtendida),
		Descricao:          strings.TrimSpace(item.Descricao),
		Motivo:             strings.TrimSpace(item.Motivo),
		Motivos:            item.Motivos,
		Assuntos:           item.Assuntos,
		Rede:               item.Rede,
	}
	if item.CNPJ != nil {
		record.CNPJ = strings.TrimSpace(*item.CNPJ)
	}

	if existing != nil {
		record.ChatwootUpdatedAt = existing.ChatwootUpdatedAt
		record.ContentHash = existing.ContentHash
		record.SLATimeline = existing.SLATimeline
		record.AtendenteResponsavelID = existing.AtendenteResponsavelID
		if record.CodigoCliente == "" {
			record.CodigoCliente = existing.CodigoCliente
		}
		if record.CNPJ == "" {
			record.CNPJ = existing.CNPJ
		}
		if record.Status == "" {
			record.Status = existing.Status
		}
	}

	return store.SaveTicket(record)
}

func (c *Client) getJSON(endpoint string, dst any) error {
	body, err := c.doRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}
	return json.Unmarshal(trimmed, dst)
}

func (c *Client) doRequest(method, endpoint string, body []byte) ([]byte, error) {
	return c.executeWithSessionRetry(method, endpoint, body, true)
}

func (c *Client) executeWithSessionRetry(method, endpoint string, body []byte, allowReauth bool) ([]byte, error) {
	respBody, statusCode, err := c.doWithNetworkRetry(method, endpoint, body)
	if err != nil {
		return nil, err
	}

	trimmed := bytes.TrimSpace(respBody)
	isHTMLRedirect := len(trimmed) > 0 && trimmed[0] == '<'

	if (statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden || isHTMLRedirect) && allowReauth {
		log.Println("[ERP] Sessão expirada ou redirecionada para login. Renovando autenticação automaticamente...")
		if loginErr := c.authManager.LoginERP(); loginErr != nil {
			return nil, fmt.Errorf("falha ao renovar sessão do ERP: %w", loginErr)
		}
		return c.executeWithSessionRetry(method, endpoint, body, false)
	}

	if statusCode >= 400 {
		return nil, &apiError{
			Method:     method,
			URL:        endpoint,
			StatusCode: statusCode,
			Body:       strings.TrimSpace(string(respBody)),
		}
	}

	return respBody, nil
}

// doWithNetworkRetry executa a requisição repetindo apenas erros de rede transitórios
// em métodos idempotentes (GET/PUT/DELETE/PATCH). PATCH é tratado como idempotente porque
// envia o payload completo atualizado do atendimento; reaplicá-lo não gera efeito colateral.
// POST nunca é repetido aqui: uma resposta perdida poderia duplicar o atendimento, então a
// criação se apoia na deduplicação por linkWhatsapp do próximo ciclo. Respostas HTTP
// (4xx/5xx) retornam sem retry.
func (c *Client) doWithNetworkRetry(method, endpoint string, body []byte) ([]byte, int, error) {
	retryable := method == http.MethodGet || method == http.MethodPut || method == http.MethodDelete || method == http.MethodPatch

	var lastErr error
	for attempt := 1; attempt <= maxNetworkAttempts; attempt++ {
		if attempt > 1 {
			time.Sleep(networkRetryBaseDelay * time.Duration(attempt-1))
		}

		var bodyReader io.Reader
		if body != nil {
			bodyReader = bytes.NewReader(body)
		}
		req, err := http.NewRequest(method, endpoint, bodyReader)
		if err != nil {
			return nil, 0, fmt.Errorf("falha ao criar requisição %s %s: %w", method, endpoint, err)
		}
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("erro de rede em %s %s: %w", method, endpoint, err)
			if !retryable || !isTransientNetworkError(err) {
				return nil, 0, lastErr
			}
			log.Printf("[AVISO ERP] Tentativa %d/%d falhou em %s %s: %v", attempt, maxNetworkAttempts, method, endpoint, err)
			continue
		}

		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize))
		statusCode := resp.StatusCode
		resp.Body.Close()
		if readErr != nil {
			lastErr = fmt.Errorf("falha ao ler resposta de %s %s: %w", method, endpoint, readErr)
			if !retryable || !isTransientNetworkError(readErr) {
				return nil, 0, lastErr
			}
			continue
		}
		return respBody, statusCode, nil
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("erro de rede em %s %s", method, endpoint)
	}
	return nil, 0, lastErr
}

// isTransientNetworkError identifica falhas de rede que valem uma nova tentativa.
func isTransientNetworkError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, frag := range []string{
		"connection reset", "connection refused", "broken pipe",
		"server closed idle connection", "unexpected eof", "i/o timeout",
		"temporarily unavailable", "no such host",
	} {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	return false
}

func parseAtendimentosPage(body []byte) ([]atendimentoItem, int, *bool, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, 0, nil, nil
	}

	if trimmed[0] == '[' {
		var items []atendimentoItem
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, 0, nil, err
		}
		return items, 0, nil, nil
	}

	var envelope atendimentoPage
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return nil, 0, nil, err
	}

	// Contrato oficial: items + totalPaginas. results é aceito como alias.
	items := envelope.Items
	if len(items) == 0 {
		items = envelope.Results
	}
	totalPages := envelope.effectiveTotalPages()
	hasMore := envelope.HasMore

	// Envelopes alternativos trazem a lista dentro de "data" (array ou objeto paginado).
	if len(items) == 0 && len(envelope.Data) > 0 {
		if dataItems, dataTotalPages, dataHasMore, err := parseAtendimentosData(envelope.Data); err == nil {
			items = dataItems
			if totalPages == 0 {
				totalPages = dataTotalPages
			}
			if hasMore == nil {
				hasMore = dataHasMore
			}
		}
	}

	if !hasAtendimentosKeys(trimmed) {
		return nil, 0, nil, fmt.Errorf("envelope de atendimentos sem itens ou paginação reconhecíveis")
	}

	return items, totalPages, hasMore, nil
}

// parseAtendimentosData interpreta o campo "data" de envelopes alternativos: tanto uma
// lista direta de atendimentos quanto um objeto paginado ({items, totalPaginas, ...}).
func parseAtendimentosData(raw json.RawMessage) ([]atendimentoItem, int, *bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, 0, nil, nil
	}

	if trimmed[0] == '[' {
		var items []atendimentoItem
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, 0, nil, err
		}
		return items, 0, nil, nil
	}

	return parseNestedAtendimentosPage(trimmed)
}

// hasAtendimentosKeys indica se o corpo possui alguma chave de página de atendimentos,
// evitando tratar respostas totalmente alheias (ex.: HTML de login em JSON) como página vazia.
func hasAtendimentosKeys(body []byte) bool {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return false
	}
	for _, key := range []string{"items", "results", "data", "content", "totalPaginas", "totalPages", "lastPage", "hasMore"} {
		if _, ok := raw[key]; ok {
			return true
		}
	}
	return false
}

// parseNestedAtendimentosPage interpreta um objeto paginado isolado
// ({items|results|content, totalPaginas|totalPages|lastPage, hasMore}).
func parseNestedAtendimentosPage(raw []byte) ([]atendimentoItem, int, *bool, error) {
	var page struct {
		Items        []atendimentoItem `json:"items"`
		Results      []atendimentoItem `json:"results"`
		Content      []atendimentoItem `json:"content"`
		TotalPages   int               `json:"totalPages"`
		TotalPaginas int               `json:"totalPaginas"`
		LastPage     int               `json:"lastPage"`
		HasMore      *bool             `json:"hasMore"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, 0, nil, err
	}

	items := page.Items
	if len(items) == 0 {
		items = page.Results
	}
	if len(items) == 0 {
		items = page.Content
	}

	totalPages := page.TotalPages
	if totalPages == 0 {
		totalPages = page.TotalPaginas
	}
	if totalPages == 0 {
		totalPages = page.LastPage
	}

	if len(items) == 0 && totalPages == 0 && page.HasMore == nil {
		return nil, 0, nil, fmt.Errorf("envelope de atendimentos aninhado sem itens reconhecíveis")
	}

	return items, totalPages, page.HasMore, nil
}

func firstCodigoCli(clientes []clienteItem) string {
	for _, cli := range clientes {
		if code := strings.TrimSpace(cli.CodigoCli); code != "" {
			return code
		}
		if code := strings.TrimSpace(cli.CodigoAlt); code != "" {
			return code
		}
		if code := strings.TrimSpace(cli.Codigo); code != "" {
			return code
		}
		if cli.ID > 0 {
			return strconv.Itoa(cli.ID)
		}
	}
	return ""
}

func extractCodigoCli(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}

	var single clienteItem
	if err := json.Unmarshal(trimmed, &single); err == nil {
		if code := firstCodigoCli([]clienteItem{single}); code != "" {
			return code
		}
	}

	var wrapped struct {
		Data    clienteItem   `json:"data"`
		Cliente clienteItem   `json:"cliente"`
		Items   []clienteItem `json:"dataList"`
	}
	if err := json.Unmarshal(trimmed, &wrapped); err == nil {
		if code := firstCodigoCli([]clienteItem{wrapped.Data, wrapped.Cliente}); code != "" {
			return code
		}
		if code := firstCodigoCli(wrapped.Items); code != "" {
			return code
		}
	}

	return ""
}

func extractTicketID(body []byte) int {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return 0
	}

	var direct struct {
		ID            int `json:"id"`
		AtendimentoID int `json:"atendimentoId"`
		Data          struct {
			ID int `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &direct); err == nil {
		if direct.ID > 0 {
			return direct.ID
		}
		if direct.AtendimentoID > 0 {
			return direct.AtendimentoID
		}
		if direct.Data.ID > 0 {
			return direct.Data.ID
		}
	}

	return 0
}

func extractConversationID(link string) (int, bool) {
	cleaned := strings.TrimRight(strings.TrimSpace(link), "/")
	if idx := strings.IndexAny(cleaned, "?#"); idx >= 0 {
		cleaned = cleaned[:idx]
	}
	parts := strings.Split(cleaned, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] == "" {
			continue
		}
		id, err := strconv.Atoi(parts[i])
		if err == nil && id > 0 {
			return id, true
		}
		break
	}
	return 0, false
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

// normalizeLink padroniza o link do WhatsApp para comparação (sem barra final, query ou fragmento).
func normalizeLink(link string) string {
	cleaned := strings.TrimSpace(link)
	if idx := strings.IndexAny(cleaned, "?#"); idx >= 0 {
		cleaned = cleaned[:idx]
	}
	return strings.TrimRight(strings.TrimSpace(cleaned), "/")
}

// linkLookupWindow devolve a janela de datas usada para localizar um atendimento recém-criado.
func linkLookupWindow(dataAtendimento string) (string, string) {
	if clean, ok := dateOnly(dataAtendimento); ok {
		if day, err := time.ParseInLocation(dateLayout, clean, config.BrLocation); err == nil {
			return day.AddDate(0, 0, -1).Format(dateLayout), day.AddDate(0, 0, 1).Format(dateLayout)
		}
	}

	now := time.Now().In(config.BrLocation)
	return now.AddDate(0, 0, -2).Format(dateLayout), now.Format(dateLayout)
}

// isBeforeDate informa se um valor de dataChamado (YYYY-MM-DD, possivelmente com hora)
// é anterior à data de corte. Valores vazios ou não parseáveis nunca interrompem a paginação.
func isBeforeDate(value, cutoff string) bool {
	day, ok := dateOnly(value)
	if !ok || strings.TrimSpace(cutoff) == "" {
		return false
	}
	return day < cutoff
}

// dateOnly extrai a parte YYYY-MM-DD das datas devolvidas pelo ERP em dataChamado.
func dateOnly(value string) (string, bool) {
	clean := strings.TrimSpace(value)
	if idx := strings.IndexAny(clean, "T "); idx > 0 {
		clean = clean[:idx]
	}
	if len(clean) != len(dateLayout) {
		return "", false
	}
	if _, err := time.ParseInLocation(dateLayout, clean, config.BrLocation); err != nil {
		return "", false
	}
	return clean, true
}

func onlyDigits(value string) string {
	var sb strings.Builder
	sb.Grow(len(value))
	for _, r := range value {
		if r >= '0' && r <= '9' {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func formatCNPJ(cleanCNPJ string) string {
	if len(cleanCNPJ) != 14 {
		return cleanCNPJ
	}
	return fmt.Sprintf("%s.%s.%s/%s-%s",
		cleanCNPJ[0:2], cleanCNPJ[2:5], cleanCNPJ[5:8], cleanCNPJ[8:12], cleanCNPJ[12:14])
}

func cleanStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// --- Payload de criação (POST) e diff de atualização (PUT) --------------------

// statusAberto é o status inicial usado quando o payload não traz um status explícito.
const statusAberto = "ABERTO"

// marcadorNotaAutomatica identifica o bloco de observações gerado por este fluxo dentro da
// descrição do atendimento, permitindo regravá-lo sem duplicar texto entre execuções.
const marcadorNotaAutomatica = "[Observação automática]"

// ticketUpdatePayload carrega somente os campos que devem ser enviados no PUT
// /api/atendimentos/{id}: campos cujo valor não mudou (ou cujo valor desejado está vazio)
// são omitidos para que o ERP preserve o estado atual do atendimento.
type ticketUpdatePayload struct {
	ClienteSemCadastro   *bool                `json:"clienteSemCadastro,omitempty"`
	CodigoCliente        *string              `json:"codigoCliente,omitempty"`
	CNPJ                 *string              `json:"cnpj,omitempty"`
	NomePessoaAtendida   *string              `json:"nomePessoaAtendida,omitempty"`
	DataAtendimento      *string              `json:"dataAtendimento,omitempty"`
	DataChamado          *string              `json:"dataChamado,omitempty"`
	HoraChamado          *string              `json:"horaChamado,omitempty"`
	DataInicioEfetivo    *string              `json:"dataInicioEfetivo,omitempty"`
	HoraInicioEfetivo    *string              `json:"horaInicioEfetivo,omitempty"`
	DataFinalizacao      *nullableString      `json:"dataFinalizacao,omitempty"`
	HoraFinalizacao      *nullableString      `json:"horaFinalizacao,omitempty"`
	Motivos              []string             `json:"motivos,omitempty"`
	Assuntos             *map[string][]string `json:"assuntos,omitempty"`
	Descricao            *string              `json:"descricao,omitempty"`
	LinkWhatsapp         *string              `json:"linkWhatsapp,omitempty"`
	Status               *string              `json:"status,omitempty"`
	LojaEhRede           *bool                `json:"lojaEhRede,omitempty"`
	Rede                 *string              `json:"rede,omitempty"`
	SLATimeline          []SLATimelineEntry   `json:"slaTimeline,omitempty"`
	AtendenteResponsavel *int                 `json:"atendenteResponsavel,omitempty"`
}

// empty informa se o diff não produziu nenhum campo a enviar ao ERP.
func (p ticketUpdatePayload) empty() bool {
	return p.ClienteSemCadastro == nil &&
		p.CodigoCliente == nil &&
		p.CNPJ == nil &&
		p.NomePessoaAtendida == nil &&
		p.DataAtendimento == nil &&
		p.DataChamado == nil &&
		p.HoraChamado == nil &&
		p.DataInicioEfetivo == nil &&
		p.HoraInicioEfetivo == nil &&
		p.DataFinalizacao == nil &&
		p.HoraFinalizacao == nil &&
		len(p.Motivos) == 0 &&
		p.Assuntos == nil &&
		p.Descricao == nil &&
		p.LinkWhatsapp == nil &&
		p.Status == nil &&
		p.LojaEhRede == nil &&
		p.Rede == nil &&
		p.AtendenteResponsavel == nil &&
		len(p.SLATimeline) == 0
}

func stringPtr(value string) *string {
	return &value
}

// nullableString serializa uma string comum ou um null explícito. É usado no diff do
// atendimento para limpar campos (ex.: data/hora de finalização quando a conversa é
// reaberta) sem omiti-los do PATCH/PUT.
type nullableString struct {
	value     string
	forceNull bool
}

func (n nullableString) MarshalJSON() ([]byte, error) {
	if n.forceNull {
		return []byte("null"), nil
	}
	return json.Marshal(n.value)
}

func stringValuePayload(value string) *nullableString {
	return &nullableString{value: value}
}

func nullValuePayload() *nullableString {
	return &nullableString{forceNull: true}
}

func boolPtr(value bool) *bool {
	return &value
}

// firstNonEmpty devolve o primeiro valor não vazio (já sem espaços nas pontas).
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func containsString(values []string, target string) bool {
	for _, v := range values {
		if v == target {
			return true
		}
	}
	return false
}

// uniqueStrings remove duplicatas preservando a ordem de entrada.
func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// sameStringSlices compara listas de texto ignorando ordem, espaços e duplicatas.
func sameStringSlices(a, b []string) bool {
	left := uniqueStrings(cleanStrings(a))
	right := uniqueStrings(cleanStrings(b))
	if len(left) != len(right) {
		return false
	}
	sort.Strings(left)
	sort.Strings(right)
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// atendimentoDetalhe representa o estado atual de um atendimento consultado individualmente
// no ERP (GET /api/atendimentos/{id}) e alimenta o diff do PUT.
type atendimentoDetalhe struct {
	ID                   int                `json:"id"`
	ClienteSemCadastro   bool               `json:"clienteSemCadastro"`
	CodigoCliente        string             `json:"codigoCliente"`
	CNPJ                 *string            `json:"cnpj"`
	NomePessoaAtendida   string             `json:"nomePessoaAtendida"`
	DataAtendimento      string             `json:"dataAtendimento"`
	DataChamado          string             `json:"dataChamado"`
	HoraChamado          string             `json:"horaChamado"`
	DataInicioEfetivo    string             `json:"dataInicioEfetivo"`
	HoraInicioEfetivo    string             `json:"horaInicioEfetivo"`
	DataFinalizacao      string             `json:"dataFinalizacao"`
	HoraFinalizacao      string             `json:"horaFinalizacao"`
	Motivo               string             `json:"motivo"`
	Motivos              []string           `json:"motivos"`
	Assuntos             json.RawMessage    `json:"assuntos"`
	Descricao            string             `json:"descricao"`
	LinkWhatsapp         *string            `json:"linkWhatsapp"`
	Status               string             `json:"status"`
	LojaEhRede           bool               `json:"lojaEhRede"`
	Rede                 *string            `json:"rede"`
	SLATimeline          []SLATimelineEntry `json:"slaTimeline"`
	AtendenteResponsavel json.RawMessage    `json:"atendenteResponsavel"`
}

// fetchTicketDetail consulta o atendimento atual no ERP para servir de base ao diff do PUT.
// Devolve (nil, nil) quando a rota não existe/ não aceita GET: nesse cenário o diff segue
// apenas com o último estado persistido no BadgerDB, sem bloquear a atualização.
func (c *Client) fetchTicketDetail(ticketID int) (*atendimentoDetalhe, error) {
	if ticketID <= 0 {
		return nil, nil
	}

	endpoint := fmt.Sprintf("%s/api/atendimentos/%d", c.baseURL, ticketID)
	body, err := c.doRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		var httpErr *apiError
		if errors.As(err, &httpErr) && httpErr.isRouteUnavailable() {
			log.Printf("[ERP] GET do atendimento %d indisponível (HTTP %d); diff usando apenas o estado local.",
				ticketID, httpErr.StatusCode)
			return nil, nil
		}
		return nil, err
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, nil
	}

	var detail atendimentoDetalhe
	if err := json.Unmarshal(trimmed, &detail); err != nil {
		var wrapped struct {
			Data atendimentoDetalhe `json:"data"`
		}
		if wrappedErr := json.Unmarshal(trimmed, &wrapped); wrappedErr != nil {
			return nil, fmt.Errorf("falha ao interpretar o atendimento %d: %w", ticketID, err)
		}
		detail = wrapped.Data
	}
	if detail.ID <= 0 {
		detail.ID = ticketID
	}
	return &detail, nil
}

// decodeAssuntosRaw converte o campo assuntos (objeto ou null) em um mapa comparável.
func decodeAssuntosRaw(raw json.RawMessage) map[string][]string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var out map[string][]string
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return nil
	}
	return out
}

// cleanAssuntos normaliza chaves/valores preservando chaves sem assuntos
// (ex.: {"Dúvida": []}), que representam "motivo sem assunto" no schema do ERP
// e são diferentes de um objeto vazio no diff.
func cleanAssuntos(values map[string][]string) map[string][]string {
	out := make(map[string][]string, len(values))
	for key, list := range values {
		cleanKey := strings.TrimSpace(key)
		if cleanKey == "" {
			continue
		}
		out[cleanKey] = cleanStrings(list)
	}
	return out
}

// sameAssuntos compara o par motivo/assunto ignorando ordem e entradas vazias.
func sameAssuntos(a, b map[string][]string) bool {
	left := cleanAssuntos(a)
	right := cleanAssuntos(b)
	if len(left) != len(right) {
		return false
	}
	for key, leftValues := range left {
		rightValues, ok := right[key]
		if !ok || !sameStringSlices(leftValues, rightValues) {
			return false
		}
	}
	return true
}

// buildCreatePayload monta o corpo do POST /api/atendimentos seguindo o baseline do
// monólito: campos canônicos sempre presentes, datas normalizadas, assuntos nunca nulos
// (objeto vazio quando não há assuntos) e clienteSemCadastro coerente com o codigoCliente.
func buildCreatePayload(payload TicketPayload) TicketPayload {
	out := cleanTicketPayload(payload)
	today := time.Now().In(config.BrLocation).Format(dateLayout)

	if out.DataAtendimento == "" {
		out.DataAtendimento = firstNonEmpty(out.DataChamado, today)
	}
	if out.DataChamado == "" {
		out.DataChamado = out.DataAtendimento
	}
	if out.HoraInicioEfetivo != "" && out.DataInicioEfetivo == "" {
		out.DataInicioEfetivo = out.DataChamado
	}
	if stringValue(out.HoraFinalizacao) != "" && stringValue(out.DataFinalizacao) == "" {
		out.DataFinalizacao = stringPtr(out.DataChamado)
	}
	if out.Status == "" {
		out.Status = statusAberto
	}

	// Regra do ERP: clienteSemCadastro deriva da presença do codigoCliente e nunca
	// enviamos codigoCliente vazio com clienteSemCadastro=false.
	out.ClienteSemCadastro = out.CodigoCliente == ""
	if out.ClienteSemCadastro {
		log.Printf("[ERP] Atendimento %q será enviado com clienteSemCadastro=true (codigoCliente vazio).", stringValue(out.LinkWhatsapp))
	}

	return out
}

// cleanTicketPayload normaliza o payload (espaços, CNPJ sem dígitos, par motivo/assuntos)
// sem aplicar defaults de criação, servindo tanto ao POST quanto ao diff do PUT.
func cleanTicketPayload(payload TicketPayload) TicketPayload {
	out := payload
	out.CodigoCliente = strings.TrimSpace(payload.CodigoCliente)
	out.NomePessoaAtendida = cleanOptionalString(payload.NomePessoaAtendida)
	out.DataAtendimento = strings.TrimSpace(payload.DataAtendimento)
	out.DataChamado = strings.TrimSpace(payload.DataChamado)
	out.HoraChamado = strings.TrimSpace(payload.HoraChamado)
	out.DataInicioEfetivo = strings.TrimSpace(payload.DataInicioEfetivo)
	out.HoraInicioEfetivo = strings.TrimSpace(payload.HoraInicioEfetivo)
	out.DataFinalizacao = cleanOptionalString(payload.DataFinalizacao)
	out.HoraFinalizacao = cleanOptionalString(payload.HoraFinalizacao)
	out.Descricao = strings.TrimSpace(payload.Descricao)
	out.LinkWhatsapp = cleanOptionalString(payload.LinkWhatsapp)
	out.Status = strings.TrimSpace(payload.Status)
	out.Rede = cleanOptionalString(payload.Rede)
	out.SLATimeline = cleanSLATimeline(payload.SLATimeline)

	out.CNPJ = cleanOptionalString(payload.CNPJ)
	if out.CNPJ != nil && onlyDigits(*out.CNPJ) == "" {
		out.CNPJ = nil
	}

	if out.AtendenteResponsavel != nil && *out.AtendenteResponsavel <= 0 {
		out.AtendenteResponsavel = nil
	}

	out.Motivo, out.Motivos, out.Assuntos = alignCatalogSelection(
		strings.TrimSpace(payload.Motivo), payload.Motivos, payload.Assuntos)

	return out
}

// cleanOptionalString normaliza um campo opcional/nullable: espaços nas pontas e
// string vazia viram nil (JSON null).
func cleanOptionalString(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	return stringPtr(trimmed)
}

// alignCatalogSelection mantém o par mestre-detalhe coerente: todo assunto enviado precisa
// existir em motivos e todo motivo selecionado precisa de uma entrada em assuntos (o ERP
// devolve 400/422 quando os dois lados divergem). O mapa retornado nunca é nil para que o
// JSON serialize {} em vez de null.
func alignCatalogSelection(motivo string, motivos []string, assuntos map[string][]string) (string, []string, map[string][]string) {
	motivo = strings.TrimSpace(motivo)
	cleanMotivos := uniqueStrings(cleanStrings(motivos))
	if motivo != "" && !containsString(cleanMotivos, motivo) {
		cleanMotivos = append([]string{motivo}, cleanMotivos...)
	}
	if motivo == "" && len(cleanMotivos) > 0 {
		motivo = cleanMotivos[0]
	}
	if len(cleanMotivos) == 0 {
		return motivo, cleanMotivos, map[string][]string{}
	}

	aligned := make(map[string][]string, len(assuntos))
	for key, list := range assuntos {
		cleanKey := strings.TrimSpace(key)
		if cleanKey == "" || !containsString(cleanMotivos, cleanKey) {
			continue
		}
		aligned[cleanKey] = cleanStrings(list)
	}
	for _, m := range cleanMotivos {
		if _, ok := aligned[m]; !ok {
			aligned[m] = []string{}
		}
	}

	return motivo, cleanMotivos, aligned
}

// buildUpdatePayload compara o estado desejado com o atendimento atual do ERP e, como
// fallback, com o último estado persistido no BadgerDB. Devolve somente os campos que
// realmente mudaram; datas/horas e campos sem novo valor são omitidos para que o ERP
// preserve o que já está gravado. As notas explicativas cobrem campos que não puderam ser
// preenchidos e são anexadas à descrição de forma idempotente.
func buildUpdatePayload(existing *storage.TicketRecord, current *atendimentoDetalhe, desired TicketPayload) (ticketUpdatePayload, []string) {
	out := cleanTicketPayload(desired)
	var update ticketUpdatePayload
	var notes []string

	var (
		currentDescricao, currentStatus, currentNome string
		currentCNPJ, currentCodigo                   string
		currentRede                                  string
		currentMotivos                               []string
		currentAssuntos                              map[string][]string
		currentLojaEhRede                            bool
		currentDataAtendimento, currentDataChamado   string
		currentHoraChamado                           string
		currentDataInicio, currentHoraInicio         string
		currentDataFim, currentHoraFim               string
		currentAtendente                             int
	)

	if current != nil {
		currentDescricao = strings.TrimSpace(current.Descricao)
		currentStatus = strings.TrimSpace(current.Status)
		currentNome = strings.TrimSpace(current.NomePessoaAtendida)
		currentCNPJ = stringValue(current.CNPJ)
		currentCodigo = strings.TrimSpace(current.CodigoCliente)
		currentMotivos = cleanStrings(current.Motivos)
		currentAssuntos = decodeAssuntosRaw(current.Assuntos)
		currentRede = stringValue(current.Rede)
		currentLojaEhRede = current.LojaEhRede
		currentDataAtendimento = strings.TrimSpace(current.DataAtendimento)
		currentDataChamado = strings.TrimSpace(current.DataChamado)
		currentHoraChamado = strings.TrimSpace(current.HoraChamado)
		currentDataInicio = strings.TrimSpace(current.DataInicioEfetivo)
		currentHoraInicio = strings.TrimSpace(current.HoraInicioEfetivo)
		currentDataFim = strings.TrimSpace(current.DataFinalizacao)
		currentHoraFim = strings.TrimSpace(current.HoraFinalizacao)
		currentAtendente = extractResponsavelIDFromRaw(current.AtendenteResponsavel)
	}
	if existing != nil {
		if currentDescricao == "" {
			currentDescricao = strings.TrimSpace(existing.Descricao)
		}
		if currentStatus == "" {
			currentStatus = strings.TrimSpace(existing.Status)
		}
		if currentNome == "" {
			currentNome = strings.TrimSpace(existing.NomePessoaAtendida)
		}
		if currentCNPJ == "" {
			currentCNPJ = strings.TrimSpace(existing.CNPJ)
		}
		if currentCodigo == "" {
			currentCodigo = strings.TrimSpace(existing.CodigoCliente)
		}
		if len(currentMotivos) == 0 {
			currentMotivos = cleanStrings(existing.Motivos)
		}
		if currentAssuntos == nil {
			currentAssuntos = decodeAssuntosRaw(existing.Assuntos)
		}
		if currentRede == "" && existing.Rede != nil {
			currentRede = strings.TrimSpace(*existing.Rede)
		}
	}

	// Datas/horas: só enviamos quando há valor novo e diferente; quando o valor desejado é
	// vazio o campo é omitido e o ERP mantém o que já está gravado.
	setDate := func(desiredVal, currentVal string, target **string) {
		desiredVal = strings.TrimSpace(desiredVal)
		if desiredVal == "" || desiredVal == strings.TrimSpace(currentVal) {
			return
		}
		*target = stringPtr(desiredVal)
	}
	setNullableDate := func(desiredVal, currentVal string, target **nullableString) {
		desiredVal = strings.TrimSpace(desiredVal)
		if desiredVal == "" || desiredVal == strings.TrimSpace(currentVal) {
			return
		}
		*target = stringValuePayload(desiredVal)
	}

	setDate(out.DataAtendimento, currentDataAtendimento, &update.DataAtendimento)
	setDate(out.DataChamado, currentDataChamado, &update.DataChamado)
	setDate(out.HoraChamado, currentHoraChamado, &update.HoraChamado)

	dataInicio := out.DataInicioEfetivo
	if dataInicio == "" && out.HoraInicioEfetivo != "" {
		dataInicio = firstNonEmpty(currentDataInicio, out.DataChamado, currentDataChamado)
	}
	setDate(dataInicio, currentDataInicio, &update.DataInicioEfetivo)
	setDate(out.HoraInicioEfetivo, currentHoraInicio, &update.HoraInicioEfetivo)

	dataFim := stringValue(out.DataFinalizacao)
	if dataFim == "" && stringValue(out.HoraFinalizacao) != "" {
		dataFim = firstNonEmpty(currentDataFim, out.DataChamado, currentDataChamado)
	}
	// Reabertura: quando o atendimento deixa de estar resolvido e o ERP ainda possui
	// finalização gravada, limpamos explicitamente data/hora de finalização.
	reopened := out.Status != "" && !isResolvedStatus(out.Status) &&
		dataFim == "" && stringValue(out.HoraFinalizacao) == ""
	if reopened && (currentDataFim != "" || currentHoraFim != "") {
		update.DataFinalizacao = nullValuePayload()
		update.HoraFinalizacao = nullValuePayload()
		notes = append(notes, "Atendimento reaberto no Chatwoot: data/hora de finalização limpas no ERP.")
	} else {
		setNullableDate(dataFim, currentDataFim, &update.DataFinalizacao)
		setNullableDate(stringValue(out.HoraFinalizacao), currentHoraFim, &update.HoraFinalizacao)
	}

	if isResolvedStatus(out.Status) && currentDataFim == "" && currentHoraFim == "" &&
		stringValue(out.DataFinalizacao) == "" && stringValue(out.HoraFinalizacao) == "" {
		notes = append(notes, "Atendimento resolvido sem data/hora de finalização disponível nas mensagens; campos de finalização mantidos vazios.")
	}

	// CNPJ e codigoCliente: nunca sobrescrevemos um vínculo existente com valor vazio.
	if desiredCNPJ := stringValue(out.CNPJ); desiredCNPJ != "" {
		if onlyDigits(desiredCNPJ) != onlyDigits(currentCNPJ) {
			update.CNPJ = stringPtr(desiredCNPJ)
		}
	} else if currentCNPJ == "" {
		notes = append(notes, "CNPJ não localizado nas conversas do contato; cadastro do cliente não pôde ser vinculado.")
	} else {
		notes = append(notes, "CNPJ não localizado nesta execução; o CNPJ já registrado no ERP foi preservado.")
	}

	switch {
	case out.CodigoCliente != "" && out.CodigoCliente != currentCodigo:
		update.CodigoCliente = stringPtr(out.CodigoCliente)
		update.ClienteSemCadastro = boolPtr(false)
	case out.CodigoCliente == "" && currentCodigo == "":
		if current != nil && !current.ClienteSemCadastro {
			update.ClienteSemCadastro = boolPtr(true)
		}
		notes = append(notes, "codigoCliente não localizado no ERP; atendimento mantido como clienteSemCadastro=true.")
	}

	if desiredNome := stringValue(out.NomePessoaAtendida); desiredNome != "" {
		if desiredNome != currentNome {
			update.NomePessoaAtendida = stringPtr(desiredNome)
		}
	} else if currentNome == "" {
		notes = append(notes, "Nome da pessoa atendida não identificado na conversa; campo permanece sem preenchimento.")
	}

	if out.Status != "" && out.Status != currentStatus {
		update.Status = stringPtr(out.Status)
	}

	if out.AtendenteResponsavel != nil && *out.AtendenteResponsavel > 0 &&
		*out.AtendenteResponsavel != currentAtendente {
		update.AtendenteResponsavel = intPtr(*out.AtendenteResponsavel)
	}

	motivosChanged := len(out.Motivos) > 0 && !sameStringSlices(out.Motivos, currentMotivos)
	if motivosChanged {
		update.Motivos = out.Motivos
	}
	if len(out.Motivos) > 0 && (motivosChanged || !sameAssuntos(out.Assuntos, currentAssuntos)) {
		assuntos := out.Assuntos
		if len(assuntos) == 0 {
			assuntos = map[string][]string{}
		}
		update.Assuntos = &assuntos
	}
	if len(out.Motivos) == 0 && len(currentMotivos) == 0 {
		notes = append(notes, "Nenhum motivo/assunto técnico classificado para a conversa; campos de classificação mantidos sem preenchimento.")
	}

	if out.Rede != nil && *out.Rede != currentRede {
		update.Rede = stringPtr(*out.Rede)
		update.LojaEhRede = boolPtr(out.LojaEhRede)
	} else if out.Rede != nil && current != nil && out.LojaEhRede != currentLojaEhRede {
		update.LojaEhRede = boolPtr(out.LojaEhRede)
	}

	if desiredLink := stringValue(out.LinkWhatsapp); desiredLink != "" && current != nil {
		if normalizeLink(stringValue(current.LinkWhatsapp)) != normalizeLink(desiredLink) {
			update.LinkWhatsapp = stringPtr(desiredLink)
		}
	}

	// slaTimeline: compara contra o estado atual do ERP e, como fallback, contra a
	// timeline persistida no BadgerDB (cache/E2). Só envia quando há diferença real.
	desiredTimeline := out.SLATimeline
	var currentTimeline []SLATimelineEntry
	if current != nil {
		currentTimeline = current.SLATimeline
	}
	if len(currentTimeline) == 0 && existing != nil {
		currentTimeline = BuildSLATimeline(existing.SLATimeline)
	}
	if len(desiredTimeline) > 0 {
		if !sameSLATimeline(desiredTimeline, currentTimeline) {
			update.SLATimeline = desiredTimeline
		}
	} else if len(currentTimeline) == 0 {
		notes = append(notes, "Timeline de SLA não disponível para a conversa; campo slaTimeline permanece sem preenchimento.")
	}

	// Descrição: preserva o texto já gravado quando não há texto novo e reescreve o bloco de
	// observações sempre no mesmo formato, mantendo o diff estável entre execuções.
	baseDescricao := out.Descricao
	if baseDescricao == "" {
		baseDescricao = stripAutomationNotes(currentDescricao)
	}
	finalDescricao := appendAutomationNotes(baseDescricao, notes)
	if finalDescricao != "" && finalDescricao != strings.TrimSpace(currentDescricao) {
		update.Descricao = stringPtr(finalDescricao)
	}

	return update, notes
}

// stripAutomationNotes remove o bloco de observações gerado por este fluxo da descrição.
func stripAutomationNotes(descricao string) string {
	clean := strings.TrimSpace(descricao)
	if idx := strings.Index(clean, marcadorNotaAutomatica); idx >= 0 {
		clean = strings.TrimSpace(clean[:idx])
	}
	return clean
}

// appendAutomationNotes reescreve o bloco de observações sem duplicá-lo em execuções
// seguintes: como o texto é determinístico, o diff do PUT continua estável.
func appendAutomationNotes(descricao string, notes []string) string {
	base := stripAutomationNotes(descricao)
	if len(notes) == 0 {
		return base
	}

	var sb strings.Builder
	if base != "" {
		sb.WriteString(base)
		sb.WriteString("\n\n")
	}
	sb.WriteString(marcadorNotaAutomatica)
	for _, note := range notes {
		cleanNote := strings.TrimSpace(note)
		if cleanNote == "" {
			continue
		}
		sb.WriteString("\n- ")
		sb.WriteString(cleanNote)
	}
	return sb.String()
}

// IsTerminalStatus expõe a regra de encerramento do ERP (mesma semântica de
// isResolvedStatus) para que o funil possa auditar chamados já terminais sem duplicar
// a lista de marcadores.
func IsTerminalStatus(status string) bool {
	return isResolvedStatus(status)
}

// isResolvedStatus identifica status de encerramento usados pelo ERP.
func isResolvedStatus(status string) bool {
	normalized := strings.ToUpper(strings.TrimSpace(status))
	if normalized == "" {
		return false
	}
	// NAO_RESOLVIDO/Não resolvido contém "RESOLV" e não representa encerramento.
	compact := strings.NewReplacer(" ", "_", "-", "_").Replace(normalized)
	if strings.Contains(compact, "NAO_RESOLV") || strings.Contains(compact, "NÃO_RESOLV") {
		return false
	}
	for _, marker := range []string{"RESOLV", "FINALIZ", "ENCERR", "CONCLU"} {
		if strings.Contains(normalized, marker) {
			return true
		}
	}
	return false
}

// isWithinWindow informa se a data do atendimento (dataChamado) está dentro da janela alvo.
// Datas ausentes ou inválidas são tratadas como fora da janela por segurança.
func isWithinWindow(value, startDate, endDate string) bool {
	day, ok := dateOnly(value)
	if !ok {
		return false
	}
	if strings.TrimSpace(startDate) != "" && day < startDate {
		return false
	}
	if strings.TrimSpace(endDate) != "" && day > endDate {
		return false
	}
	return true
}
