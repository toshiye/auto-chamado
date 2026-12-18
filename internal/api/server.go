package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"mime"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"autochamados/internal/config"
	"autochamados/internal/storage"
)

const (
	dateLayout        = "2006-01-02"
	readHeaderTimeout = 10 * time.Second
	shutdownTimeout   = 10 * time.Second
	defaultDepartment = "Sem departamento"

	// maxRunWindowDays é o teto de segurança do gatilho manual HTTP. Janelas
	// maiores exigem confirmação explícita (?confirmar_intervalo_longo=true),
	// evitando que um clique no Kanban reprocesse meses de conversas.
	maxRunWindowDays = 31
	// confirmLongWindowParam é o parâmetro que libera janelas acima do teto.
	confirmLongWindowParam = "confirmar_intervalo_longo"
	// queryStartAlias/queryEndAlias espelham no gatilho manual os mesmos nomes de
	// campo usados no corpo JSON (data_inicio/data_fim), evitando que o Kanban
	// caia no padrão "dia corrente" só por ter mandado as datas na URL.
	// A prioridade continua sendo inicio/fim, depois os aliases, depois o corpo.
	queryStartAlias = "data_inicio"
	queryEndAlias   = "data_fim"
	// maxRunWindowDuration é a forma já convertida do teto para comparação.
	maxRunWindowDuration = maxRunWindowDays * 24 * time.Hour
	// maxRunBodyBytes limita o corpo JSON aceito pelo gatilho manual.
	maxRunBodyBytes = 4 << 10
)

// TriggerFunc dispara um ciclo completo de sincronização para a janela informada.
// O servidor HTTP o executa sempre em uma goroutine própria, portanto a função pode
// ser bloqueante e deve devolver o erro do ciclo para fins de log.
type TriggerFunc func(inicio, fim time.Time) error

// Server expõe a API HTTP consumida pelo Kanban interno (métricas e gatilho do worker).
type Server struct {
	cfg       *config.Config
	store     *storage.Store
	triggerFn TriggerFunc
	httpSrv   *http.Server

	// running evita que dois ciclos manuais sejam disparados simultaneamente.
	running atomic.Bool
}

// NewServer monta o servidor HTTP com CORS liberado e o gatilho de execução manual.
// triggerFn pode ser nil: nesse caso POST /api/worker/run responde 503.
func NewServer(cfg *config.Config, store *storage.Store, triggerFn TriggerFunc) *Server {
	port := 8080
	host := "0.0.0.0"
	if cfg != nil {
		if cfg.APIPort > 0 {
			port = cfg.APIPort
		}
		if bind := strings.TrimSpace(cfg.APIBindHost); bind != "" {
			host = bind
		}
	}

	srv := &Server{
		cfg:       cfg,
		store:     store,
		triggerFn: triggerFn,
	}

	srv.httpSrv = &http.Server{
		Addr:              fmt.Sprintf("%s:%d", host, port),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
	}

	return srv
}

// Handler devolve o mux roteado com os middlewares de CORS e de log de acesso.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /api/metrics/sla-departamentos", s.handleDepartmentSLA)
	mux.HandleFunc("GET /api/metrics/chamados/{id}/timeline", s.handleTicketTimeline)
	mux.HandleFunc("GET /api/worker/status", s.handleWorkerStatus)
	mux.HandleFunc("POST /api/worker/run", s.handleWorkerRun)

	return withCORS(s.authEnabled(), withRequestLog(mux))
}

// Start abre a porta configurada e serve as rotas em background.
// O erro de bind (porta em uso, por exemplo) é devolvido de forma síncrona.
func (s *Server) Start() error {
	listener, err := net.Listen("tcp", s.httpSrv.Addr)
	if err != nil {
		return fmt.Errorf("falha ao abrir a porta da API em %q: %w", s.httpSrv.Addr, err)
	}

	authState := "sem autenticação no disparo manual"
	if s.authEnabled() {
		authState = "token obrigatório no disparo manual"
	}
	log.Printf("[API] Servidor HTTP ativo em http://%s (%s).", s.httpSrv.Addr, authState)

	go func() {
		if err := s.httpSrv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[ERRO API] Servidor HTTP encerrado inesperadamente: %v", err)
		}
	}()

	return nil
}

