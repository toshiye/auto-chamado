package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Config struct {
	ChatwootURL       string `json:"chatwoot_url"`
	ChatwootToken     string `json:"chatwoot_token"`
	ChatwootAccountID int    `json:"chatwoot_account_id"`
	ChatwootTeamID    int    `json:"chatwoot_team_id"` // 0 = Puxa conversas de TODOS os times do usuário

	LLMAPIURL string `json:"llm_api_url"`
	LLMAPIKey string `json:"llm_api_key"`
	LLMModel  string `json:"llm_model"`

	InternalBaseURL  string `json:"internal_base_url"`
	InternalUsername string `json:"internal_username"`
	InternalPassword string `json:"internal_password"`

	DataInicio string `json:"data_inicio"` // Formato YYYY-MM-DD
	DataFim    string `json:"data_fim"`    // Formato YYYY-MM-DD
}

type ChatwootListResponse struct {
	Data struct {
		Payload []Conversation `json:"payload"`
	} `json:"data"`
}

type ConversationMeta struct {
	Assignee struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"assignee"`
	Sender struct {
		Name                 string `json:"name"`
		AdditionalAttributes struct {
			Description string `json:"description"`
		} `json:"additional_attributes"`
	} `json:"sender"`
	Contact struct {
		Name string `json:"name"`
	} `json:"contact"`
}

type Conversation struct {
	ID        int              `json:"id"`
	Status    string           `json:"status"`
	CreatedAt int64            `json:"created_at"`
	UpdatedAt float64          `json:"updated_at"`
	Meta      ConversationMeta `json:"meta"`
}

type MessageSender struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"` // "user", "agent_bot", "contact"
}

type Message struct {
	ID          int           `json:"id"`
	Content     string        `json:"content"`
	MessageType int           `json:"message_type"` // 0 = cliente, 1 = atendente/bot, 2 = sistema
	CreatedAt   int64         `json:"created_at"`
	Sender      MessageSender `json:"sender"`
}

type ChatwootMessagesResponse struct {
	Payload []Message `json:"payload"`
}

type MotivoItem struct {
	ID        int           `json:"id"`
	Descricao string        `json:"descricao"`
	Assuntos  []AssuntoItem `json:"assuntos"`
}

type AssuntoItem struct {
	Descricao  string `json:"descricao"`
	Prioridade string `json:"prioridade"`
}

type InternalPageResponse struct {
	Items []struct {
		ID           int     `json:"id"`
		DataChamado  string  `json:"dataChamado"`
		LinkWhatsapp *string `json:"linkWhatsapp"`
	} `json:"items"`
	TotalPaginas int `json:"totalPaginas"`
}

type InternalClientItem struct {
	CodigoCli string `json:"codigoCli"`
	NomeCli   string `json:"nomeCli"`
}

type LLMOutput struct {
	NomePessoaAtendida string              `json:"nomePessoaAtendida"`
	Descricao          string              `json:"descricao"`
	Motivo             string              `json:"motivo"`
	Motivos            []string            `json:"motivos"`
	Assuntos           map[string][]string `json:"assuntos"`
	Rede               string              `json:"rede"`
}

type OpenAIRequest struct {
	Model          string          `json:"model"`
	Messages       []OpenAIMessage `json:"messages"`
	ResponseFormat *ResponseFormat `json:"response_format,omitempty"`
}

type ResponseFormat struct {
	Type string `json:"type"`
}

type OpenAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type OpenAIResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

type InternalTicketPayload struct {
	ClienteSemCadastro bool        `json:"clienteSemCadastro"`
	CodigoCliente      string      `json:"codigoCliente"`
	Cnpj               *string     `json:"cnpj"`
	NomePessoaAtendida string      `json:"nomePessoaAtendida"`
	DataAtendimento    string      `json:"dataAtendimento"`
	DataChamado        string      `json:"dataChamado"`
	HoraChamado        string      `json:"horaChamado"`
	DataInicioEfetivo  string      `json:"dataInicioEfetivo"`
	HoraInicioEfetivo  string      `json:"horaInicioEfetivo"`
	DataFinalizacao    string      `json:"dataFinalizacao"`
	HoraFinalizacao    string      `json:"horaFinalizacao"`
	Motivo             string      `json:"motivo"`
	Motivos            []string    `json:"motivos"`
	Assuntos           interface{} `json:"assuntos"`
	Descricao          string      `json:"descricao"`
	LinkWhatsapp       string      `json:"linkWhatsapp"`
	Status             string      `json:"status"`
	LojaEhRede         bool        `json:"lojaEhRede"`
	Rede               *string     `json:"rede"`
}

