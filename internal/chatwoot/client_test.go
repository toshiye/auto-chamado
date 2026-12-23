package chatwoot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"autochamados/internal/config"
)

// requestRecorder registra as URLs requisitadas pelo client durante um teste.
type requestRecorder struct {
	mu   sync.Mutex
	urls []string
}

func (r *requestRecorder) add(rawURL string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.urls = append(r.urls, rawURL)
}

func (r *requestRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	urls := make([]string, len(r.urls))
	copy(urls, r.urls)
	return urls
}

// newJSONServer sobe um servidor HTTP de teste que delega as requisições para handler.
func newJSONServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *requestRecorder) {
	t.Helper()

	recorder := &requestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.add(r.URL.String())
		handler(w, r)
	}))
	t.Cleanup(server.Close)

	return server, recorder
}

// newTestClient cria um Client apontado para o servidor de teste informado.
func newTestClient(t *testing.T, baseURL string, accountID, teamID int) *Client {
	t.Helper()

	return NewClient(&http.Client{Timeout: 5 * time.Second}, &config.Config{
		ChatwootURL:       baseURL,
		ChatwootAccountID: accountID,
		ChatwootTeamID:    teamID,
	})
}

// writeJSON serializa body como JSON com o status informado.
func writeJSON(t *testing.T, w http.ResponseWriter, status int, body interface{}) {
	t.Helper()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Errorf("falha ao codificar resposta JSON: %v", err)
	}
}

// writeRawJSON escreve um corpo JSON fixo, útil para simular payloads vazios ou inválidos.
func writeRawJSON(t *testing.T, w http.ResponseWriter, status int, body string) {
	t.Helper()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write([]byte(body)); err != nil {
		t.Errorf("falha ao escrever resposta: %v", err)
	}
}

// brTime cria um horário no fuso oficial de operação (America/Sao_Paulo).
func brTime(year int, month time.Month, day, hour, minute int) time.Time {
	return time.Date(year, month, day, hour, minute, 0, 0, config.BrLocation)
}

// brWindow monta uma janela de execução de um dia inteiro (março/2026) no fuso de operação.
func brWindow(day int) config.ExecutionWindow {
	return config.ExecutionWindow{
		Start:  brTime(2026, time.March, day, 0, 0),
		End:    brTime(2026, time.March, day, 23, 59),
		Source: "manual",
	}
}

func TestNewClient(t *testing.T) {
	httpClient := &http.Client{Timeout: 3 * time.Second}
	cfg := &config.Config{
		ChatwootURL:       "https://chat.suaempresa.com.br///",
		ChatwootAccountID: 12,
		ChatwootTeamID:    7,
	}

	client := NewClient(httpClient, cfg)

	if client.httpClient != httpClient {
		t.Fatal("NewClient deveria manter o http.Client informado")
	}
	if client.baseURL != "https://chat.suaempresa.com.br" {
		t.Fatalf("baseURL = %q, esperado %q", client.baseURL, "https://chat.suaempresa.com.br")
	}
	if client.accountID != 12 {
		t.Fatalf("accountID = %d, esperado 12", client.accountID)
	}
	if client.teamID != 7 {
		t.Fatalf("teamID = %d, esperado 7", client.teamID)
	}
}

func TestResolveDepartment(t *testing.T) {
	org := &OrganizationMap{
		AgentDepartments: map[int][]string{
			10: {"Suporte", "Fiscal"},
			11: {},
		},
	}

	tests := []struct {
		name     string
		org      *OrganizationMap
		agentID  int
		fallback string
		want     string
	}{
		{name: "fallback tem prioridade", org: org, agentID: 10, fallback: "Dev", want: "Dev"},
		{name: "primeiro departamento do agente", org: org, agentID: 10, want: "Suporte"},
		{name: "agente sem departamento", org: org, agentID: 11, want: "Geral"},
		{name: "agente desconhecido", org: org, agentID: 99, want: "Geral"},
		{name: "mapa sem dados", org: &OrganizationMap{}, agentID: 10, want: "Geral"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.org.ResolveDepartment(tt.agentID, tt.fallback)
			if got != tt.want {
				t.Fatalf("ResolveDepartment(%d, %q) = %q, esperado %q", tt.agentID, tt.fallback, got, tt.want)
			}
		})
	}
}

func TestFetchOrganizationMap(t *testing.T) {
	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/accounts/3/agents":
			writeJSON(t, w, http.StatusOK, []Agent{
				{ID: 10, Name: "Alice", Email: "alice@example.com", Role: "agent"},
				{ID: 11, Name: "Bob", Email: "bob@example.com", Role: "administrator"},
			})
		case "/api/v1/accounts/3/teams":
			writeJSON(t, w, http.StatusOK, []Team{
				{ID: 100, Name: "Suporte", Description: "Atendimento"},
				{ID: 101, Name: "  Fiscal "},
			})
		case "/api/v1/accounts/3/teams/100/team_members":
			writeJSON(t, w, http.StatusOK, []Agent{{ID: 10, Name: "Alice"}})
		case "/api/v1/accounts/3/teams/101/team_members":
			writeJSON(t, w, http.StatusOK, []Agent{{ID: 10, Name: "Alice"}, {ID: 11, Name: "Bob"}})
		default:
			http.NotFound(w, r)
		}
	})

	client := newTestClient(t, server.URL, 3, 0)

	org, err := client.FetchOrganizationMap()
	if err != nil {
		t.Fatalf("FetchOrganizationMap retornou erro inesperado: %v", err)
	}

	if got, want := org.TeamsByID[100], "Suporte"; got != want {
		t.Fatalf("TeamsByID[100] = %q, esperado %q", got, want)
	}
	if got, want := org.TeamsByID[101], "  Fiscal "; got != want {
		t.Fatalf("TeamsByID[101] = %q, esperado %q (nome original preservado)", got, want)
	}

	// TeamsByName guarda o nome normalizado (minúsculo e sem espaços nas pontas).
	if got := org.TeamsByName["suporte"]; got != 100 {
		t.Fatalf("TeamsByName[\"suporte\"] = %d, esperado 100", got)
	}
	if got := org.TeamsByName["fiscal"]; got != 101 {
		t.Fatalf("TeamsByName[\"fiscal\"] = %d, esperado 101", got)
	}

	if got, want := org.AgentsByID[10], "Alice"; got != want {
		t.Fatalf("AgentsByID[10] = %q, esperado %q", got, want)
	}
	if got, want := org.AgentsByID[11], "Bob"; got != want {
		t.Fatalf("AgentsByID[11] = %q, esperado %q", got, want)
	}

	wantDepartments := map[int][]string{
		10: {"Suporte", "  Fiscal "},
		11: {"  Fiscal "},
	}
	for agentID, want := range wantDepartments {
		got := org.AgentDepartments[agentID]
		if len(got) != len(want) {
			t.Fatalf("AgentDepartments[%d] = %v, esperado %v", agentID, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("AgentDepartments[%d] = %v, esperado %v", agentID, got, want)
			}
		}
	}

	if urls := recorder.snapshot(); len(urls) != 4 {
		t.Fatalf("esperadas 4 requisições (agentes, times e 2 listas de membros), obtidas %d: %v", len(urls), urls)
	}
}

