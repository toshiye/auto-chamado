package chatwoot

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// contactConversationsPayload empacota conversas no formato da listagem por contato.
func contactConversationsPayload(convs ...Conversation) map[string]interface{} {
	return map[string]interface{}{"payload": convs}
}

func TestSetConversationPageLookaheadClampsAndRestoresDefault(t *testing.T) {
	client := newTestClient(t, "http://127.0.0.1:1", 5, 0)

	if got := client.effectivePageLookahead(); got != conversationPageLookahead {
		t.Fatalf("lookahead default = %d, esperado %d", got, conversationPageLookahead)
	}

	client.SetConversationPageLookahead(1)
	if got := client.effectivePageLookahead(); got != 1 {
		t.Fatalf("lookahead configurado = %d, esperado 1", got)
	}

	client.SetConversationPageLookahead(99)
	if got := client.effectivePageLookahead(); got != maxConversationPageLookahead {
		t.Fatalf("lookahead deveria ser limitado a %d, obtido %d", maxConversationPageLookahead, got)
	}

	client.SetConversationPageLookahead(0)
	if got := client.effectivePageLookahead(); got != conversationPageLookahead {
		t.Fatalf("lookahead zero deveria restaurar o default, obtido %d", got)
	}
}

// TestFetchConversationsLookaheadSequencialNaoDesperdicaPaginas cobre o ajuste de custo da
// paginação: com lookahead 1 (sequencial) o mesmo cenário que descarta 1 página especulativa
// no default passa a buscar exatamente as páginas necessárias.
func TestFetchConversationsLookaheadSequencialNaoDesperdicaPaginas(t *testing.T) {
	window := brWindow(10)
	activity := brTime(2026, time.March, 10, 12, 0)
	older := brTime(2026, time.March, 8, 12, 0)

	page1 := buildConversations(1, 20, activity)
	page2 := append(buildConversations(21, 39, activity), newConversation(40, older, older, older))

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "1":
			writeJSON(t, w, http.StatusOK, conversationsPayload(page1...))
		case "2":
			writeJSON(t, w, http.StatusOK, conversationsPayload(page2...))
		default:
			http.Error(w, "página especulativa indisponível", http.StatusNotFound)
		}
	})

	client := newTestClient(t, server.URL, 4, 0)
	client.SetConversationPageLookahead(1)

	got, stats, err := client.FetchConversationsContextWithStats(context.Background(), window)
	if err != nil {
		t.Fatalf("erro inesperado: %v", err)
	}
	if len(got) != 39 {
		t.Fatalf("conversas = %d, esperado 39", len(got))
	}
	if stats.PagesFetched != 2 || stats.PagesEvaluated != 2 {
		t.Fatalf("buscadas = %d, avaliadas = %d, esperado 2 em ambas", stats.PagesFetched, stats.PagesEvaluated)
	}
	if stats.PagesDiscarded != 0 {
		t.Fatalf("PagesDiscarded = %d, esperado 0 na paginação sequencial", stats.PagesDiscarded)
	}
	if stats.StopReason != ConversationStopBeforeWindow || stats.StopPage != 2 {
		t.Fatalf("parada = %q na página %d, esperado %q na página 2", stats.StopReason, stats.StopPage, ConversationStopBeforeWindow)
	}
	if reqs := len(recorder.snapshot()); reqs != 2 {
		t.Fatalf("requisições de página = %d, esperado 2 (sem lookahead)", reqs)
	}
}

// TestFetchConversationsLookaheadDefaultMantemResultado garante que o ajuste do lookahead não
// altera o resultado da listagem: default e sequencial devolvem as mesmas conversas.
func TestFetchConversationsLookaheadDefaultMantemResultado(t *testing.T) {
	window := brWindow(10)
	activity := brTime(2026, time.March, 10, 12, 0)

	build := func() (*Client, func()) {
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
		return newTestClient(t, server.URL, 4, 0), server.Close
	}

	clientDefault, closeDefault := build()
	defer closeDefault()
	defaultConvs, _, err := clientDefault.FetchConversationsContextWithStats(context.Background(), window)
	if err != nil {
		t.Fatalf("erro inesperado (default): %v", err)
	}

	clientSequential, closeSequential := build()
	defer closeSequential()
	clientSequential.SetConversationPageLookahead(1)
	sequentialConvs, _, err := clientSequential.FetchConversationsContextWithStats(context.Background(), window)
	if err != nil {
		t.Fatalf("erro inesperado (sequencial): %v", err)
	}

	if len(defaultConvs) != len(sequentialConvs) {
		t.Fatalf("quantidade de conversas difere: default=%d sequencial=%d", len(defaultConvs), len(sequentialConvs))
	}
	for i := range defaultConvs {
		if defaultConvs[i].ID != sequentialConvs[i].ID {
			t.Fatalf("ordem/IDs diferem na posição %d: default=%d sequencial=%d", i, defaultConvs[i].ID, sequentialConvs[i].ID)
		}
	}
}