type Store struct {
	filepath string
	mu       sync.Mutex
	IDs      map[int]bool
}

type InitialInteractionInfo struct {
	HasPreviousAgent bool
	FirstAgentName   string
	FirstAgentTime   string
}

type CycleTimestamps struct {
	HoraChamado       time.Time
	HoraInicioEfetivo time.Time
}

func NewStore(filepath string) (*Store, error) {
	store := &Store{
		filepath: filepath,
		IDs:      make(map[int]bool),
	}
	if file, err := os.ReadFile(filepath); err == nil {
		var raw struct {
			ProcessedIDs []int `json:"processed_ids"`
		}
		if err := json.Unmarshal(file, &raw); err == nil {
			for _, id := range raw.ProcessedIDs {
				store.IDs[id] = true
			}
		}
	}
	return store, nil
}

func (s *Store) Contains(id int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.IDs[id]
}

func (s *Store) Add(id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.IDs[id] = true

	var idList []int
	for k := range s.IDs {
		idList = append(idList, k)
	}

	raw := struct {
		ProcessedIDs []int `json:"processed_ids"`
	}{
		ProcessedIDs: idList,
	}

	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(s.filepath, data, 0644)
}

var (
	cnpjPattern       = regexp.MustCompile(`(?:\d{2}\.?\d{3}\.?\d{3}/?\d{4}-?\d{2}|\b\d{14}\b)`)
	chatwootIDFromURL = regexp.MustCompile(`/conversations/(\d+)`)
	brTz              *time.Location
)

func init() {
	var err error
	brTz, err = time.LoadLocation("America/Sao_Paulo")
	if err != nil {
		brTz = time.FixedZone("BRT", -3*3600)
	}
}

func formatCNPJ(cnpj string) string {
	reNonDigits := regexp.MustCompile(`\D`)
	clean := reNonDigits.ReplaceAllString(cnpj, "")
	if len(clean) != 14 {
		return cnpj
	}
	return fmt.Sprintf("%s.%s.%s/%s-%s", clean[0:2], clean[2:5], clean[5:8], clean[8:12], clean[12:14])
}

func logUnregisteredCNPJ(filepath string, conversationID int, cnpj string, chatwootURL string) error {
	f, err := os.OpenFile(filepath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer f.Close()

	timestamp := time.Now().In(brTz).Format("2006-01-02 15:04:05")
	entry := fmt.Sprintf("[%s] Chamado ID: %d | CNPJ: %s | Link: %s\n", timestamp, conversationID, formatCNPJ(cnpj), chatwootURL)

	_, err = f.WriteString(entry)
	return err
}

func extractCNPJ(conv Conversation, messages []Message) (string, bool) {
	reNonDigits := regexp.MustCompile(`\D`)

	for _, msg := range messages {
		if msg.MessageType == 2 || strings.TrimSpace(msg.Content) == "" {
			continue
		}

		matches := cnpjPattern.FindAllString(msg.Content, -1)
		for _, match := range matches {
			cleaned := reNonDigits.ReplaceAllString(match, "")
			if len(cleaned) == 14 {
				return cleaned, true
			}
		}

		cleanedContent := reNonDigits.ReplaceAllString(msg.Content, "")
		if len(cleanedContent) == 14 {
			return cleanedContent, true
		}
	}

	if desc := conv.Meta.Sender.AdditionalAttributes.Description; desc != "" {
		matches := cnpjPattern.FindAllString(desc, -1)
		for _, match := range matches {
			cleaned := reNonDigits.ReplaceAllString(match, "")
			if len(cleaned) == 14 {
				return cleaned, true
			}
		}

		cleanedDesc := reNonDigits.ReplaceAllString(desc, "")
		if len(cleanedDesc) == 14 {
			return cleanedDesc, true
		}
	}

	return "", false
}

func sortMessagesAscending(messages []Message) {
	sort.Slice(messages, func(i, j int) bool {
		return messages[i].CreatedAt < messages[j].CreatedAt
	})
}

func resolveCustomerNameFinal(llmName string, conv Conversation) string {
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
		return strings.Title(strings.ToLower(cleaned))
	}

	if name := strings.TrimSpace(conv.Meta.Contact.Name); name != "" && !strings.Contains(strings.ToLower(name), "drogarias") {
		return name
	}

	if name := strings.TrimSpace(conv.Meta.Sender.Name); name != "" {
		return name
	}

	return "Cliente"
}