func TestFetchOrganizationMapAgentsError(t *testing.T) {
	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "erro interno", http.StatusInternalServerError)
	})

	client := newTestClient(t, server.URL, 1, 0)

	org, err := client.FetchOrganizationMap()
	if err == nil {
		t.Fatal("FetchOrganizationMap deveria retornar erro quando a listagem de agentes falha")
	}
	if org != nil {
		t.Fatalf("FetchOrganizationMap deveria retornar nil em caso de erro, obtido %+v", org)
	}
	for _, fragment := range []string{"falha ao buscar agentes do Chatwoot", "HTTP 500"} {
		if !strings.Contains(err.Error(), fragment) {
			t.Fatalf("erro %q deveria conter %q", err.Error(), fragment)
		}
	}
}

func TestFetchOrganizationMapTeamsError(t *testing.T) {
	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/accounts/1/agents" {
			writeJSON(t, w, http.StatusOK, []Agent{{ID: 10, Name: "Alice"}})
			return
		}
		http.Error(w, "erro interno", http.StatusInternalServerError)
	})

	client := newTestClient(t, server.URL, 1, 0)

	org, err := client.FetchOrganizationMap()
	if err == nil {
		t.Fatal("FetchOrganizationMap deveria retornar erro quando a listagem de times falha")
	}
	if org != nil {
		t.Fatalf("FetchOrganizationMap deveria retornar nil em caso de erro, obtido %+v", org)
	}
	for _, fragment := range []string{"falha ao buscar times/departamentos do Chatwoot", "HTTP 500"} {
		if !strings.Contains(err.Error(), fragment) {
			t.Fatalf("erro %q deveria conter %q", err.Error(), fragment)
		}
	}
}

func TestFetchOrganizationMapTeamMembersErrorIsNonFatal(t *testing.T) {
	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/accounts/1/agents":
			writeJSON(t, w, http.StatusOK, []Agent{{ID: 10, Name: "Alice"}, {ID: 11, Name: "Bob"}})
		case "/api/v1/accounts/1/teams":
			writeJSON(t, w, http.StatusOK, []Team{{ID: 100, Name: "Suporte"}, {ID: 101, Name: "Fiscal"}})
		case "/api/v1/accounts/1/teams/100/team_members":
			// Simula falha isolada: apenas um time fica sem membros mapeados.
			http.Error(w, "sem permissão", http.StatusForbidden)
		case "/api/v1/accounts/1/teams/101/team_members":
			writeJSON(t, w, http.StatusOK, []Agent{{ID: 11, Name: "Bob"}})
		default:
			http.NotFound(w, r)
		}
	})

	client := newTestClient(t, server.URL, 1, 0)

	org, err := client.FetchOrganizationMap()
	if err != nil {
		t.Fatalf("falha em um único time não deveria interromper o carregamento: %v", err)
	}

	if len(org.TeamsByID) != 2 {
		t.Fatalf("TeamsByID = %v, esperados 2 times", org.TeamsByID)
	}
	if got, want := org.AgentDepartments[11], []string{"Fiscal"}; len(got) != 1 || got[0] != want[0] {
		t.Fatalf("AgentDepartments[11] = %v, esperado %v", got, want)
	}
	if _, ok := org.AgentDepartments[10]; ok {
		t.Fatalf("AgentDepartments[10] não deveria existir quando o time falha, obtido %v", org.AgentDepartments[10])
	}
}

// newConversation monta uma conversa com os campos de data preenchidos (datas zeradas ficam em 0).
func newConversation(id int, createdAt, updatedAt, lastActivityAt time.Time) Conversation {
	conv := Conversation{ID: id, Status: "open", CreatedAt: createdAt.Unix()}
	if !updatedAt.IsZero() {
		conv.UpdatedAt = float64(updatedAt.Unix())
	}
	if !lastActivityAt.IsZero() {
		conv.LastActivityAt = lastActivityAt.Unix()
	}
	return conv
}

// conversationsPayload empacota conversas no formato retornado pela API de listagem.
func conversationsPayload(convs ...Conversation) listResponse {
	var resp listResponse
	resp.Data.Payload = convs
	return resp
}

// buildConversations cria conversas com IDs entre from e to (inclusive), todas ativas no horário informado.
func buildConversations(from, to int, activity time.Time) []Conversation {
	convs := make([]Conversation, 0, to-from+1)
	for id := from; id <= to; id++ {
		convs = append(convs, newConversation(id, activity, activity, activity))
	}
	return convs
}

func conversationIDs(convs []Conversation) []int {
	ids := make([]int, 0, len(convs))
	for _, conv := range convs {
		ids = append(ids, conv.ID)
	}
	return ids
}

func TestFetchConversationsFiltering(t *testing.T) {
	window := brWindow(10)
	previousDay := brTime(2026, time.March, 9, 8, 0)
	sameDay := brTime(2026, time.March, 10, 9, 0)
	nextDay := brTime(2026, time.March, 11, 9, 0)

	payload := []Conversation{
		newConversation(1, sameDay, sameDay, sameDay),                                     // criada e ativa na janela
		newConversation(2, previousDay, sameDay, sameDay),                                 // criada antes, mas ativa na janela
		newConversation(3, previousDay, previousDay, previousDay),                         // antiga: encerra a paginação
		newConversation(4, nextDay, nextDay, nextDay),                                     // criada depois do fim da janela
		newConversation(5, sameDay, brTime(2026, time.March, 10, 13, 0), time.Time{}),     // usa updated_at
		newConversation(6, brTime(2026, time.March, 10, 14, 0), time.Time{}, time.Time{}), // usa created_at
		newConversation(1, sameDay, sameDay, sameDay),                                     // duplicada na mesma página
	}

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, conversationsPayload(payload...))
	})

	client := newTestClient(t, server.URL, 4, 0)

	got, err := client.FetchConversations(window)
	if err != nil {
		t.Fatalf("FetchConversations retornou erro inesperado: %v", err)
	}

	want := []int{1, 2, 5, 6}
	if fmt.Sprint(conversationIDs(got)) != fmt.Sprint(want) {
		t.Fatalf("IDs retornados = %v, esperado %v", conversationIDs(got), want)
	}

	if urls := recorder.snapshot(); len(urls) != 1 {
		t.Fatalf("página com menos de 20 itens deveria encerrar a paginação, requisições: %v", urls)
	}
}

func TestFetchConversationsEmptyPayload(t *testing.T) {
	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeRawJSON(t, w, http.StatusOK, `{"data":{"payload":[]}}`)
	})

	client := newTestClient(t, server.URL, 4, 0)

	got, err := client.FetchConversations(brWindow(10))
	if err != nil {
		t.Fatalf("FetchConversations retornou erro inesperado: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("esperado nenhuma conversa, obtidas %d", len(got))
	}
}