// Shutdown encerra o servidor de forma graciosa, respeitando o deadline do contexto.
// Quando ctx é nil, aplica o timeout padrão de 10 segundos.
func (s *Server) Shutdown(ctx context.Context) error {
	if s.httpSrv == nil {
		return nil
	}

	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
	}

	if err := s.httpSrv.Shutdown(ctx); err != nil {
		return fmt.Errorf("falha ao encerrar o servidor HTTP da API: %w", err)
	}

	log.Println("[API] Servidor HTTP encerrado.")
	return nil
}

// Addr devolve o endereço de escuta do servidor (útil para testes e logs).
func (s *Server) Addr() string {
	if s.httpSrv == nil {
		return ""
	}
	return s.httpSrv.Addr
}

// handleHealth responde o liveness probe usado pelo Kanban/supervisor.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleDepartmentSLA agrega a SLA multi-departamento dos chamados do período,
// devolvendo médias de primeira resposta, tempo de retenção, total de chamados e
// transferências sem resposta por departamento.
func (s *Server) handleDepartmentSLA(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "armazenamento indisponível")
		return
	}

	inicio, fim, err := s.resolvePeriod(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	tickets, err := s.store.ListTicketsByPeriod(inicio, fim)
	if err != nil {
		log.Printf("[ERRO API] Falha ao listar chamados de %s a %s: %v",
			inicio.Format(dateLayout), fim.Format(dateLayout), err)
		writeError(w, http.StatusInternalServerError, "falha ao consultar os chamados do período")
		return
	}

	writeJSON(w, http.StatusOK, SLAReport{
		Inicio:        inicio.Format(dateLayout),
		Fim:           fim.Format(dateLayout),
		TotalChamados: len(tickets),
		Departamentos: aggregateDepartments(tickets),
	})
}

// handleTicketTimeline devolve a timeline de SLA de um chamado pelo ID do Chatwoot.
func (s *Server) handleTicketTimeline(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "armazenamento indisponível")
		return
	}

	rawID := strings.TrimSpace(r.PathValue("id"))
	chatwootID, err := strconv.Atoi(rawID)
	if err != nil || chatwootID <= 0 {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("id de chamado inválido (%q)", rawID))
		return
	}

	record, err := s.store.GetTicket(chatwootID)
	if err != nil {
		log.Printf("[ERRO API] Falha ao ler o chamado %d do BadgerDB: %v", chatwootID, err)
		writeError(w, http.StatusInternalServerError, "falha ao consultar o chamado")
		return
	}
	if record == nil {
		writeError(w, http.StatusNotFound, fmt.Sprintf("chamado %d não encontrado", chatwootID))
		return
	}

	timeline := record.SLATimeline
	if timeline == nil {
		timeline = []storage.DepartmentSLA{}
	}

	writeJSON(w, http.StatusOK, TicketTimeline{
		ChatwootID:  record.ChatwootID,
		ERPTicketID: record.ERPTicketID,
		CNPJ:        record.CNPJ,
		Status:      record.Status,
		SLATimeline: timeline,
	})
}