func calculateActiveCycleTimestamps(conv Conversation, messages []Message) (CycleTimestamps, InitialInteractionInfo) {
	sortMessagesAscending(messages)

	assigneeID := conv.Meta.Assignee.ID
	var info InitialInteractionInfo
	var result CycleTimestamps

	if len(messages) == 0 {
		t := time.Unix(conv.CreatedAt, 0).In(brTz)
		return CycleTimestamps{HoraChamado: t, HoraInicioEfetivo: t}, info
	}

	// 1. Localiza a PRIMEIRA mensagem do Atendente Final que encerrou a conversa
	var firstAssigneeMsgIdx = -1
	for i, msg := range messages {
		if msg.MessageType == 1 && msg.Sender.Type == "user" && (assigneeID == 0 || msg.Sender.ID == assigneeID) {
			firstAssigneeMsgIdx = i
			break
		}
	}

	// Se o atendente final não tiver enviado mensagem, assume a criação da conversa
	if firstAssigneeMsgIdx == -1 {
		t := time.Unix(conv.CreatedAt, 0).In(brTz)
		return CycleTimestamps{HoraChamado: t, HoraInicioEfetivo: t}, info
	}

	firstAssigneeMsg := &messages[firstAssigneeMsgIdx]
	hEfetivo := time.Unix(firstAssigneeMsg.CreatedAt, 0).In(brTz)

	// 2. Retrocede a partir da 1ª resposta do atendente final para pegar a mensagem do cliente
	// QUE CAUSOU essa interação (ignorando mensagens de reabertura antigas)
	var clientMsgBeforeAssignee *Message
	for i := firstAssigneeMsgIdx - 1; i >= 0; i-- {
		msg := &messages[i]

		if msg.MessageType == 0 && strings.TrimSpace(msg.Content) != "" {
			clientMsgBeforeAssignee = msg
			break
		}
	}

	var hChamado time.Time
	if clientMsgBeforeAssignee != nil {
		hChamado = time.Unix(clientMsgBeforeAssignee.CreatedAt, 0).In(brTz)
	} else {
		// Se o atendente abordou sem mensagem anterior imediata do cliente, chamado = início efetivo
		hChamado = hEfetivo
	}

	// Trava de segurança: Início Efetivo NUNCA pode ser menor que a Hora do Chamado
	if hEfetivo.Before(hChamado) {
		hEfetivo = hChamado
	}

	// 3. Mapeia se a conversa passou por outro humano antes de chegar no atendente final
	var firstHumanGlobal *Message
	for _, msg := range messages {
		if msg.MessageType == 1 && msg.Sender.Type == "user" {
			firstHumanGlobal = &msg
			break
		}
	}

	if firstHumanGlobal != nil && firstHumanGlobal.Sender.ID != 0 && assigneeID != 0 && firstHumanGlobal.Sender.ID != assigneeID {
		firstTime := time.Unix(firstHumanGlobal.CreatedAt, 0).In(brTz)
		info.HasPreviousAgent = true
		info.FirstAgentName = firstHumanGlobal.Sender.Name
		info.FirstAgentTime = firstTime.Format("15:04")
	}

	result.HoraChamado = hChamado
	result.HoraInicioEfetivo = hEfetivo

	return result, info
}

func fetchClientCodeByCNPJ(client *http.Client, cfg Config, cnpj string) (string, bool) {
	url := fmt.Sprintf("%s/api/clientes?cnpj=%s", cfg.InternalBaseURL, cnpj)
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		log.Printf("[AVISO CLIENTE] Erro HTTP ao buscar CNPJ %s: %v", cnpj, err)
		return "", false
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		log.Printf("[AVISO CLIENTE] CNPJ %s não encontrado no cadastro interno (HTTP %d)", cnpj, resp.StatusCode)
		return "", false
	}

	var clientes []InternalClientItem
	if err := json.NewDecoder(resp.Body).Decode(&clientes); err != nil {
		log.Printf("[AVISO CLIENTE] Erro ao parsear JSON de clientes para CNPJ %s: %v", cnpj, err)
		return "", false
	}

	if len(clientes) == 0 || clientes[0].CodigoCli == "" {
		log.Printf("[AVISO CLIENTE] Retorno vazio para o CNPJ %s no cadastro interno", cnpj)
		return "", false
	}

	return clientes[0].CodigoCli, true
}