func TestFetchConversationsPagination(t *testing.T) {
	window := brWindow(10)
	activity := brTime(2026, time.March, 10, 12, 0)

	pages := map[string][]Conversation{
		"1": buildConversations(1, 20, activity),
		"2": buildConversations(21, 40, activity),
		"3": buildConversations(41, 43, activity),
	}

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		payload, ok := pages[r.URL.Query().Get("page")]
		if !ok {
			http.Error(w, "página inesperada", http.StatusNotFound)
			return
		}
		writeJSON(t, w, http.StatusOK, conversationsPayload(payload...))
	})

	client := newTestClient(t, server.URL, 4, 0)

	got, err := client.FetchConversations(window)
	if err != nil {
		t.Fatalf("FetchConversations retornou erro inesperado: %v", err)
	}

	if len(got) != 43 {
		t.Fatalf("esperadas 43 conversas (20 + 20 + 3), obtidas %d", len(got))
	}
	for i, conv := range got {
		if want := i + 1; conv.ID != want {
			t.Fatalf("conversa na posição %d tem ID %d, esperado %d", i, conv.ID, want)
		}
	}

	urls := recorder.snapshot()
	if len(urls) != 3 {
		t.Fatalf("esperadas 3 páginas consultadas, obtidas %d: %v", len(urls), urls)
	}
	// As páginas 2 e 3 são buscadas em paralelo (lookahead), então a ordem de chegada
	// pode variar; o que importa é que exatamente as páginas 1..3 foram consultadas.
	for i := 1; i <= 3; i++ {
		want := fmt.Sprintf("page=%d", i)
		found := false
		for _, u := range urls {
			if strings.Contains(u, want) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("nenhuma requisição contém %q: %v", want, urls)
		}
	}
}

func TestFetchConversationsStopsWhenActivityIsOlderThanWindow(t *testing.T) {
	window := brWindow(10)
	activity := brTime(2026, time.March, 10, 12, 0)
	older := brTime(2026, time.March, 8, 12, 0)

	// Página cheia (20 itens), mas o último já está fora da janela:
	// como a ordenação é decrescente por atividade, a próxima página não deve ser buscada.
	page := append(buildConversations(1, 19, activity), newConversation(20, older, older, older))

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "1" {
			http.Error(w, "não deveria buscar outra página", http.StatusInternalServerError)
			return
		}
		writeJSON(t, w, http.StatusOK, conversationsPayload(page...))
	})

	client := newTestClient(t, server.URL, 4, 0)

	got, err := client.FetchConversations(window)
	if err != nil {
		t.Fatalf("FetchConversations retornou erro inesperado: %v", err)
	}
	if len(got) != 19 {
		t.Fatalf("esperadas 19 conversas dentro da janela, obtidas %d", len(got))
	}
	if urls := recorder.snapshot(); len(urls) != 1 {
		t.Fatalf("paginação deveria parar na primeira página, requisições: %v", urls)
	}
}

// TestFetchConversationsIgnoresActivityAfterWindowEnd garante o teto da janela: como a
// listagem é pedida com sort_by=last_activity_at_desc, a primeira página pode trazer
// conversas com atividade posterior a window.End (ex.: reabertas em dezembro). Elas são
// ignoradas sem interromper a paginação, que segue descendo até alcançar a janela e o piso.
func TestFetchConversationsIgnoresActivityAfterWindowEnd(t *testing.T) {
	window := brWindow(10)
	inWindow := brTime(2026, time.March, 10, 12, 0)
	newer := brTime(2026, time.December, 18, 12, 0)
	older := brTime(2026, time.March, 8, 12, 0)

	page1 := buildConversations(1, 20, newer)
	page2 := append(buildConversations(21, 39, inWindow), newConversation(40, older, older, older))

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "1":
			writeJSON(t, w, http.StatusOK, conversationsPayload(page1...))
		case "2":
			writeJSON(t, w, http.StatusOK, conversationsPayload(page2...))
		default:
			http.Error(w, "página inesperada", http.StatusNotFound)
		}
	})

	client := newTestClient(t, server.URL, 4, 0)
	client.SetConversationPageLookahead(1)

	got, stats, err := client.FetchConversationsContextWithStats(context.Background(), window)
	if err != nil {
		t.Fatalf("erro inesperado: %v", err)
	}
	if len(got) != 19 {
		t.Fatalf("conversas = %d, esperado 19 (página 1 toda após End deve ser ignorada)", len(got))
	}
	for _, conv := range got {
		if conv.ID < 21 || conv.ID > 39 {
			t.Fatalf("conversa %d não deveria entrar na janela", conv.ID)
		}
	}
	if stats.StopReason != ConversationStopBeforeWindow || stats.StopPage != 2 {
		t.Fatalf("parada = %q na página %d, esperado %q na página 2", stats.StopReason, stats.StopPage, ConversationStopBeforeWindow)
	}
	if reqs := len(recorder.snapshot()); reqs != 2 {
		t.Fatalf("requisições de página = %d, esperado 2", reqs)
	}
}

// TestFetchConversationsExcludesReopenedConversationAfterWindowEnd cobre o bug original:
// uma conversa criada dentro da janela mas com atividade (last_activity_at) posterior a
// window.End não pode ser capturada na auditoria do período.
func TestFetchConversationsExcludesReopenedConversationAfterWindowEnd(t *testing.T) {
	window := brWindow(10)
	inWindow := brTime(2026, time.March, 10, 9, 0)
	newer := brTime(2026, time.December, 18, 12, 0)

	reopened := newConversation(154676, inWindow, newer, newer)
	kept := newConversation(154677, inWindow, inWindow, inWindow)

	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, conversationsPayload(reopened, kept))
	})

	client := newTestClient(t, server.URL, 4, 0)

	got, err := client.FetchConversations(window)
	if err != nil {
		t.Fatalf("erro inesperado: %v", err)
	}
	if len(got) != 1 || got[0].ID != 154677 {
		t.Fatalf("esperada apenas a conversa 154677 na janela, obtidas: %v", conversationIDs(got))
	}
}

func TestFetchConversationsTeamFilter(t *testing.T) {
	tests := []struct {
		name          string
		teamID        int
		wantTeamParam bool
	}{
		{name: "sem filtro de time", teamID: 0, wantTeamParam: false},
		{name: "com filtro de time", teamID: 9, wantTeamParam: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
				writeRawJSON(t, w, http.StatusOK, `{"data":{"payload":[]}}`)
			})

			client := newTestClient(t, server.URL, 5, tt.teamID)

			if _, err := client.FetchConversations(brWindow(10)); err != nil {
				t.Fatalf("FetchConversations retornou erro inesperado: %v", err)
			}

			urls := recorder.snapshot()
			if len(urls) != 1 {
				t.Fatalf("esperada 1 requisição, obtidas %d: %v", len(urls), urls)
			}

			for _, fragment := range []string{
				"/api/v1/accounts/5/conversations",
				"status=all",
				"page=1",
				"sort_by=last_activity_at_desc",
			} {
				if !strings.Contains(urls[0], fragment) {
					t.Fatalf("URL %q deveria conter %q", urls[0], fragment)
				}
			}

			if gotTeamParam := strings.Contains(urls[0], "team_id=9"); gotTeamParam != tt.wantTeamParam {
				t.Fatalf("URL %q: presença de team_id = %v, esperado %v", urls[0], gotTeamParam, tt.wantTeamParam)
			}
		})
	}
}

func TestFetchConversationsError(t *testing.T) {
	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "falha interna", http.StatusInternalServerError)
	})

	client := newTestClient(t, server.URL, 4, 0)

	got, err := client.FetchConversations(brWindow(10))
	if err == nil {
		t.Fatal("FetchConversations deveria retornar erro quando a API responde com falha")
	}
	if got != nil {
		t.Fatalf("FetchConversations deveria retornar nil em caso de erro, obtido %v", conversationIDs(got))
	}
	for _, fragment := range []string{"falha ao consultar página 1 de conversas", "HTTP 500"} {
		if !strings.Contains(err.Error(), fragment) {
			t.Fatalf("erro %q deveria conter %q", err.Error(), fragment)
		}
	}
}

