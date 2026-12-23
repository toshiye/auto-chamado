package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"autochamados/internal/chatwoot"
	"autochamados/internal/config"
	"autochamados/internal/llm"
)

const (
	historyTestCNPJ           = "11.222.333/0001-81"
	historyTestCNPJClean      = "11222333000181"
	historyTestAccountID      = 1
	historyTestRequestTimeout = 5 * time.Second
)

// fakeHistoryServer simula os endpoints do Chatwoot usados no fallback de CNPJ:
// atributos cadastrais e conversas do contato. Cada busca de histórico faz exatamente
// uma chamada a /contacts/{id}/conversations (a listagem volta vazia), então esse
// endpoint é usado para contar buscas efetivas e medir a concorrência real.
type fakeHistoryServer struct {
	cnpjByContact map[int]string
	delay         time.Duration

	mu          sync.Mutex
	calls       map[int]int
	inFlight    int
	maxInFlight int
}

func newFakeHistoryServer(t *testing.T, cnpjByContact map[int]string, delay time.Duration) (*chatwoot.Client, *fakeHistoryServer) {
	t.Helper()

	fake := &fakeHistoryServer{
		cnpjByContact: cnpjByContact,
		delay:         delay,
		calls:         make(map[int]int),
	}

	server := httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(server.Close)

	client := chatwoot.NewClient(&http.Client{Timeout: historyTestRequestTimeout}, &config.Config{
		ChatwootURL:       server.URL,
		ChatwootAccountID: historyTestAccountID,
	})
	return client, fake
}

func (f *fakeHistoryServer) handle(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// api / v1 / accounts / 1 / contacts / {id} [ / conversations ]
	if len(parts) < 6 || parts[2] != "accounts" || parts[4] != "contacts" {
		http.NotFound(w, r)
		return
	}
	contactID, err := strconv.Atoi(parts[5])
	if err != nil {
		http.NotFound(w, r)
		return
	}

	if strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/conversations") {
		f.trackLookup(contactID)
		if f.delay > 0 {
			time.Sleep(f.delay)
		}
		f.releaseLookup()
		writeHistoryJSON(w, map[string]interface{}{
			"data": map[string]interface{}{"payload": []interface{}{}},
		})
		return
	}

	attrs := map[string]interface{}{
		"id":   contactID,
		"name": fmt.Sprintf("Contato %d", contactID),
	}
	if cnpj, ok := f.cnpjByContact[contactID]; ok && cnpj != "" {
		attrs["additional_attributes"] = map[string]interface{}{"cnpj": cnpj}
	}
	writeHistoryJSON(w, attrs)
}

func (f *fakeHistoryServer) trackLookup(contactID int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[contactID]++
	f.inFlight++
	if f.inFlight > f.maxInFlight {
		f.maxInFlight = f.inFlight
	}
}

func (f *fakeHistoryServer) releaseLookup() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inFlight--
}

func (f *fakeHistoryServer) callsFor(contactID int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[contactID]
}

func (f *fakeHistoryServer) peakConcurrency() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxInFlight
}

func writeHistoryJSON(w http.ResponseWriter, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(body)
}