func main() {
	configFile, err := os.ReadFile("config.json")
	if err != nil {
		log.Fatalf("Erro ao carregar config.json: %v", err)
	}
	var cfg Config
	if err := json.Unmarshal(configFile, &cfg); err != nil {
		log.Fatalf("Erro ao ler JSON de configuracao: %v", err)
	}

	store, err := NewStore("processed.json")
	if err != nil {
		log.Fatalf("Erro ao carregar processed.json: %v", err)
	}

	if cfg.DataInicio == "" {
		cfg.DataInicio = time.Now().In(brTz).Format("2006-01-02")
	}
	if cfg.DataFim == "" {
		cfg.DataFim = time.Now().In(brTz).Format("2006-01-02")
	}

	tInicio, err := time.ParseInLocation("2006-01-02", cfg.DataInicio, brTz)
	if err != nil {
		log.Fatalf("Formato inválido para data_inicio (use YYYY-MM-DD): %v", err)
	}

	tFim, err := time.ParseInLocation("2006-01-02", cfg.DataFim, brTz)
	if err != nil {
		log.Fatalf("Formato inválido para data_fim (use YYYY-MM-DD): %v", err)
	}
	tFim = tFim.Add(23*time.Hour + 59*time.Minute + 59*time.Second)

	jar, err := cookiejar.New(nil)
	if err != nil {
		log.Fatalf("Erro ao criar gerenciador de cookies: %v", err)
	}

	httpClient := &http.Client{
		Timeout: 45 * time.Second,
		Jar:     jar,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}

	log.Println("=== MODO PRODUÇÃO ATIVADO ===")
	log.Printf("Janela de Operação Definida: De %s 00:00:00 até %s 23:59:59\n", cfg.DataInicio, cfg.DataFim)

	log.Println("1. Autenticando no sistema interno...")
	if err := loginInternalSystem(httpClient, cfg); err != nil {
		log.Printf("Aviso: Falha no login do sistema interno (%v).", err)
	} else {
		log.Println("✔ Login efetuado com sucesso!")
	}

	log.Println("2. Varrendo sistema interno para alimentar o processed.json no período...")
	sincronizados, err := syncInternalRange(httpClient, cfg, store, cfg.DataInicio, cfg.DataFim)
	if err == nil {
		log.Printf("✔ Sincronização concluída! %d chamados da janela já mapeados e salvos no processed.json.", sincronizados)
	} else {
		log.Printf("Aviso: Falha na sincronização inicial da API interna (%v).", err)
	}

	log.Println("3. Coletando motivos e assuntos do sistema interno...")
	motivos, err := fetchInternalMotivos(httpClient, cfg)
	if err != nil {
		log.Printf("Aviso: Não foi possível obter motivos (%v).", err)
	}

	log.Println("4. Coletando lista de redes do sistema interno...")
	redes, err := fetchInternalRedes(httpClient, cfg)
	if err != nil {
		log.Printf("Aviso: Não foi possível obter redes (%v).", err)
	}

	log.Println("5. Buscando conversas resolvidas no Chatwoot...")
	conversas, err := fetchChatwootConversations(httpClient, cfg, tInicio, tFim)
	if err != nil {
		log.Fatalf("Falha ao consultar Chatwoot API: %v", err)
	}

	log.Printf("Analisando lote de %d conversas resolvidas no período...\n", len(conversas))

	totalCadastrados := 0

	for i, conv := range conversas {
		log.Printf("\n--- [%d/%d] Analisando Conversa ID: %d ---", i+1, len(conversas), conv.ID)

		if store.Contains(conv.ID) {
			log.Printf("[IGNORADO] Conversa ID %d já cadastrada (no processed.json ou na API).", conv.ID)
			continue
		}

		messages, err := fetchMessages(httpClient, cfg, conv.ID)
		if err != nil {
			log.Printf("[ERRO] Falha ao carregar mensagens da conversa %d: %v", conv.ID, err)
			continue
		}

		cnpj, found := extractCNPJ(conv, messages)
		if !found {
			log.Printf("[IGNORADO] Conversa %d sem CNPJ identificado.", conv.ID)
			continue
		}

		codigoCliente, clienteEncontrado := fetchClientCodeByCNPJ(httpClient, cfg, cnpj)
		linkWhatsapp := fmt.Sprintf("%s/app/accounts/%d/team/%d/conversations/%d", cfg.ChatwootURL, cfg.ChatwootAccountID, cfg.ChatwootTeamID, conv.ID)

		if !clienteEncontrado {
			log.Printf("[REGISTRO MANUAL] CNPJ %s não cadastrado no sistema interno. Salvando em 'cnpj_nao_cadastrado.txt' e pulando cadastro...", cnpj)
			if err := logUnregisteredCNPJ("cnpj_nao_cadastrado.txt", conv.ID, cnpj, linkWhatsapp); err != nil {
				log.Printf("[ERRO ARQUIVO] Falha ao registrar CNPJ no arquivo de apoio: %v", err)
			}
			continue
		}

		log.Printf("[CLIENTE] CNPJ %s associado ao Código de Cliente: %s", cnpj, codigoCliente)
		log.Printf("[SUCESSO] CNPJ %s localizado na conversa %d. Gerando resumo via LLM...", cnpj, conv.ID)

		timestamps, interactionInfo := calculateActiveCycleTimestamps(conv, messages)

		llmOut, err := generateLLMDataWithRetry(httpClient, cfg, messages, motivos, redes, interactionInfo)
		if err != nil {
			log.Printf("[ERRO LLM] Falha ao gerar payload via IA para conversa %d: %v", conv.ID, err)
			continue
		}

		ticketPayload := buildTicketPayload(conv, messages, cnpj, codigoCliente, llmOut, timestamps, cfg)
		logPayload(conv.ID, ticketPayload)

		log.Printf("[POST] Enviando chamado ID %d para a API interna...", conv.ID)
		err = postInternalTicket(httpClient, cfg, ticketPayload)
		if err != nil {
			log.Printf("[ERRO POST] Falha ao cadastrar chamado %d na API interna: %v", conv.ID, err)
			continue
		}

		if err := store.Add(conv.ID); err != nil {
			log.Printf("[AVISO STORE] Falha ao gravar ID %d no processed.json: %v", conv.ID, err)
		} else {
			log.Printf("✔ [SUCESSO PRODUÇÃO] Chamado %d cadastrado com sucesso no sistema interno e salvo no processed.json!", conv.ID)
		}

		totalCadastrados++

		time.Sleep(3 * time.Second)
	}

	log.Printf("\n=== PROCESSO DE PRODUÇÃO CONCLUÍDO (%d Chamados Cadastrados) ===", totalCadastrados)
}