func newMessage(id int, createdAt int64) Message {
	return Message{
		ID:          id,
		Content:     fmt.Sprintf("mensagem %d", id),
		MessageType: 1,
		CreatedAt:   createdAt,
		Sender:      MessageSender{ID: 10, Name: "Alice", Type: "user"},
	}
}

func messagesPayload(msgs ...Message) messagesResponse {
	return messagesResponse{Payload: msgs}
}

func messageIDs(msgs []Message) []int {
	ids := make([]int, 0, len(msgs))
	for _, msg := range msgs {
		ids = append(ids, msg.ID)
	}
	return ids
}

func TestFetchMessagesPagination(t *testing.T) {
	buildMessages := func(from, to int) []Message {
		msgs := make([]Message, 0, to-from+1)
		for id := from; id <= to; id++ {
			msgs = append(msgs, newMessage(id, int64(id)*10))
		}
		return msgs
	}

	// A API retorna as páginas da mais recente para a mais antiga.
	pages := map[string][]Message{
		"":    buildMessages(100, 119),
		"100": buildMessages(80, 99),
		"80":  buildMessages(60, 64), // página incompleta encerra a paginação
	}

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/accounts/2/conversations/555/messages" {
			http.NotFound(w, r)
			return
		}
		payload, ok := pages[r.URL.Query().Get("before")]
		if !ok {
			http.Error(w, "before inesperado", http.StatusNotFound)
			return
		}
		writeJSON(t, w, http.StatusOK, messagesPayload(payload...))
	})

	client := newTestClient(t, server.URL, 2, 0)

	got, err := client.FetchMessages(555)
	if err != nil {
		t.Fatalf("FetchMessages retornou erro inesperado: %v", err)
	}

	if len(got) != 45 {
		t.Fatalf("esperadas 45 mensagens (20 + 20 + 5), obtidas %d", len(got))
	}
	if got[0].ID != 60 || got[len(got)-1].ID != 119 {
		t.Fatalf("ordem final inesperada: primeira = %d, última = %d (esperado 60 e 119)", got[0].ID, got[len(got)-1].ID)
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].CreatedAt > got[i].CreatedAt {
			t.Fatalf("mensagens fora de ordem cronológica nas posições %d e %d", i-1, i)
		}
	}

	urls := recorder.snapshot()
	if len(urls) != 3 {
		t.Fatalf("esperadas 3 requisições, obtidas %d: %v", len(urls), urls)
	}
	if !strings.Contains(urls[1], "before=100") {
		t.Fatalf("segunda requisição = %q deveria conter before=100", urls[1])
	}
	if !strings.Contains(urls[2], "before=80") {
		t.Fatalf("terceira requisição = %q deveria conter before=80", urls[2])
	}
}

func TestFetchMessagesSortsByCreatedThenID(t *testing.T) {
	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, messagesPayload(
			newMessage(3, 300),
			newMessage(1, 100),
			newMessage(2, 100), // mesmo created_at: desempata pelo ID
			newMessage(5, 200),
			newMessage(4, 150),
		))
	})

	client := newTestClient(t, server.URL, 2, 0)

	got, err := client.FetchMessages(1)
	if err != nil {
		t.Fatalf("FetchMessages retornou erro inesperado: %v", err)
	}

	want := []int{1, 2, 4, 5, 3}
	if fmt.Sprint(messageIDs(got)) != fmt.Sprint(want) {
		t.Fatalf("IDs retornados = %v, esperado %v", messageIDs(got), want)
	}
}

func TestFetchMessagesStopsOnRepeatedPage(t *testing.T) {
	// A API devolve sempre a mesma página (primeiro ID = 50): o client precisa
	// detectar a repetição e encerrar, evitando loop infinito.
	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		payload := make([]Message, 0, 20)
		for id := 50; id <= 69; id++ {
			payload = append(payload, newMessage(id, int64(id)*10))
		}
		writeJSON(t, w, http.StatusOK, messagesPayload(payload...))
	})

	client := newTestClient(t, server.URL, 2, 0)

	got, err := client.FetchMessages(1)
	if err != nil {
		t.Fatalf("FetchMessages retornou erro inesperado: %v", err)
	}

	urls := recorder.snapshot()
	if len(urls) != 2 {
		t.Fatalf("esperadas 2 requisições antes de detectar a repetição, obtidas %d: %v", len(urls), urls)
	}
	// Comportamento atual: a página repetida é anexada antes da quebra por ID repetido.
	if len(got) != 40 {
		t.Fatalf("esperadas 40 mensagens (20 + 20 repetidas), obtidas %d", len(got))
	}
}

func TestFetchMessagesEmpty(t *testing.T) {
	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeRawJSON(t, w, http.StatusOK, `{"payload":[]}`)
	})

	client := newTestClient(t, server.URL, 2, 0)

	got, err := client.FetchMessages(1)
	if err != nil {
		t.Fatalf("FetchMessages retornou erro inesperado: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("esperado nenhuma mensagem, obtidas %d", len(got))
	}
}

func TestFetchMessagesError(t *testing.T) {
	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "conversa não encontrada", http.StatusNotFound)
	})

	client := newTestClient(t, server.URL, 2, 0)

	got, err := client.FetchMessages(99)
	if err == nil {
		t.Fatal("FetchMessages deveria retornar erro quando a API responde com falha")
	}
	if got != nil {
		t.Fatalf("FetchMessages deveria retornar nil em caso de erro, obtido %v", messageIDs(got))
	}
	for _, fragment := range []string{"HTTP 404", "conversa não encontrada"} {
		if !strings.Contains(err.Error(), fragment) {
			t.Fatalf("erro %q deveria conter %q", err.Error(), fragment)
		}
	}
}

func TestGetJSON(t *testing.T) {
	t.Run("sucesso envia Accept e decodifica o corpo", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got, want := r.Header.Get("Accept"), "application/json"; got != want {
				t.Errorf("header Accept = %q, esperado %q", got, want)
			}
			writeRawJSON(t, w, http.StatusOK, `{"name":"teste","value":7}`)
		}))
		t.Cleanup(server.Close)

		client := newTestClient(t, server.URL, 1, 0)

		var out struct {
			Name  string `json:"name"`
			Value int    `json:"value"`
		}
		if err := client.getJSON(server.URL+"/recurso", &out); err != nil {
			t.Fatalf("getJSON retornou erro inesperado: %v", err)
		}
		if out.Name != "teste" || out.Value != 7 {
			t.Fatalf("corpo decodificado = %+v, esperado {Name:teste Value:7}", out)
		}
	})

	t.Run("status de erro inclui status e corpo", func(t *testing.T) {
		server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "recurso inexistente", http.StatusNotFound)
		})

		client := newTestClient(t, server.URL, 1, 0)

		var out map[string]interface{}
		err := client.getJSON(server.URL+"/recurso", &out)
		if err == nil {
			t.Fatal("getJSON deveria retornar erro para status >= 400")
		}
		for _, fragment := range []string{"HTTP 404", "recurso inexistente"} {
			if !strings.Contains(err.Error(), fragment) {
				t.Fatalf("erro %q deveria conter %q", err.Error(), fragment)
			}
		}
	})

	t.Run("resposta não decodificável", func(t *testing.T) {
		server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
			writeRawJSON(t, w, http.StatusOK, `{"name":`)
		})

		client := newTestClient(t, server.URL, 1, 0)

		var out map[string]interface{}
		if err := client.getJSON(server.URL+"/recurso", &out); err == nil {
			t.Fatal("getJSON deveria retornar erro para JSON inválido")
		}
	})

	t.Run("url inválida", func(t *testing.T) {
		client := newTestClient(t, "http://example.com", 1, 0)

		var out map[string]interface{}
		if err := client.getJSON("://url-invalida", &out); err == nil {
			t.Fatal("getJSON deveria retornar erro para uma URL inválida")
		}
	})
}