// TestContactHistoryCacheReusesResults garante que o mesmo contact_id não volta ao
// Chatwoot: resultados positivos (com CNPJ) e negativos (sem CNPJ) ficam memorizados.
func TestContactHistoryCacheReusesResults(t *testing.T) {
	client, fake := newFakeHistoryServer(t, map[int]string{101: historyTestCNPJ}, 0)
	cache := newContactHistoryCache(client, context.Background(), 2)
	lookup := cache.Lookup()

	history, found, err := lookup(101, 999, 0, llm.ExtractCNPJInText)
	if err != nil {
		t.Fatalf("lookup positivo retornou erro: %v", err)
	}
	if found != historyTestCNPJClean {
		t.Fatalf("found = %q, esperado %q", found, historyTestCNPJClean)
	}
	if history == nil || history.ContactID != 101 {
		t.Fatalf("histórico inesperado: %+v", history)
	}

	if _, found, err = lookup(101, 999, 0, llm.ExtractCNPJInText); err != nil || found != historyTestCNPJClean {
		t.Fatalf("segundo lookup positivo = %q (err=%v), esperado vir do cache", found, err)
	}

	for i := 0; i < 2; i++ {
		_, found, err = lookup(202, 888, 0, llm.ExtractCNPJInText)
		if err != nil {
			t.Fatalf("lookup negativo %d retornou erro: %v", i, err)
		}
		if found != "" {
			t.Fatalf("lookup negativo %d encontrou CNPJ inesperado: %q", i, found)
		}
	}

	if got := fake.callsFor(101); got != 1 {
		t.Fatalf("buscas do contato 101 = %d, esperado 1", got)
	}
	if got := fake.callsFor(202); got != 1 {
		t.Fatalf("buscas do contato 202 = %d, esperado 1 (negativo memorizado)", got)
	}

	stats := cache.Snapshot()
	if stats.Contacts != 2 || stats.Calls != 2 || stats.Hits != 2 {
		t.Fatalf("snapshot = %+v, esperado 2 contatos, 2 chamadas e 2 hits", stats)
	}
	if stats.Timing.Runs != 2 || stats.Timing.Total <= 0 {
		t.Fatalf("timing = %+v, esperado 2 buscas medidas", stats.Timing)
	}
}

// TestContactHistoryCachePrefetchBoundsConcurrency garante que o prefetch respeita o
// limite de concorrência, colapsa contact_ids repetidos e não repete contatos já em cache.
func TestContactHistoryCachePrefetchBoundsConcurrency(t *testing.T) {
	const contacts = 6
	const concurrency = 2

	client, fake := newFakeHistoryServer(t, nil, 30*time.Millisecond)
	cache := newContactHistoryCache(client, context.Background(), concurrency)

	requests := make([]contactHistoryRequest, 0, contacts+2)
	for i := 0; i < contacts; i++ {
		contactID := 100 + i
		requests = append(requests, contactHistoryRequest{ContactID: contactID, ExcludeConversationID: 1000 + i})
	}
	// Duplicados do mesmo contact_id e contact_id inválido devem ser ignorados.
	requests = append(requests,
		contactHistoryRequest{ContactID: 100, ExcludeConversationID: 2000},
		contactHistoryRequest{ContactID: 0, ExcludeConversationID: 2001},
	)

	cache.Prefetch(requests)

	for i := 0; i < contacts; i++ {
		if got := fake.callsFor(100 + i); got != 1 {
			t.Fatalf("buscas do contato %d = %d, esperado 1", 100+i, got)
		}
	}
	if fake.callsFor(0) != 0 {
		t.Fatalf("contact_id inválido não deveria gerar busca")
	}
	if peak := fake.peakConcurrency(); peak > concurrency {
		t.Fatalf("concorrência máxima = %d, esperado no máximo %d", peak, concurrency)
	} else if peak < 1 {
		t.Fatalf("concorrência máxima = %d, esperado ao menos 1 busca em andamento", peak)
	}

	stats := cache.Snapshot()
	if stats.Contacts != contacts || stats.Calls != contacts {
		t.Fatalf("snapshot = %+v, esperado %d contatos e %d chamadas", stats, contacts, contacts)
	}
	if stats.Hits != 0 {
		t.Fatalf("hits = %d, esperado 0 antes de qualquer lookup", stats.Hits)
	}
	// O wall-clock da fase de prefetch é medido à parte da soma das chamadas concorrentes.
	if stats.Duration <= 0 {
		t.Fatalf("Duration (wall-clock do prefetch) = %v, esperado > 0", stats.Duration)
	}

	// Segundo prefetch com os mesmos contatos não deve gerar nenhuma nova busca.
	cache.Prefetch(requests)
	for i := 0; i < contacts; i++ {
		if got := fake.callsFor(100 + i); got != 1 {
			t.Fatalf("após segundo prefetch, buscas do contato %d = %d, esperado 1", 100+i, got)
		}
	}

	// O lookup do funil depois do prefetch é atendido pelo cache.
	_, found, err := cache.Lookup()(100, 1000, 0, llm.ExtractCNPJInText)
	if err != nil {
		t.Fatalf("lookup pós-prefetch retornou erro: %v", err)
	}
	if found != "" {
		t.Fatalf("found = %q, esperado vazio (contato sem CNPJ)", found)
	}
	after := cache.Snapshot()
	if after.Calls != contacts || after.Hits != 1 {
		t.Fatalf("snapshot pós-lookup = %+v, esperado %d chamadas e 1 hit", after, contacts)
	}
}