func syncInternalRange(client *http.Client, cfg Config, store *Store, dataInicio, dataFim string) (int, error) {
	pagina := 1
	novosSincronizados := 0

	for {
		url := fmt.Sprintf("%s/api/atendimentos/pagina?escopo=todos&pagina=%d&tamanhoPagina=50", cfg.InternalBaseURL, pagina)
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return novosSincronizados, err
		}

		if resp.StatusCode != 200 {
			resp.Body.Close()
			return novosSincronizados, fmt.Errorf("status %d", resp.StatusCode)
		}

		var pageResp InternalPageResponse
		err = json.NewDecoder(resp.Body).Decode(&pageResp)
		resp.Body.Close()
		if err != nil {
			return novosSincronizados, err
		}

		if len(pageResp.Items) == 0 {
			break
		}

		passouDaJanela := false
		for _, item := range pageResp.Items {
			if item.DataChamado < dataInicio {
				passouDaJanela = true
				continue
			}

			if item.DataChamado >= dataInicio && item.DataChamado <= dataFim {
				if item.LinkWhatsapp != nil && *item.LinkWhatsapp != "" {
					matches := chatwootIDFromURL.FindStringSubmatch(*item.LinkWhatsapp)
					if len(matches) > 1 {
						if id, err := strconv.Atoi(matches[1]); err == nil {
							if !store.Contains(id) {
								store.Add(id)
								novosSincronizados++
							}
						}
					}
				}
			}
		}

		if passouDaJanela || pagina >= pageResp.TotalPaginas {
			break
		}
		pagina++
	}

	return novosSincronizados, nil
}