// withFastRetries encurta o backoff dos GETs para manter a suíte rápida.
func withFastRetries(t *testing.T) {
	t.Helper()

	baseDelay := getRetryBaseDelay
	getRetryBaseDelay = time.Millisecond
	t.Cleanup(func() { getRetryBaseDelay = baseDelay })
}

func TestGetJSONRetriesTransientStatus(t *testing.T) {
	withFastRetries(t)

	var mu sync.Mutex
	attempts := 0
	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		current := attempts
		mu.Unlock()

		if current < 3 {
			http.Error(w, "indisponível", http.StatusServiceUnavailable)
			return
		}
		writeRawJSON(t, w, http.StatusOK, `{"name":"teste"}`)
	})

	client := newTestClient(t, server.URL, 1, 0)

	var out struct {
		Name string `json:"name"`
	}
	if err := client.getJSON(server.URL+"/recurso", &out); err != nil {
		t.Fatalf("getJSON deveria concluir após repetir falhas transitórias: %v", err)
	}
	if out.Name != "teste" {
		t.Fatalf("corpo decodificado = %q, esperado \"teste\"", out.Name)
	}

	mu.Lock()
	defer mu.Unlock()
	if attempts != 3 {
		t.Fatalf("tentativas = %d, esperadas 3", attempts)
	}
}

func TestGetJSONDoesNotRetryClientError(t *testing.T) {
	withFastRetries(t)

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "recurso inexistente", http.StatusNotFound)
	})

	client := newTestClient(t, server.URL, 1, 0)

	var out map[string]interface{}
	err := client.getJSON(server.URL+"/recurso", &out)
	if err == nil {
		t.Fatal("getJSON deveria retornar erro para 404")
	}
	if got := len(recorder.snapshot()); got != 1 {
		t.Fatalf("requisições = %d, esperada 1 (4xx não deve ser repetido)", got)
	}
	for _, fragment := range []string{"HTTP 404", "recurso inexistente"} {
		if !strings.Contains(err.Error(), fragment) {
			t.Fatalf("erro %q deveria conter %q", err.Error(), fragment)
		}
	}
}

func TestGetJSONExhaustsRetriesOnPersistentTransientError(t *testing.T) {
	withFastRetries(t)

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gateway indisponível", http.StatusBadGateway)
	})

	client := newTestClient(t, server.URL, 1, 0)

	var out map[string]interface{}
	err := client.getJSON(server.URL+"/recurso", &out)
	if err == nil {
		t.Fatal("getJSON deveria retornar erro após esgotar as tentativas")
	}
	if got := len(recorder.snapshot()); got != getRetryAttempts {
		t.Fatalf("requisições = %d, esperadas %d", got, getRetryAttempts)
	}
	if !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("erro %q deveria conter \"HTTP 502\"", err.Error())
	}
}

func TestIsRetryableGetError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "sem erro", err: nil, want: false},
		{name: "status 500", err: &httpStatusError{StatusCode: http.StatusInternalServerError}, want: true},
		{name: "status 429", err: &httpStatusError{StatusCode: http.StatusTooManyRequests}, want: true},
		{name: "status 404", err: &httpStatusError{StatusCode: http.StatusNotFound}, want: false},
		{name: "status 401", err: &httpStatusError{StatusCode: http.StatusUnauthorized}, want: false},
		{name: "url inválida", err: &permanentGetError{err: errors.New("parse")}, want: false},
		{name: "json inválido", err: &json.SyntaxError{}, want: false},
		{name: "json com tipo divergente", err: &json.UnmarshalTypeError{}, want: false},
		{name: "erro de rede", err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection reset")}, want: true},
		{name: "contexto cancelado", err: context.Canceled, want: false},
		{name: "deadline excedido", err: context.DeadlineExceeded, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryableGetError(tc.err); got != tc.want {
				t.Fatalf("isRetryableGetError(%v) = %v, esperado %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestFetchOrganizationMapTeamMembersInParallel(t *testing.T) {
	const teamCount = 8

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/agents"):
			writeJSON(t, w, http.StatusOK, []Agent{{ID: 10, Name: "Alice"}})
		case strings.HasSuffix(r.URL.Path, "/teams"):
			teams := make([]Team, 0, teamCount)
			for i := 0; i < teamCount; i++ {
				teams = append(teams, Team{ID: 200 + i, Name: fmt.Sprintf("Time %02d", i)})
			}
			writeJSON(t, w, http.StatusOK, teams)
		case strings.Contains(r.URL.Path, "/team_members"):
			writeJSON(t, w, http.StatusOK, []Agent{{ID: 10, Name: "Alice"}})
		default:
			http.NotFound(w, r)
		}
	})

	client := newTestClient(t, server.URL, 1, 0)

	org, err := client.FetchOrganizationMap()
	if err != nil {
		t.Fatalf("FetchOrganizationMap retornou erro inesperado: %v", err)
	}

	depts := org.AgentDepartments[10]
	if len(depts) != teamCount {
		t.Fatalf("departamentos do agente 10 = %v, esperados %d", depts, teamCount)
	}
	for i, dept := range depts {
		if want := fmt.Sprintf("Time %02d", i); dept != want {
			t.Fatalf("AgentDepartments[10][%d] = %q, esperado %q (ordem determinística)", i, dept, want)
		}
	}

	if got, want := len(recorder.snapshot()), 2+teamCount; got != want {
		t.Fatalf("requisições = %d, esperadas %d", got, want)
	}
}