// handleWorkerStatus devolve o estado da última execução registrada no BadgerDB
// somado ao indicador de ciclo manual em andamento.
func (s *Server) handleWorkerStatus(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "armazenamento indisponível")
		return
	}

	state, err := s.store.GetSyncState()
	if err != nil {
		log.Printf("[ERRO API] Falha ao ler o estado de sincronização: %v", err)
		writeError(w, http.StatusInternalServerError, "falha ao consultar o estado do worker")
		return
	}

	resp := WorkerStatus{Running: s.running.Load()}
	if state != nil {
		resp.SyncState = *state
	} else {
		resp.SyncState.LastStatus = "NUNCA_EXECUTADO"
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleWorkerRun dispara o ciclo de sincronização de forma assíncrona para a
// janela informada (query opcional inicio/fim — ou os aliases data_inicio/data_fim
// — e/ou corpo JSON com data_inicio e data_fim). Sem datas, processa apenas o dia
// corrente: default_start_date é piso de histórico e nunca inicia um ciclo aqui.
// Janelas acima de maxRunWindowDays exigem confirmação explícita, portanto nenhum
// clique no Kanban consegue reprocessar meses de conversas por acidente.
func (s *Server) handleWorkerRun(w http.ResponseWriter, r *http.Request) {
	if s.triggerFn == nil {
		writeError(w, http.StatusServiceUnavailable, "gatilho de execução não configurado")
		return
	}

	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="autochamados"`)
		writeError(w, http.StatusUnauthorized, "token de autenticação ausente ou inválido")
		return
	}

	inicio, fim, origem, err := s.resolveRunWindow(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if !s.running.CompareAndSwap(false, true) {
		writeError(w, http.StatusConflict, "um ciclo de sincronização já está em andamento")
		return
	}

	trigger := s.triggerFn
	go func() {
		// A ordem dos defers garante o recover do pânico e, em seguida, a liberação da trava.
		defer s.running.Store(false)
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Printf("[ERRO API] Pânico durante o ciclo manual: %v", recovered)
			}
		}()

		log.Printf("[API] Ciclo manual disparado via HTTP (%s) para a janela %s até %s.",
			origem, inicio.Format(dateLayout), fim.Format(dateLayout))

		if err := trigger(inicio, fim); err != nil {
			log.Printf("[ERRO API] Ciclo manual disparado via HTTP falhou: %v", err)
		}
	}()

	writeJSON(w, http.StatusAccepted, WorkerRunResponse{
		Status: "INICIADO",
		Origem: origem,
		Inicio: inicio.Format(dateLayout),
		Fim:    fim.Format(dateLayout),
	})
}

// SLAReport consolida as métricas de SLA multi-departamento de uma janela.
type SLAReport struct {
	Inicio        string                 `json:"inicio"`
	Fim           string                 `json:"fim"`
	TotalChamados int                    `json:"total_chamados"`
	Departamentos []DepartmentSLAMetrics `json:"departamentos"`
}

// DepartmentSLAMetrics traz as médias de atendimento consolidadas por departamento.
// As médias ignoram as passagens sem resposta registrada (FirstResponseSecs == 0).
type DepartmentSLAMetrics struct {
	Department         string  `json:"department"`
	FirstResponseSecs  float64 `json:"first_response_secs"`
	RetentionSecs      float64 `json:"retention_secs"`
	TotalTickets       int     `json:"total_tickets"`
	TransferredNoReply int     `json:"transferred_no_reply"`
}

// TicketTimeline é a resposta da timeline de SLA de um chamado específico.
type TicketTimeline struct {
	ChatwootID  int                     `json:"chatwoot_id"`
	ERPTicketID int                     `json:"erp_ticket_id"`
	CNPJ        string                  `json:"cnpj"`
	Status      string                  `json:"status"`
	SLATimeline []storage.DepartmentSLA `json:"sla_timeline"`
}

// WorkerStatus espelha o SyncState do BadgerDB e acrescenta o indicador de execução.
type WorkerStatus struct {
	storage.SyncState
	Running bool `json:"running"`
}

// WorkerRunResponse confirma o disparo assíncrono do ciclo manual.
// Origem documenta como a janela foi resolvida ("padrao-dia-corrente" quando as
// datas foram omitidas, "explicito" quando vieram na query string — inicio/fim ou
// os aliases data_inicio/data_fim — ou no corpo JSON com data_inicio e data_fim,
// "inicio-informado"/"fim-informado" quando apenas um dos lados foi enviado).
type WorkerRunResponse struct {
	Status string `json:"status"`
	Origem string `json:"origem"`
	Inicio string `json:"inicio"`
	Fim    string `json:"fim"`
}

// runWindowRequest é o corpo JSON opcional aceito por POST /api/worker/run.
// As datas usam os mesmos nomes do restante da API interna (data_inicio/data_fim)
// e têm prioridade MENOR que os query params inicio/fim.
type runWindowRequest struct {
	DataInicio string    `json:"data_inicio"`
	DataFim    string    `json:"data_fim"`
	Confirmar  *jsonBool `json:"confirmar_intervalo_longo"`
}

// jsonBool aceita true/false, 1/0 e as formas textuais usuais de verdadeiro,
// evitando 400 quando o Kanban envia o sinalizador como string ou número.
type jsonBool bool

func (b *jsonBool) UnmarshalJSON(raw []byte) error {
	value := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	switch strings.ToLower(value) {
	case "1", "true", "sim", "yes", "y", "on":
		*b = true
	case "0", "false", "nao", "não", "no", "n", "off", "null", "":
		*b = false
	default:
		return fmt.Errorf("valor booleano inválido (%q)", value)
	}
	return nil
}

// errorResponse padroniza as falhas da API no formato {"erro": "..."}.
type errorResponse struct {
	Erro string `json:"erro"`
}

// departmentAccumulator acumula os valores brutos antes do cálculo das médias.
type departmentAccumulator struct {
	firstResponseTotal int64
	firstResponseCount int64
	retentionTotal     int64
	retentionCount     int64
	transferredNoReply int
	chatwootIDs        map[int]struct{}
}

// resolvePeriod interpreta os parâmetros inicio/fim (YYYY-MM-DD) das rotas de
// leitura (métricas). Sem datas, usa default_start_date como piso de histórico e
// o dia atual como fim. É seguro porque apenas lê o BadgerDB.
func (s *Server) resolvePeriod(r *http.Request) (time.Time, time.Time, error) {
	now := time.Now().In(config.BrLocation)
	query := r.URL.Query()

	inicioStr := strings.TrimSpace(query.Get("inicio"))
	fimStr := strings.TrimSpace(query.Get("fim"))

	if inicioStr == "" && s.cfg != nil {
		inicioStr = strings.TrimSpace(s.cfg.DefaultStartDate)
	}
	if inicioStr == "" {
		inicioStr = now.Format(dateLayout)
	}
	if fimStr == "" {
		fimStr = now.Format(dateLayout)
	}

	return parsePeriod(inicioStr, fimStr)
}

// resolveRunWindow calcula a janela do gatilho manual (POST /api/worker/run).
// Diferente de resolvePeriod, NUNCA usa default_start_date como data inicial:
// omitir as datas dispara somente o dia corrente, evitando reprocessamento
// acidental de meses inteiros de conversas (custo de LLM + escrita no ERP).
//
// As datas podem vir da query string (inicio/fim ou os aliases data_inicio/data_fim)
// ou do corpo JSON (data_inicio/data_fim) quando o corpo é um objeto JSON.
// A prioridade é explícita: cada data da query string vence a equivalente do corpo,
// e o corpo só é consultado para a data que faltou na query.
// O terceiro retorno indica a origem da janela para log/resposta.
func (s *Server) resolveRunWindow(r *http.Request) (time.Time, time.Time, string, error) {
	now := time.Now().In(config.BrLocation)
	query := r.URL.Query()

	body, err := readRunWindowBody(r)
	if err != nil {
		return time.Time{}, time.Time{}, "", err
	}

	inicioStr := firstNonEmpty(query.Get("inicio"), query.Get(queryStartAlias))
	if inicioStr == "" {
		inicioStr = strings.TrimSpace(body.DataInicio)
	}
	fimStr := firstNonEmpty(query.Get("fim"), query.Get(queryEndAlias))
	if fimStr == "" {
		fimStr = strings.TrimSpace(body.DataFim)
	}
	origem := "explicito"

	switch {
	case inicioStr == "" && fimStr == "":
		origem = "padrao-dia-corrente"
		inicioStr = now.Format(dateLayout)
		fimStr = now.Format(dateLayout)
	case inicioStr == "":
		origem = "fim-informado"
		inicioStr = fimStr
	case fimStr == "":
		origem = "inicio-informado"
		fimStr = inicioStr
	}

	inicio, fim, err := parsePeriod(inicioStr, fimStr)
	if err != nil {
		return time.Time{}, time.Time{}, "", err
	}

	// Confirmação de janela longa: a query string tem prioridade e o corpo JSON
	// (confirmar_intervalo_longo) só é considerado quando o parâmetro está ausente.
	confirmado := false
	if raw := strings.TrimSpace(query.Get(confirmLongWindowParam)); raw != "" {
		confirmado = parseBoolParam(raw)
	} else if body.Confirmar != nil {
		confirmado = bool(*body.Confirmar)
	}

	// Cinto de segurança: janelas acima do teto exigem confirmação explícita
	// (?confirmar_intervalo_longo=true), impedindo reprocessamento massivo por engano.
	if fim.Sub(inicio) > maxRunWindowDuration && !confirmado {
		return time.Time{}, time.Time{}, "", fmt.Errorf(
			"janela solicitada (%s a %s) excede %d dias; repita com %s=true para confirmar o reprocessamento",
			inicio.Format(dateLayout), fim.Format(dateLayout), maxRunWindowDays, confirmLongWindowParam)
	}

	return inicio, fim, origem, nil
}

// readRunWindowBody lê o corpo JSON opcional do gatilho manual. O corpo é
// interpretado quando o Content-Type é JSON ou quando o payload é visivelmente um
// objeto JSON (Kanban enviando fetch/axios sem Content-Type). Corpos vazios,
// form-encoded e outros formatos são ignorados (a janela vem só da query),
// mantendo a compatibilidade com o disparo antigo via URL.
func readRunWindowBody(r *http.Request) (runWindowRequest, error) {
	var body runWindowRequest

	if r == nil || r.Body == nil {
		return body, nil
	}

	jsonHeader := isJSONContentType(r.Header.Get("Content-Type"))

	// Lê no máximo o limite + 1 byte: o excedente só é erro quando o corpo é JSON.
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRunBodyBytes+1))
	if err != nil {
		if !jsonHeader {
			return runWindowRequest{}, nil
		}
		return runWindowRequest{}, fmt.Errorf("falha ao ler o corpo da requisição: %w", err)
	}

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return runWindowRequest{}, nil
	}

	// Sem Content-Type JSON, só vale a pena interpretar quando começa com "{".
	if !jsonHeader && !strings.HasPrefix(trimmed, "{") {
		return runWindowRequest{}, nil
	}

	if len(raw) > maxRunBodyBytes {
		return runWindowRequest{}, fmt.Errorf("corpo da requisição excede o limite de %d bytes", maxRunBodyBytes)
	}

	if err := json.Unmarshal([]byte(trimmed), &body); err != nil {
		return runWindowRequest{}, fmt.Errorf("corpo JSON inválido: %w", err)
	}

	return body, nil
}

// firstNonEmpty devolve o primeiro valor não vazio (após trim) da lista,
// permitindo aceitar query params históricos e seus aliases sem perder prioridade.
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// isJSONContentType reconhece application/json e variantes +json.
func isJSONContentType(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}

	mediaType := trimmed
	if parsed, _, err := mime.ParseMediaType(trimmed); err == nil {
		mediaType = parsed
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))

	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}

// parsePeriod converte duas datas YYYY-MM-DD em uma janela fechada no fuso brasileiro
// (início às 00:00:00 e fim às 23:59:59.999999999).
func parsePeriod(inicioStr, fimStr string) (time.Time, time.Time, error) {
	inicioParsed, err := time.ParseInLocation(dateLayout, inicioStr, config.BrLocation)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("parâmetro inicio inválido (%q), use YYYY-MM-DD", inicioStr)
	}

	fimParsed, err := time.ParseInLocation(dateLayout, fimStr, config.BrLocation)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("parâmetro fim inválido (%q), use YYYY-MM-DD", fimStr)
	}

	if fimParsed.Before(inicioParsed) {
		return time.Time{}, time.Time{}, fmt.Errorf("parâmetro fim (%s) anterior ao inicio (%s)", fimStr, inicioStr)
	}

	inicio := time.Date(inicioParsed.Year(), inicioParsed.Month(), inicioParsed.Day(), 0, 0, 0, 0, config.BrLocation)
	fim := time.Date(fimParsed.Year(), fimParsed.Month(), fimParsed.Day(), 23, 59, 59, int(time.Second-time.Nanosecond), config.BrLocation)

	return inicio, fim, nil
}

// parseBoolParam aceita as formas usuais de verdadeiro vindas da query string.
func parseBoolParam(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "sim", "yes", "y", "on":
		return true
	default:
		return false
	}
}

// aggregateDepartments consolida as timelines de todos os chamados do período em
// médias por departamento, ordenadas por volume de chamados (descendente).
func aggregateDepartments(tickets []storage.TicketRecord) []DepartmentSLAMetrics {
	accumulators := make(map[string]*departmentAccumulator)

	for _, ticket := range tickets {
		for _, entry := range ticket.SLATimeline {
			department := strings.TrimSpace(entry.Department)
			if department == "" {
				department = defaultDepartment
			}

			acc, ok := accumulators[department]
			if !ok {
				acc = &departmentAccumulator{chatwootIDs: make(map[int]struct{})}
				accumulators[department] = acc
			}

			acc.chatwootIDs[ticket.ChatwootID] = struct{}{}

			if entry.FirstResponseSecs > 0 {
				acc.firstResponseTotal += entry.FirstResponseSecs
				acc.firstResponseCount++
			}
			if entry.RetentionSecs > 0 {
				acc.retentionTotal += entry.RetentionSecs
				acc.retentionCount++
			}
			if entry.TransferredNoReply {
				acc.transferredNoReply++
			}
		}
	}

	metrics := make([]DepartmentSLAMetrics, 0, len(accumulators))
	for department, acc := range accumulators {
		metrics = append(metrics, DepartmentSLAMetrics{
			Department:         department,
			FirstResponseSecs:  averageSeconds(acc.firstResponseTotal, acc.firstResponseCount),
			RetentionSecs:      averageSeconds(acc.retentionTotal, acc.retentionCount),
			TotalTickets:       len(acc.chatwootIDs),
			TransferredNoReply: acc.transferredNoReply,
		})
	}

	sort.Slice(metrics, func(i, j int) bool {
		if metrics[i].TotalTickets == metrics[j].TotalTickets {
			return metrics[i].Department < metrics[j].Department
		}
		return metrics[i].TotalTickets > metrics[j].TotalTickets
	})

	return metrics
}

// averageSeconds calcula a média arredondada em uma casa decimal (0 sem amostras).
func averageSeconds(total, count int64) float64 {
	if count <= 0 {
		return 0
	}
	return math.Round((float64(total)/float64(count))*10) / 10
}

// authEnabled indica se a API exige token no disparo manual.
func (s *Server) authEnabled() bool {
	return s.cfg != nil && strings.TrimSpace(s.cfg.APIToken) != ""
}

// authorized valida o token opcional da API. Sem api_token configurado, mantém o
// comportamento legado (sem autenticação) para não quebrar o Kanban existente.
func (s *Server) authorized(r *http.Request) bool {
	if !s.authEnabled() {
		return true
	}
	token := strings.TrimSpace(s.cfg.APIToken)
	provided := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(provided) >= 7 && strings.EqualFold(provided[:7], "bearer ") {
		provided = strings.TrimSpace(provided[7:])
	}
	if provided == "" {
		provided = strings.TrimSpace(r.Header.Get("X-Api-Token"))
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(token)) == 1
}

// withCORS libera o acesso do Kanban interno a partir de qualquer origem,
// inclusive respondendo os preflights OPTIONS antes de chegar ao mux (que só
// declara GET/POST e devolveria 405 para OPTIONS). Quando restrict=true (token
// configurado), não ecoa cabeçalhos arbitrários: apenas o conjunto necessário.
func withCORS(restrict bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("Access-Control-Allow-Origin", "*")
		header.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		header.Set("Access-Control-Expose-Headers", "Content-Length, Content-Type")
		header.Set("Access-Control-Max-Age", "86400")
		header.Add("Vary", "Access-Control-Request-Method")
		header.Add("Vary", "Access-Control-Request-Headers")

		if restrict {
			header.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Api-Token, X-Requested-With")
		} else if requested := strings.TrimSpace(r.Header.Get("Access-Control-Request-Headers")); requested != "" {
			header.Set("Access-Control-Allow-Headers", requested)
		} else {
			header.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Requested-With")
		}

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// statusRecorder captura o código HTTP devolvido para o log de acesso.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// withRequestLog registra método, rota, status e duração de cada requisição.
func withRequestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(recorder, r)

		log.Printf("[API] %s %s -> %d (%v)", r.Method, r.URL.Path, recorder.status,
			time.Since(start).Round(time.Millisecond))
	})
}

// writeJSON serializa o payload com o status HTTP informado.
func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)

	if payload == nil {
		return
	}

	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("[ERRO API] Falha ao serializar a resposta JSON: %v", err)
	}
}

// writeError devolve a falha padronizada da API.
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, errorResponse{Erro: message})
}