func fetchChatwootConversations(client *http.Client, cfg Config, tInicio, tFim time.Time) ([]Conversation, error) {
	var conversasValidas []Conversation
	pagina := 1
	maxPaginas := 200

	log.Printf("Buscando conversas no Chatwoot para a janela: %s até %s...",
		tInicio.Format("2006-01-02 15:04:05"), tFim.Format("2006-01-02 15:04:05"))

	for pagina <= maxPaginas {
		url := fmt.Sprintf("%s/api/v1/accounts/%d/conversations?status=resolved&assignee_type=me&page=%d&sort_by=last_activity_at_desc",
			cfg.ChatwootURL, cfg.ChatwootAccountID, pagina)

		if cfg.ChatwootTeamID > 0 {
			url = fmt.Sprintf("%s&team_id=%d", url, cfg.ChatwootTeamID)
		}

		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("Authorization", "Bearer "+cfg.ChatwootToken)

		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode != 200 {
			resp.Body.Close()
			return nil, fmt.Errorf("status HTTP %d da API do Chatwoot na página %d", resp.StatusCode, pagina)
		}

		var listResp ChatwootListResponse
		err = json.NewDecoder(resp.Body).Decode(&listResp)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}

		if len(listResp.Data.Payload) == 0 {
			break
		}

		for _, c := range listResp.Data.Payload {
			cTime := time.Unix(c.CreatedAt, 0).In(brTz)

			if (cTime.Equal(tInicio) || cTime.After(tInicio)) && (cTime.Equal(tFim) || cTime.Before(tFim)) {
				conversasValidas = append(conversasValidas, c)
			}
		}

		if len(listResp.Data.Payload) < 20 {
			break
		}
		pagina++
	}

	return conversasValidas, nil
}