// TestContactHistoryCacheSingleFlight garante que duas consultas simultâneas do mesmo
// contato geram apenas uma busca no Chatwoot.
func TestContactHistoryCacheSingleFlight(t *testing.T) {
	client, fake := newFakeHistoryServer(t, map[int]string{303: historyTestCNPJ}, 80*time.Millisecond)
	cache := newContactHistoryCache(client, context.Background(), 4)
	lookup := cache.Lookup()

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		results []string
		errs    []error
	)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, found, err := lookup(303, 0, 0, llm.ExtractCNPJInText)
			mu.Lock()
			defer mu.Unlock()
			results = append(results, found)
			errs = append(errs, err)
		}()
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d retornou erro: %v", i, err)
		}
	}
	for i, found := range results {
		if found != historyTestCNPJClean {
			t.Fatalf("goroutine %d: found = %q, esperado %q", i, found, historyTestCNPJClean)
		}
	}
	if got := fake.callsFor(303); got != 1 {
		t.Fatalf("buscas do contato 303 = %d, esperado 1 (single-flight)", got)
	}

	stats := cache.Snapshot()
	if stats.Calls != 1 || stats.Contacts != 1 {
		t.Fatalf("snapshot = %+v, esperado 1 chamada e 1 contato", stats)
	}
	if stats.Hits != 1 {
		t.Fatalf("hits = %d, esperado 1 (a segunda goroutine colapsa na primeira)", stats.Hits)
	}
}

// TestContactHistoryCacheDoesNotCacheErrors garante que falhas não ficam memorizadas e
// permitem nova tentativa no mesmo ciclo.
func TestContactHistoryCacheDoesNotCacheErrors(t *testing.T) {
	client, fake := newFakeHistoryServer(t, nil, 0)
	cache := newContactHistoryCache(client, context.Background(), 2)
	lookup := cache.Lookup()

	for i := 0; i < 2; i++ {
		if _, _, err := lookup(0, 0, 0, llm.ExtractCNPJInText); err == nil {
			t.Fatalf("tentativa %d deveria retornar erro para contact_id inválido", i)
		}
	}

	stats := cache.Snapshot()
	if stats.Contacts != 0 {
		t.Fatalf("contatos memorizados = %d, esperado 0 (erros não são cacheados)", stats.Contacts)
	}
	if stats.Calls != 2 {
		t.Fatalf("chamadas = %d, esperado 2 (cada erro refaz a tentativa)", stats.Calls)
	}
	if peak := fake.peakConcurrency(); peak != 0 {
		t.Fatalf("servidor recebeu %d buscas, esperado 0 (erro ocorre antes do HTTP)", peak)
	}
	if stats.Hits != 0 {
		t.Fatalf("hits = %d, esperado 0", stats.Hits)
	}
}

