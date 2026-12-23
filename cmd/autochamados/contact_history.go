package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	"autochamados/internal/chatwoot"
	"autochamados/internal/llm"
)

// defaultHistoryLookupConcurrency é a concorrência padrão das buscas de histórico de
// contato no fallback de CNPJ quando worker_thread_percent não está configurado.
const defaultHistoryLookupConcurrency = 4

// contactHistoryRequest representa uma conversa que precisa do fallback de CNPJ no
// histórico do contato. ExcludeConversationID evita reler a conversa atual, que já foi
// varrida na etapa corrente do funil.
type contactHistoryRequest struct {
	ContactID             int
	ExcludeConversationID int
}

// contactHistoryLookupResult é o resultado já resolvido de uma busca de histórico.
type contactHistoryLookupResult struct {
	history *chatwoot.ContactHistory
	found   string
	err     error
}

// contactHistoryCall coordena chamadas concorrentes para o mesmo contato (single-flight).
type contactHistoryCall struct {
	done chan struct{}
	res  *contactHistoryLookupResult
}

// contactHistoryStats consolida o uso do cache de histórico do contato no ciclo.
type contactHistoryStats struct {
	// Contacts é quantos contatos distintos têm resultado memorizado no cache.
	Contacts int
	// Calls é quantas buscas efetivas foram feitas ao Chatwoot.
	Calls int
	// Hits é quantos lookups foram atendidos pelo cache (positivos e negativos).
	Hits int
	// Timing é o custo das buscas efetivas (hits não entram). Total é a SOMA das
	// chamadas concorrentes e pode exceder o wall-clock da fase.
	Timing timingSnapshot
	// Duration é o tempo de parede (wall-clock) da fase de prefetch (busca paralela no
	// histórico do contato). É o único valor que pode ser subtraído do total pré-LLM.
	Duration time.Duration
}

// contactHistoryCache memoiza o fallback de CNPJ no histórico do contato por contact_id
// durante um ciclo: resultados positivos (CNPJ encontrado) e negativos (contato sem CNPJ)
// são reaproveitados, evitando repetir as mesmas chamadas HTTP para o mesmo contato.
type contactHistoryCache struct {
	client      *chatwoot.Client
	ctx         context.Context
	concurrency int

	mu      sync.Mutex
	entries map[int]*contactHistoryLookupResult
	pending map[int]*contactHistoryCall

	calls  int
	hits   int
	timing timingCounter
	// prefetchDuration é o tempo de parede (wall-clock) acumulado das chamadas a Prefetch.
	prefetchDuration time.Duration
}

// newContactHistoryCache cria o cache para um ciclo. concurrency <= 0 vira 1.
func newContactHistoryCache(client *chatwoot.Client, ctx context.Context, concurrency int) *contactHistoryCache {
	if ctx == nil {
		ctx = context.Background()
	}
	if concurrency < 1 {
		concurrency = 1
	}
	return &contactHistoryCache{
		client:      client,
		ctx:         ctx,
		concurrency: concurrency,
		entries:     make(map[int]*contactHistoryLookupResult),
		pending:     make(map[int]*contactHistoryCall),
	}
}

// Lookup devolve o llm.HistoryLookup respaldado pelo cache. O resultado memorizado
// (inclusive o negativo, sem CNPJ) é devolvido sem nova chamada ao Chatwoot; erros não
// são memorizados para permitir nova tentativa em outro ponto do funil.
func (c *contactHistoryCache) Lookup() llm.HistoryLookup {
	return func(contactID, excludeConversationID, maxConversations int, extract func(string) (string, bool)) (*chatwoot.ContactHistory, string, error) {
		if c == nil || c.client == nil {
			return nil, "", fmt.Errorf("cliente do Chatwoot indisponível para o histórico do contato %d", contactID)
		}
		res := c.resolve(contactID, excludeConversationID, maxConversations, extract)
		if res == nil {
			return nil, "", nil
		}
		return res.history, res.found, res.err
	}
}