func loginInternalSystem(client *http.Client, cfg Config) error {
	loginPayload := map[string]string{
		"usuario": cfg.InternalUsername,
		"senha":   cfg.InternalPassword,
	}

	body, _ := json.Marshal(loginPayload)
	endpoint := fmt.Sprintf("%s/api/auth/login", cfg.InternalBaseURL)

	req, err := http.NewRequest("POST", endpoint, bytes.NewBuffer(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		out, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("status %d: %s", resp.StatusCode, string(out))
	}

	return nil
}

func fetchInternalMotivos(client *http.Client, cfg Config) ([]MotivoItem, error) {
	url := fmt.Sprintf("%s/api/atendimentos/motivos", cfg.InternalBaseURL)
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var motivos []MotivoItem
	if err := json.NewDecoder(resp.Body).Decode(&motivos); err != nil {
		return nil, err
	}

	return motivos, nil
}

func fetchInternalRedes(client *http.Client, cfg Config) ([]string, error) {
	url := fmt.Sprintf("%s/api/atendimentos/redes", cfg.InternalBaseURL)
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var redes []string
	if err := json.NewDecoder(resp.Body).Decode(&redes); err != nil {
		return nil, err
	}

	return redes, nil
}

func fetchMessages(client *http.Client, cfg Config, conversationID int) ([]Message, error) {
	var allMessages []Message
	beforeID := 0

	for {
		url := fmt.Sprintf("%s/api/v1/accounts/%d/conversations/%d/messages",
			cfg.ChatwootURL, cfg.ChatwootAccountID, conversationID)

		if beforeID > 0 {
			url = fmt.Sprintf("%s?before=%d", url, beforeID)
		}

		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("Authorization", "Bearer "+cfg.ChatwootToken)

		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}

		var msgResp ChatwootMessagesResponse
		err = json.NewDecoder(resp.Body).Decode(&msgResp)
		resp.Body.Close()
		if err != nil {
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

	sortMessagesAscending(allMessages)
	return allMessages, nil
}

func generateLLMDataWithRetry(client *http.Client, cfg Config, messages []Message, motivos []MotivoItem, redes []string, info InitialInteractionInfo) (*LLMOutput, error) {
	maxRetries := 3
	backoffDelays := []time.Duration{15 * time.Second, 30 * time.Second, 45 * time.Second}

	for attempt := 1; attempt <= maxRetries; attempt++ {
		out, err := generateLLMData(client, cfg, messages, motivos, redes, info)
		if err == nil {
			return out, nil
		}

		if strings.Contains(err.Error(), "429") {
			delay := backoffDelays[attempt-1]
			log.Printf("[RATE LIMIT] Cota excedida (tentativa %d/%d). Aguardando %v para liberar cota...", attempt, maxRetries, delay)
			time.Sleep(delay)
			continue
		}

		return nil, err
	}

	return nil, fmt.Errorf("excedido o número máximo de tentativas na LLM devido ao Rate Limit")
}

func generateLLMData(client *http.Client, cfg Config, messages []Message, motivos []MotivoItem, redes []string, info InitialInteractionInfo) (*LLMOutput, error) {
	var transcript strings.Builder
	for _, m := range messages {
		if m.MessageType == 2 || m.Content == "" {
			continue
		}
		role := "Cliente"
		if m.MessageType == 1 {
			if m.Sender.Type == "agent_bot" {
				role = "Bot"
			} else {
				role = fmt.Sprintf("Atendente (%s)", m.Sender.Name)
			}
		}
		transcript.WriteString(fmt.Sprintf("%s: %s\n", role, m.Content))
	}

	var catalogBuilder strings.Builder
	for _, m := range motivos {
		catalogBuilder.WriteString(fmt.Sprintf("- Motivo: \"%s\"\n", m.Descricao))
		if len(m.Assuntos) > 0 {
			catalogBuilder.WriteString("  Assuntos permitidos: ")
			var subs []string
			for _, a := range m.Assuntos {
				subs = append(subs, fmt.Sprintf("\"%s\"", a.Descricao))
			}
			catalogBuilder.WriteString(strings.Join(subs, ", ") + "\n")
		} else {
			catalogBuilder.WriteString("  Assuntos permitidos: Nenhum\n")
		}
	}

	redesFormatadas := strings.Join(redes, ", ")

	transferInstruction := ""
	if info.HasPreviousAgent {
		transferInstruction = fmt.Sprintf(
			"\n8. REGRA DE TRANSFERÊNCIA: A conversa iniciou com o atendente %s às %s antes de ser transferida. "+
				"Comece o campo 'descricao' citando essa primeira interação e o que foi tratado antes da transferência (ex: 'Atendimento iniciado por %s às %s onde [resumo da triagem/assunto inicial], sendo posteriormente transferido...').",
			info.FirstAgentName, info.FirstAgentTime, info.FirstAgentName, info.FirstAgentTime,
		)
	}

	systemPrompt := fmt.Sprintf(`Você é um analista de suporte técnico especialista em auditoria de atendimento.
Analise a transcrição da conversa e retorne ESTRITAMENTE um JSON com este schema:
{
  "nomePessoaAtendida": "NomeDaPessoaFisicaOuNull",
  "descricao": "Resumo objetivo do problema e solução aplicada",
  "motivo": "Nome do primeiro motivo principal",
  "motivos": ["Motivo1", "Motivo2"],
  "assuntos": {
    "Motivo1": ["Assunto1_A"]
  },
  "rede": "NomeDaRedeOuNull"
}

Regras Estritas de Análise:
1. IDENTIFICAÇÃO DO NOME DA PESSOA ATENDIDA ("nomePessoaAtendida"):
   - Analise se o cliente se apresentou (ex: "Meu nome é Joana", "Sou a Joana", "Aqui é o Carlos").
   - Analise se o atendente saudou o cliente chamando-o pelo nome (ex: "Bom dia Joana", "Olá Carlos, como posso ajudar?").
   - Analise se o cliente enviou um cartão de contato (vCard ou indicação de contato) especificando a pessoa (ex: "Joana Supervisora").
   - REGRA DE EXCLUSÃO: NUNCA retorne saudações como "Bom dia", "Boa tarde", "Boa noite", "Oi", "Atendimento" ou nomes de empresas/farmácias como o nome da pessoa. Se não houver nome de pessoa física explicito na conversa, retorne obrigatoriamente null.

2. MOTIVO REAL DO ATENDIMENTO: O campo "motivo" e "motivos" DEVEM identificar o problema/solicitação real do cliente. NÃO adicione o motivo "Inatividade" se o cliente apresentou uma dúvida ou problema técnico.
3. ENCERRAMENTO POR INATIVIDADE: Se o atendimento foi encerrado por falta de retorno após inatividade, adicione no final do texto da "descricao" a frase exata: "Cliente inativo por mais de 30 minutos, conversa encerrada.".
4. MOTIVO "INATIVIDADE" (EXCEÇÃO): Use o motivo "Inatividade" APENAS se o cliente não tiver apresentado NENHUMA dúvida ou solicitação durante todo o histórico do chat.
5. MÚLTIPLOS MOTIVOS E ASSUNTOS: Se o cliente tratou de mais de um assunto técnico, inclua todos no array "motivos" e seus respectivos itens em "assuntos".
6. REGRA DE OURO ("Pedido por Comportamento"): Se a conversa mencionar "Pedido por Comportamento" (oferta, uso, dúvida, agendamento, recusa ou repasse de contato do setor de compras), você DEVE OBRIGATORIAMENTE incluir o motivo "Pedido por Comportamento" no array "motivos" e associar o seu respectivo assunto em "assuntos".
7. "rede": Verifique se o nome do cliente ou o diálogo menciona alguma destas redes: [%s]. Se identificar, retorne o nome exato. Caso contrário, retorne null.
%s

CATÁLOGO OFICIAL DE MOTIVOS E ASSUNTOS:
%s`, redesFormatadas, transferInstruction, catalogBuilder.String())

	payload := OpenAIRequest{
		Model:          cfg.LLMModel,
		ResponseFormat: &ResponseFormat{Type: "json_object"},
		Messages: []OpenAIMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: transcript.String()},
		},
	}

	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest("POST", cfg.LLMAPIURL, bytes.NewBuffer(body))
	req.Header.Set("Authorization", "Bearer "+cfg.LLMAPIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		out, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("erro LLM %d: %s", resp.StatusCode, string(out))
	}

	var aiResp OpenAIResponse
	if err := json.NewDecoder(resp.Body).Decode(&aiResp); err != nil {
		return nil, err
	}

	if len(aiResp.Choices) == 0 {
		return nil, fmt.Errorf("resposta vazia da LLM")
	}

	var output LLMOutput
	if err := json.Unmarshal([]byte(aiResp.Choices[0].Message.Content), &output); err != nil {
		return nil, fmt.Errorf("erro ao parsear JSON da LLM: %v", err)
	}

	return &output, nil
}