// TestContactHistoryCachePrefetchSkipsOnCancelledContext garante que o prefetch não
// dispara buscas quando o contexto do ciclo já está cancelado.
func TestContactHistoryCachePrefetchSkipsOnCancelledContext(t *testing.T) {
	client, fake := newFakeHistoryServer(t, nil, 0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cache := newContactHistoryCache(client, ctx, 2)
	cache.Prefetch([]contactHistoryRequest{
		{ContactID: 401, ExcludeConversationID: 1},
		{ContactID: 402, ExcludeConversationID: 2},
	})

	for _, contactID := range []int{401, 402} {
		if got := fake.callsFor(contactID); got != 0 {
			t.Fatalf("buscas do contato %d = %d, esperado 0 com contexto cancelado", contactID, got)
		}
	}
	if stats := cache.Snapshot(); stats.Contacts != 0 || stats.Calls != 0 {
		t.Fatalf("snapshot = %+v, esperado cache vazio com contexto cancelado", stats)
	}
}

// TestContactHistoryCacheLookupDuringPrefetchReusesInFlightCall garante que um lookup do
// funil disparado enquanto o prefetch ainda busca o mesmo contato aproveita a chamada em
// andamento (single-flight), sem duplicar a requisição ao Chatwoot.
func TestContactHistoryCacheLookupDuringPrefetchReusesInFlightCall(t *testing.T) {
	client, fake := newFakeHistoryServer(t, map[int]string{501: historyTestCNPJ}, 60*time.Millisecond)
	cache := newContactHistoryCache(client, context.Background(), 2)

	done := make(chan struct{})
	go func() {
		defer close(done)
		cache.Prefetch([]contactHistoryRequest{
			{ContactID: 501, ExcludeConversationID: 1},
			{ContactID: 502, ExcludeConversationID: 2},
			{ContactID: 503, ExcludeConversationID: 3},
		})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for fake.callsFor(501) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if fake.callsFor(501) == 0 {
		t.Fatal("prefetch não iniciou a busca do contato 501")
	}

	_, found, err := cache.Lookup()(501, 1, 0, llm.ExtractCNPJInText)
	if err != nil {
		t.Fatalf("lookup concorrente retornou erro: %v", err)
	}
	if found != historyTestCNPJClean {
		t.Fatalf("found = %q, esperado %q", found, historyTestCNPJClean)
	}
	<-done

	if got := fake.callsFor(501); got != 1 {
		t.Fatalf("buscas do contato 501 = %d, esperado 1 (lookup colapsa na busca do prefetch)", got)
	}
	stats := cache.Snapshot()
	if stats.Contacts != 3 || stats.Calls != 3 {
		t.Fatalf("snapshot = %+v, esperado 3 contatos e 3 chamadas", stats)
	}
	if stats.Hits != 1 {
		t.Fatalf("hits = %d, esperado 1 (lookup concorrente atendido pelo single-flight)", stats.Hits)
	}
}

// TestCollectContactHistoryRequests seleciona apenas conversas sem CNPJ na conversa atual,
// com contact_id válido e sem erro de leitura de mensagens.
func TestCollectContactHistoryRequests(t *testing.T) {
	comCNPJ := []chatwoot.Message{{Content: "Segue meu CNPJ " + historyTestCNPJ}}
	semCNPJ := []chatwoot.Message{{Content: "Bom dia, preciso de ajuda com o sistema"}}

	fetched := []fetchedConversation{
		{conv: chatwoot.Conversation{ID: 11, ContactID: 101}, messages: semCNPJ},
		{conv: chatwoot.Conversation{ID: 12, ContactID: 102}, messages: comCNPJ},
		{conv: chatwoot.Conversation{ID: 13}, messages: semCNPJ},
		{conv: chatwoot.Conversation{ID: 14, ContactID: 104}, messages: semCNPJ, err: errors.New("falha ao ler mensagens")},
	}

	if needsContactHistoryLookup(fetched[0].conv, fetched[0].messages) != true {
		t.Fatal("conversa sem CNPJ e com contact_id deveria exigir histórico")
	}
	if needsContactHistoryLookup(fetched[1].conv, fetched[1].messages) {
		t.Fatal("conversa com CNPJ válido não deveria consultar o histórico")
	}
	if needsContactHistoryLookup(fetched[2].conv, fetched[2].messages) {
		t.Fatal("conversa sem contact_id não deveria consultar o histórico")
	}

	requests := collectContactHistoryRequests(fetched)
	if len(requests) != 1 {
		t.Fatalf("requisições = %+v, esperado apenas a conversa 11", requests)
	}
	if requests[0].ContactID != 101 || requests[0].ExcludeConversationID != 11 {
		t.Fatalf("requisição = %+v, esperado contato 101 excluindo a conversa 11", requests[0])
	}
}