// resolve procura primeiro no cache; em caso de miss executa a busca (deduplicando
// chamadas simultâneas para o mesmo contato) e memoriza o resultado sem erro.
func (c *contactHistoryCache) resolve(contactID, excludeConversationID, maxConversations int, extract func(string) (string, bool)) *contactHistoryLookupResult {
	c.mu.Lock()
	if res, ok := c.entries[contactID]; ok {
		c.hits++
		c.mu.Unlock()
		return res
	}
	if call, ok := c.pending[contactID]; ok {
		c.mu.Unlock()
		<-call.done
		c.mu.Lock()
		c.hits++
		c.mu.Unlock()
		return call.res
	}
	call := &contactHistoryCall{done: make(chan struct{})}
	c.pending[contactID] = call
	c.mu.Unlock()

	startedAt := time.Now()
	history, found, err := c.client.FindInContactHistoryContext(c.ctx, contactID, excludeConversationID, maxConversations, extract)
	elapsed := time.Since(startedAt)

	res := &contactHistoryLookupResult{history: history, found: found, err: err}

	c.mu.Lock()
	c.calls++
	c.timing.observe(elapsed, fmt.Sprintf("contato %d", contactID))
	if err == nil {
		// Resultado negativo (sem CNPJ) também é memorizado: o contato não será
		// consultado de novo neste ciclo.
		c.entries[contactID] = res
	}
	delete(c.pending, contactID)
	c.mu.Unlock()

	call.res = res
	close(call.done)
	return res
}

// Prefetch executa em paralelo, com concorrência limitada e respeitando o contexto do
// ciclo, as buscas de histórico ainda não memorizadas. Requisições duplicadas do mesmo
// contact_id são colapsadas antes de disparar as goroutines.
func (c *contactHistoryCache) Prefetch(requests []contactHistoryRequest) {
	if c == nil || c.client == nil || len(requests) == 0 {
		return
	}

	// Wall-clock da fase: é o valor usado no breakdown pré-LLM (a soma das chamadas em
	// Timing.Total é concorrente e pode exceder este tempo).
	prefetchStarted := time.Now()
	defer func() {
		c.mu.Lock()
		c.prefetchDuration += time.Since(prefetchStarted)
		c.mu.Unlock()
	}()

	unique := make([]contactHistoryRequest, 0, len(requests))
	seen := make(map[int]bool, len(requests))
	for _, req := range requests {
		if req.ContactID <= 0 || seen[req.ContactID] {
			continue
		}
		seen[req.ContactID] = true

		c.mu.Lock()
		_, cached := c.entries[req.ContactID]
		c.mu.Unlock()
		if cached {
			continue
		}
		unique = append(unique, req)
	}
	if len(unique) == 0 {
		return
	}

	workers := c.concurrency
	if workers > len(unique) {
		workers = len(unique)
	}

	indexes := make(chan int)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for idx := range indexes {
				if c.ctx.Err() != nil {
					continue
				}
				req := unique[idx]
				c.resolve(req.ContactID, req.ExcludeConversationID, 0, llm.ExtractCNPJInText)
			}
		}()
	}
	for idx := range unique {
		indexes <- idx
	}
	close(indexes)
	wg.Wait()
}

// Snapshot devolve um retrato consistente das métricas de cache e de timing.
func (c *contactHistoryCache) Snapshot() contactHistoryStats {
	if c == nil {
		return contactHistoryStats{}
	}
	c.mu.Lock()
	stats := contactHistoryStats{
		Contacts: len(c.entries),
		Calls:    c.calls,
		Hits:     c.hits,
		Duration: c.prefetchDuration,
	}
	c.mu.Unlock()
	stats.Timing = c.timing.snapshot()
	return stats
}

// collectContactHistoryRequests seleciona as conversas que precisam do fallback de CNPJ no
// histórico do contato (sem CNPJ na conversa atual e com contact_id válido).
func collectContactHistoryRequests(fetched []fetchedConversation) []contactHistoryRequest {
	requests := make([]contactHistoryRequest, 0, len(fetched))
	for _, item := range fetched {
		if item.err != nil {
			continue
		}
		if !needsContactHistoryLookup(item.conv, item.messages) {
			continue
		}
		requests = append(requests, contactHistoryRequest{
			ContactID:             chatwoot.ContactIDOf(item.conv),
			ExcludeConversationID: item.conv.ID,
		})
	}
	return requests
}

// needsContactHistoryLookup informa se a conversa atual não traz CNPJ válido e precisa
// consultar o histórico do contato.
func needsContactHistoryLookup(conv chatwoot.Conversation, messages []chatwoot.Message) bool {
	res := llm.ResolveCNPJ(conv, messages, nil)
	return !res.Found() && res.ContactID > 0
}