func buildTicketPayload(conv Conversation, messages []Message, cnpj string, codigoCliente string, llmOut *LLMOutput, timestamps CycleTimestamps, cfg Config) InternalTicketPayload {
	createdTime := timestamps.HoraChamado
	effectiveStartTime := timestamps.HoraInicioEfetivo
	updatedTime := time.Unix(int64(conv.UpdatedAt), 0).In(brTz)

	link := fmt.Sprintf("%s/app/accounts/%d/team/%d/conversations/%d",
		cfg.ChatwootURL, cfg.ChatwootAccountID, cfg.ChatwootTeamID, conv.ID)

	nomeAtendido := resolveCustomerNameFinal(llmOut.NomePessoaAtendida, conv)

	var assuntosPayload interface{}
	if llmOut.Assuntos != nil && len(llmOut.Assuntos) > 0 {
		assuntosPayload = llmOut.Assuntos
	} else {
		assuntosPayload = struct{}{}
	}

	var redePtr *string
	lojaEhRede := false
	if llmOut.Rede != "" && strings.ToLower(llmOut.Rede) != "null" {
		redePtr = &llmOut.Rede
		lojaEhRede = true
	}

	clienteSemCadastro := (codigoCliente == "")
	formattedCNPJ := formatCNPJ(cnpj)

	return InternalTicketPayload{
		ClienteSemCadastro: clienteSemCadastro,
		CodigoCliente:      codigoCliente,
		Cnpj:               &formattedCNPJ,
		NomePessoaAtendida: nomeAtendido,
		DataAtendimento:    createdTime.Format("2006-01-02"),
		DataChamado:        createdTime.Format("2006-01-02"),
		HoraChamado:        createdTime.Format("15:04"),
		DataInicioEfetivo:  effectiveStartTime.Format("2006-01-02"),
		HoraInicioEfetivo:  effectiveStartTime.Format("15:04"),
		DataFinalizacao:    updatedTime.Format("2006-01-02"),
		HoraFinalizacao:    updatedTime.Format("15:04"),
		Motivo:             llmOut.Motivo,
		Motivos:            llmOut.Motivos,
		Assuntos:           assuntosPayload,
		Descricao:          llmOut.Descricao,
		LinkWhatsapp:       link,
		Status:             "RESOLVIDO",
		LojaEhRede:         lojaEhRede,
		Rede:               redePtr,
	}
}

func postInternalTicket(client *http.Client, cfg Config, ticket InternalTicketPayload) error {
	body, err := json.Marshal(ticket)
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("%s/api/atendimentos", cfg.InternalBaseURL)
	req, err := http.NewRequest("POST", endpoint, bytes.NewBuffer(body))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		out, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("status HTTP %d: %s", resp.StatusCode, string(out))
	}

	return nil
}

func logPayload(conversationID int, ticket InternalTicketPayload) {
	prettyJSON, err := json.MarshalIndent(ticket, "", "  ")
	if err != nil {
		log.Printf("Erro ao serializar payload: %v", err)
		return
	}

	fmt.Println("==================================================")
	fmt.Printf("PAYLOAD FINAL GERADO (CHAMADO ID: %d)\n", conversationID)
	fmt.Println("==================================================")
	fmt.Println(string(prettyJSON))
	fmt.Println("==================================================")
}