func TestFetchContactHistoryFetchesMessagesInBoundedBatches(t *testing.T) {
	baseMessages := map[int][]Message{
		201: {newMessage(11, 100)},
		202: {newMessage(21, 200)},
		203: {newMessage(31, 300), newMessage(32, 400)},
	}

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/contacts/55/conversations"):
			writeJSON(t, w, http.StatusOK, conversationsPayload(
				newConversation(203, brTime(2026, time.March, 12, 9, 0), brTime(2026, time.March, 12, 10, 0), brTime(2026, time.March, 12, 10, 0)),
				newConversation(202, brTime(2026, time.March, 11, 9, 0), brTime(2026, time.March, 11, 10, 0), brTime(2026, time.March, 11, 10, 0)),
				newConversation(201, brTime(2026, time.March, 10, 9, 0), brTime(2026, time.March, 10, 10, 0), brTime(2026, time.March, 10, 10, 0)),
			))
		case strings.HasSuffix(r.URL.Path, "/contacts/55"):
			writeJSON(t, w, http.StatusOK, map[string]interface{}{
				"id":   55,
				"name": "Farmacia X",
				"custom_attributes": map[string]interface{}{
					"cnpj": "12345678000199",
				},
			})
		case strings.Contains(r.URL.Path, "/conversations/"):
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			convID, convErr := strconv.Atoi(parts[len(parts)-2])
			if convErr != nil {
				http.Error(w, "id inválido", http.StatusBadRequest)
				return
			}
			writeJSON(t, w, http.StatusOK, messagesPayload(baseMessages[convID]...))
		default:
			http.NotFound(w, r)
		}
	})

	client := newTestClient(t, server.URL, 1, 0)

	history, err := client.FetchContactHistory(55, 0, 5)
	if err != nil {
		t.Fatalf("FetchContactHistory retornou erro inesperado: %v", err)
	}
	if history.Attributes == nil || history.Attributes.CustomAttributes["cnpj"] != "12345678000199" {
		t.Fatalf("atributos do contato não foram carregados: %+v", history.Attributes)
	}
	if len(history.Warnings) != 0 {
		t.Fatalf("histórico não deveria acumular avisos: %v", history.Warnings)
	}
	if history.ScannedConversations != 3 {
		t.Fatalf("ScannedConversations = %d, esperadas 3", history.ScannedConversations)
	}

	wantConvOrder := []int{203, 203, 202, 201}
	wantMsgOrder := []int{32, 31, 21, 11}
	if len(history.Messages) != len(wantMsgOrder) {
		t.Fatalf("mensagens históricas = %d, esperadas %d", len(history.Messages), len(wantMsgOrder))
	}
	for i, got := range history.Messages {
		if got.ConversationID != wantConvOrder[i] || got.Message.ID != wantMsgOrder[i] {
			t.Fatalf("Messages[%d] = conversa %d/mensagem %d, esperado conversa %d/mensagem %d",
				i, got.ConversationID, got.Message.ID, wantConvOrder[i], wantMsgOrder[i])
		}
	}

	// A conversa atual (excluída) não deve ter mensagens consultadas.
	previous := len(recorder.snapshot())
	filtered, err := client.FetchContactHistory(55, 203, 5)
	if err != nil {
		t.Fatalf("FetchContactHistory com exclusão retornou erro inesperado: %v", err)
	}
	if filtered.SkippedConversationID != 203 {
		t.Fatalf("SkippedConversationID = %d, esperado 203", filtered.SkippedConversationID)
	}
	if len(filtered.Messages) != 2 {
		t.Fatalf("mensagens após exclusão = %d, esperadas 2", len(filtered.Messages))
	}
	for _, rawURL := range recorder.snapshot()[previous:] {
		if strings.Contains(rawURL, "/conversations/203/messages") {
			t.Fatalf("conversa excluída não deveria ser consultada: %s", rawURL)
		}
	}
}

func TestRunBoundedWorkersLimitsConcurrencyAndRunsAll(t *testing.T) {
	const (
		maxConcurrent = 3
		count         = 12
	)

	var (
		mu         sync.Mutex
		active     int
		maxActive  int
		executed   = make([]int, count)
		totalCalls int
	)
	runBoundedWorkers(maxConcurrent, count, func(idx int) {
		mu.Lock()
		active++
		totalCalls++
		if active > maxActive {
			maxActive = active
		}
		mu.Unlock()

		time.Sleep(5 * time.Millisecond)

		mu.Lock()
		executed[idx]++
		active--
		mu.Unlock()
	})

	if maxActive > maxConcurrent {
		t.Fatalf("pico de concorrência = %d, máximo permitido %d", maxActive, maxConcurrent)
	}
	if totalCalls != count {
		t.Fatalf("chamadas = %d, esperadas %d", totalCalls, count)
	}
	for idx, calls := range executed {
		if calls != 1 {
			t.Fatalf("índice %d executado %d vezes, esperado 1", idx, calls)
		}
	}

	// Entradas degeneradas não devem travar nem chamar fn.
	runBoundedWorkers(4, 0, func(int) { t.Fatal("fn não deveria ser chamada com count=0") })
	runBoundedWorkers(0, 1, func(idx int) {
		if idx != 0 {
			t.Fatalf("índice = %d, esperado 0", idx)
		}
	})
}

func TestFetchConversationsContextCancelledDoesNotRequest(t *testing.T) {
	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "não deveria haver requisição", http.StatusInternalServerError)
	})
	client := newTestClient(t, server.URL, 4, 0)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := client.FetchConversationsContext(ctx, brWindow(10)); err == nil {
		t.Fatal("FetchConversationsContext com contexto cancelado deveria retornar erro")
	}
	if urls := recorder.snapshot(); len(urls) != 0 {
		t.Fatalf("nenhuma requisição deveria ser feita com contexto cancelado, obtidas: %v", urls)
	}
}

func TestFetchConversationsContextSpeculativePageAfterStopIsDiscarded(t *testing.T) {
	window := brWindow(10)
	activity := brTime(2026, time.March, 10, 12, 0)
	older := brTime(2026, time.March, 8, 12, 0)

	page1 := buildConversations(1, 20, activity)
	// Página 2 cheia, mas o último item já está fora da janela: a paginação para nela.
	page2 := append(buildConversations(21, 39, activity), newConversation(40, older, older, older))

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "1":
			writeJSON(t, w, http.StatusOK, conversationsPayload(page1...))
		case "2":
			writeJSON(t, w, http.StatusOK, conversationsPayload(page2...))
		case "3":
			// Página especulativa além do ponto de parada: o erro (404, sem retry) deve ser descartado.
			http.Error(w, "página especulativa indisponível", http.StatusNotFound)
		default:
			http.Error(w, "página inesperada", http.StatusNotFound)
		}
	})
	client := newTestClient(t, server.URL, 4, 0)

	got, err := client.FetchConversationsContext(context.Background(), window)
	if err != nil {
		t.Fatalf("erro de página especulativa após parada deveria ser descartado: %v", err)
	}
	if len(got) != 39 {
		t.Fatalf("esperadas 39 conversas dentro da janela, obtidas %d", len(got))
	}
	for i, conv := range got {
		if want := i + 1; conv.ID != want {
			t.Fatalf("conversa na posição %d tem ID %d, esperado %d (ordem determinística)", i, conv.ID, want)
		}
	}
	for _, rawURL := range recorder.snapshot() {
		if strings.Contains(rawURL, "page=4") {
			t.Fatalf("paginação deveria parar na página 2, mas página 4 foi requisitada: %s", rawURL)
		}
	}
}

func TestFetchContactHistoryContextCancelledReturnsPartialWithoutMessages(t *testing.T) {
	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "não deveria haver requisição", http.StatusInternalServerError)
	})
	client := newTestClient(t, server.URL, 1, 0)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	history, err := client.FetchContactHistoryContext(ctx, 55, 0, 3)
	if err != nil {
		t.Fatalf("FetchContactHistoryContext deveria degradar em avisos, não erro: %v", err)
	}
	if history == nil {
		t.Fatal("histórico não deveria ser nil")
	}
	if history.Attributes != nil {
		t.Fatalf("atributos deveriam ficar vazios com contexto cancelado: %+v", history.Attributes)
	}
	if len(history.Conversations) != 0 || len(history.Messages) != 0 {
		t.Fatalf("histórico deveria vir vazio com contexto cancelado: conversas=%d mensagens=%d",
			len(history.Conversations), len(history.Messages))
	}
	if len(history.Warnings) == 0 {
		t.Fatal("esperado aviso de indisponibilidade com contexto cancelado")
	}
}