// TestFetchContactConversationsCalibratesPageSize garante que o fallback histórico usa o
// tamanho real da página devolvida pela API: com 25 itens por página, a última página com 20
// itens é reconhecida como final e nenhuma requisição extra é feita.
func TestFetchContactConversationsCalibratesPageSize(t *testing.T) {
	activity := brTime(2026, time.March, 10, 12, 0)

	pages := map[string][]Conversation{
		"1": buildConversations(1, 25, activity),
		"2": buildConversations(26, 45, activity),
	}

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		payload, ok := pages[page]
		if !ok {
			http.Error(w, "página inesperada", http.StatusNotFound)
			return
		}
		writeJSON(t, w, http.StatusOK, contactConversationsPayload(payload...))
	})

	client := newTestClient(t, server.URL, 5, 0)
	got, err := client.FetchContactConversationsContext(context.Background(), 77, 50)
	if err != nil {
		t.Fatalf("erro inesperado: %v", err)
	}
	if len(got) != 45 {
		t.Fatalf("conversas = %d, esperado 45", len(got))
	}

	reqs := recorder.snapshot()
	if len(reqs) != 2 {
		t.Fatalf("requisições de página = %d, esperado 2 (parada na página final de 20 itens): %v", len(reqs), reqs)
	}
	for i, want := range []string{"contacts/77/conversations", "page=2"} {
		if i == 1 {
			found := false
			for _, url := range reqs {
				if strings.Contains(url, want) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("nenhuma requisição contém %q: %v", want, reqs)
			}
			continue
		}
		if !strings.Contains(reqs[0], want) {
			t.Fatalf("primeira requisição deveria conter %q: %v", want, reqs[0])
		}
	}
}

// TestFetchContactConversationsStopsWhenMaxConversationsReached garante que o teto de
// conversas por contato continua valendo (sem páginas extras).
func TestFetchContactConversationsStopsWhenMaxConversationsReached(t *testing.T) {
	activity := brTime(2026, time.March, 10, 12, 0)

	server, recorder := newJSONServer(t, func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		switch page {
		case "", "1":
			writeJSON(t, w, http.StatusOK, contactConversationsPayload(buildConversations(1, 20, activity)...))
		case "2":
			writeJSON(t, w, http.StatusOK, contactConversationsPayload(buildConversations(21, 40, activity)...))
		default:
			http.Error(w, "página inesperada", http.StatusNotFound)
		}
	})

	client := newTestClient(t, server.URL, 5, 0)
	got, err := client.FetchContactConversationsContext(context.Background(), 77, 10)
	if err != nil {
		t.Fatalf("erro inesperado: %v", err)
	}
	if len(got) != 10 {
		t.Fatalf("conversas = %d, esperado 10 (teto)", len(got))
	}
	if reqs := recorder.snapshot(); len(reqs) != 1 {
		t.Fatalf("requisições de página = %d, esperado 1 (teto atingido na primeira página)", len(reqs))
	}
}

func TestAdvanceContactPageSizeNuncaDiminuiOTamanhoEfetivo(t *testing.T) {
	if got := advanceContactPageSize(20, 15); got != 20 {
		t.Fatalf("página menor não pode reduzir o tamanho efetivo, obtido %d", got)
	}
	if got := advanceContactPageSize(20, 25); got != 25 {
		t.Fatalf("página maior deveria calibrar o tamanho efetivo para 25, obtido %d", got)
	}
	if got := advanceContactPageSize(25, 20); got != 25 {
		t.Fatalf("tamanho efetivo calibrado deveria ser preservado, obtido %d", got)
	}
}