func TestFetchConversationsContextWithStatsCountsPagesAndDuration(t *testing.T) {
	window := brWindow(10)
	activity := brTime(2026, time.March, 10, 12, 0)

	pages := map[string][]Conversation{
		"1": buildConversations(1, 20, activity),
		"2": buildConversations(21, 40, activity),
		"3": buildConversations(41, 43, activity),
	}

	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		payload, ok := pages[r.URL.Query().Get("page")]
		if !ok {
			http.Error(w, "página inesperada", http.StatusNotFound)
			return
		}
		writeJSON(t, w, http.StatusOK, conversationsPayload(payload...))
	})
	client := newTestClient(t, server.URL, 4, 0)

	got, stats, err := client.FetchConversationsContextWithStats(context.Background(), window)
	if err != nil {
		t.Fatalf("FetchConversationsContextWithStats retornou erro inesperado: %v", err)
	}
	if len(got) != 43 {
		t.Fatalf("esperadas 43 conversas (20 + 20 + 3), obtidas %d", len(got))
	}
	if stats.PagesFetched != 3 {
		t.Fatalf("PagesFetched = %d, esperado 3", stats.PagesFetched)
	}
	if stats.PagesEvaluated != 3 {
		t.Fatalf("PagesEvaluated = %d, esperado 3", stats.PagesEvaluated)
	}
	if stats.PagesDiscarded != 0 {
		t.Fatalf("PagesDiscarded = %d, esperado 0", stats.PagesDiscarded)
	}
	if stats.Duration <= 0 {
		t.Fatalf("Duration = %v, esperado > 0", stats.Duration)
	}
	if stats.RequestDuration <= 0 {
		t.Fatalf("RequestDuration = %v, esperado > 0", stats.RequestDuration)
	}
	if stats.SlowestPage <= 0 || stats.SlowestPageDuration <= 0 {
		t.Fatalf("página mais lenta inválida: página=%d duração=%v", stats.SlowestPage, stats.SlowestPageDuration)
	}
}

func TestFetchConversationsContextWithStatsCountsDiscardedLookahead(t *testing.T) {
	window := brWindow(10)
	activity := brTime(2026, time.March, 10, 12, 0)
	older := brTime(2026, time.March, 8, 12, 0)

	page1 := buildConversations(1, 20, activity)
	page2 := append(buildConversations(21, 39, activity), newConversation(40, older, older, older))

	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "1":
			writeJSON(t, w, http.StatusOK, conversationsPayload(page1...))
		case "2":
			writeJSON(t, w, http.StatusOK, conversationsPayload(page2...))
		case "3":
			http.Error(w, "página especulativa indisponível", http.StatusNotFound)
		default:
			http.Error(w, "página inesperada", http.StatusNotFound)
		}
	})
	client := newTestClient(t, server.URL, 4, 0)

	got, stats, err := client.FetchConversationsContextWithStats(context.Background(), window)
	if err != nil {
		t.Fatalf("erro de página especulativa após parada deveria ser descartado: %v", err)
	}
	if len(got) != 39 {
		t.Fatalf("esperadas 39 conversas dentro da janela, obtidas %d", len(got))
	}
	if stats.PagesFetched != 3 {
		t.Fatalf("PagesFetched = %d, esperado 3 (página 1 + lote 2..3)", stats.PagesFetched)
	}
	if stats.PagesEvaluated != 2 {
		t.Fatalf("PagesEvaluated = %d, esperado 2 (parada na página 2)", stats.PagesEvaluated)
	}
	if stats.PagesDiscarded != 1 {
		t.Fatalf("PagesDiscarded = %d, esperado 1 (lookahead da página 3)", stats.PagesDiscarded)
	}
}

func TestFetchConversationsContextWithStatsReportsStopReasons(t *testing.T) {
	window := brWindow(10)
	activity := brTime(2026, time.March, 10, 12, 0)
	older := brTime(2026, time.March, 8, 12, 0)

	cases := []struct {
		name           string
		pages          map[string][]Conversation
		wantReason     ConversationStopReason
		wantStopPage   int
		wantLastItems  int
		wantOldest     time.Time
		wantFetched    int
		wantEvaluated  int
		wantDiscarded  int
		wantConvsCount int
	}{
		{
			name: "página incompleta",
			pages: map[string][]Conversation{
				"1": buildConversations(1, 20, activity),
				"2": buildConversations(21, 40, activity),
				"3": buildConversations(41, 43, activity),
			},
			wantReason:     ConversationStopPageIncomplete,
			wantStopPage:   3,
			wantLastItems:  3,
			wantOldest:     activity,
			wantFetched:    3,
			wantEvaluated:  3,
			wantDiscarded:  0,
			wantConvsCount: 43,
		},
		{
			name: "página vazia",
			pages: map[string][]Conversation{
				"1": buildConversations(1, 20, activity),
				"2": {},
			},
			wantReason:     ConversationStopPageEmpty,
			wantStopPage:   2,
			wantLastItems:  0,
			wantOldest:     activity,
			wantFetched:    3,
			wantEvaluated:  2,
			wantDiscarded:  1,
			wantConvsCount: 20,
		},
		{
			name: "atividade anterior à janela",
			pages: map[string][]Conversation{
				"1": buildConversations(1, 20, activity),
				"2": append(buildConversations(21, 39, activity), newConversation(40, older, older, older)),
			},
			wantReason:     ConversationStopBeforeWindow,
			wantStopPage:   2,
			wantLastItems:  20,
			wantOldest:     older,
			wantFetched:    3,
			wantEvaluated:  2,
			wantDiscarded:  1,
			wantConvsCount: 39,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
				payload, ok := tc.pages[r.URL.Query().Get("page")]
				if !ok {
					http.Error(w, "página especulativa indisponível", http.StatusNotFound)
					return
				}
				writeJSON(t, w, http.StatusOK, conversationsPayload(payload...))
			})
			client := newTestClient(t, server.URL, 4, 0)

			got, stats, err := client.FetchConversationsContextWithStats(context.Background(), window)
			if err != nil {
				t.Fatalf("erro inesperado: %v", err)
			}
			if len(got) != tc.wantConvsCount {
				t.Fatalf("conversas = %d, esperado %d", len(got), tc.wantConvsCount)
			}
			if stats.StopReason != tc.wantReason {
				t.Fatalf("StopReason = %q, esperado %q", stats.StopReason, tc.wantReason)
			}
			if stats.StopPage != tc.wantStopPage {
				t.Fatalf("StopPage = %d, esperado %d", stats.StopPage, tc.wantStopPage)
			}
			if stats.LastPageItems != tc.wantLastItems {
				t.Fatalf("LastPageItems = %d, esperado %d", stats.LastPageItems, tc.wantLastItems)
			}
			if !stats.OldestActivity.Equal(tc.wantOldest) {
				t.Fatalf("OldestActivity = %s, esperado %s", stats.OldestActivity, tc.wantOldest)
			}
			if stats.PagesFetched != tc.wantFetched {
				t.Fatalf("PagesFetched = %d, esperado %d", stats.PagesFetched, tc.wantFetched)
			}
			if stats.PagesEvaluated != tc.wantEvaluated {
				t.Fatalf("PagesEvaluated = %d, esperado %d", stats.PagesEvaluated, tc.wantEvaluated)
			}
			if stats.PagesDiscarded != tc.wantDiscarded {
				t.Fatalf("PagesDiscarded = %d, esperado %d", stats.PagesDiscarded, tc.wantDiscarded)
			}
		})
	}
}

// TestFetchConversationsContextWithStatsCalibratesPageSize garante que uma API que devolve
// mais itens que pageSize (25 em vez de 20) continua paginando e para na página parcial.
func TestFetchConversationsContextWithStatsCalibratesPageSize(t *testing.T) {
	window := brWindow(10)
	activity := brTime(2026, time.March, 10, 12, 0)

	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "1":
			writeJSON(t, w, http.StatusOK, conversationsPayload(buildConversations(1, 25, activity)...))
		case "2":
			writeJSON(t, w, http.StatusOK, conversationsPayload(buildConversations(26, 30, activity)...))
		default:
			http.Error(w, "página especulativa indisponível", http.StatusNotFound)
		}
	})
	client := newTestClient(t, server.URL, 4, 0)

	got, stats, err := client.FetchConversationsContextWithStats(context.Background(), window)
	if err != nil {
		t.Fatalf("erro inesperado: %v", err)
	}
	if len(got) != 30 {
		t.Fatalf("conversas = %d, esperado 30", len(got))
	}
	if stats.StopReason != ConversationStopPageIncomplete {
		t.Fatalf("StopReason = %q, esperado %q", stats.StopReason, ConversationStopPageIncomplete)
	}
	if stats.StopPage != 2 || stats.LastPageItems != 5 {
		t.Fatalf("parada na página %d com %d itens, esperado página 2 com 5 itens", stats.StopPage, stats.LastPageItems)
	}
	if stats.PagesEvaluated != 2 || stats.PagesDiscarded != 1 {
		t.Fatalf("avaliadas = %d, descartadas = %d, esperado 2 e 1", stats.PagesEvaluated, stats.PagesDiscarded)
	}
}

// TestFetchConversationsContextWithStatsPaginatesBeyond300Pages garante que não existe
// limite artificial de páginas: com 320 páginas cheias dentro da janela, a paginação segue
// até a página vazia (critério natural de parada), sem descarte de lookahead.
func TestFetchConversationsContextWithStatsPaginatesBeyond300Pages(t *testing.T) {
	window := brWindow(10)
	activity := brTime(2026, time.March, 10, 12, 0)
	const fullPages = 320
	const perPage = 20

	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil || page < 1 {
			http.Error(w, "página inesperada", http.StatusNotFound)
			return
		}
		if page > fullPages {
			writeJSON(t, w, http.StatusOK, conversationsPayload())
			return
		}
		from := (page-1)*perPage + 1
		writeJSON(t, w, http.StatusOK, conversationsPayload(buildConversations(from, from+perPage-1, activity)...))
	})
	client := newTestClient(t, server.URL, 4, 0)

	got, stats, err := client.FetchConversationsContextWithStats(context.Background(), window)
	if err != nil {
		t.Fatalf("erro inesperado: %v", err)
	}
	if len(got) != fullPages*perPage {
		t.Fatalf("conversas = %d, esperado %d", len(got), fullPages*perPage)
	}
	if stats.StopReason != ConversationStopPageEmpty {
		t.Fatalf("StopReason = %q, esperado %q", stats.StopReason, ConversationStopPageEmpty)
	}
	if stats.StopPage != fullPages+1 {
		t.Fatalf("StopPage = %d, esperado %d", stats.StopPage, fullPages+1)
	}
	if stats.PagesFetched != fullPages+1 || stats.PagesEvaluated != fullPages+1 {
		t.Fatalf("buscadas = %d, avaliadas = %d, esperado %d em ambas", stats.PagesFetched, stats.PagesEvaluated, fullPages+1)
	}
	if stats.PagesDiscarded != 0 {
		t.Fatalf("PagesDiscarded = %d, esperado 0 (nenhuma parada antecipada)", stats.PagesDiscarded)
	}
	if !stats.OldestActivity.Equal(activity) {
		t.Fatalf("OldestActivity = %s, esperado %s", stats.OldestActivity, activity)
	}
}

// TestFetchConversationsContextWithStatsStopsOnRepeatedPage cobre o cenário em que o
// Chatwoot devolve sempre as mesmas 20 conversas (parâmetro page ignorado ou ordenamento
// por last_activity_at_desc instável em empates), todas dentro da janela. Como não há teto
// artificial de páginas, o critério pagina_repetida_sem_novos_ids é o que impede a
// paginação de seguir indefinidamente gastando requisições sem ganho: ela para na página 2
// e descarta o lookahead já buscado.
func TestFetchConversationsContextWithStatsStopsOnRepeatedPage(t *testing.T) {
	window := brWindow(10)
	activity := brTime(2026, time.March, 10, 12, 0)
	repeated := buildConversations(1, 20, activity)

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		// Ignora o parâmetro page de propósito: devolve sempre a mesma página cheia.
		writeJSON(t, w, http.StatusOK, conversationsPayload(repeated...))
	})
	client := newTestClient(t, server.URL, 4, 0)

	got, stats, err := client.FetchConversationsContextWithStats(context.Background(), window)
	if err != nil {
		t.Fatalf("erro inesperado: %v", err)
	}
	if len(got) != len(repeated) {
		t.Fatalf("conversas = %d, esperado %d (sem duplicatas)", len(got), len(repeated))
	}
	if stats.StopReason != ConversationStopPageRepeated {
		t.Fatalf("StopReason = %q, esperado %q", stats.StopReason, ConversationStopPageRepeated)
	}
	if stats.StopPage != 2 {
		t.Fatalf("StopPage = %d, esperado 2", stats.StopPage)
	}
	if stats.PagesEvaluated != 2 {
		t.Fatalf("PagesEvaluated = %d, esperado 2", stats.PagesEvaluated)
	}
	if stats.PagesFetched != 3 || stats.PagesDiscarded != 1 {
		t.Fatalf("buscadas = %d, descartadas = %d, esperado 3 e 1 (lookahead da página 3)", stats.PagesFetched, stats.PagesDiscarded)
	}
	if got := len(recorder.snapshot()); got != 3 {
		t.Fatalf("requisições de página = %d, esperado 3 (não deve seguir paginando após a repetição)", got)
	}
}

// TestFetchConversationsContextWithStatsContinuesOnPartialOverlap garante que uma página
// cheia com interseção parcial (alguns IDs repetidos, outros novos) continua a paginação.
func TestFetchConversationsContextWithStatsContinuesOnPartialOverlap(t *testing.T) {
	window := brWindow(10)
	activity := brTime(2026, time.March, 10, 12, 0)

	pages := map[string][]Conversation{
		// Página 2 repete 10 IDs da página 1 e traz 10 novos (20 itens, página cheia).
		"1": buildConversations(1, 20, activity),
		"2": buildConversations(11, 30, activity),
		"3": buildConversations(31, 33, activity),
	}

	server, _ := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		payload, ok := pages[r.URL.Query().Get("page")]
		if !ok {
			http.Error(w, "página inesperada", http.StatusNotFound)
			return
		}
		writeJSON(t, w, http.StatusOK, conversationsPayload(payload...))
	})
	client := newTestClient(t, server.URL, 4, 0)

	got, stats, err := client.FetchConversationsContextWithStats(context.Background(), window)
	if err != nil {
		t.Fatalf("erro inesperado: %v", err)
	}
	if len(got) != 33 {
		t.Fatalf("conversas = %d, esperado 33 (1..33 sem duplicatas)", len(got))
	}
	if stats.StopReason != ConversationStopPageIncomplete {
		t.Fatalf("StopReason = %q, esperado %q", stats.StopReason, ConversationStopPageIncomplete)
	}
	if stats.StopPage != 3 {
		t.Fatalf("StopPage = %d, esperado 3", stats.StopPage)
	}
}
