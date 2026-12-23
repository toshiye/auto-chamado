package erp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"autochamados/internal/config"
	"autochamados/internal/storage"
)

// TestSyncAndCleanRangeRespectsWindowCeiling garante o teto da janela no ERP: a listagem
// é decrescente por dataChamado, então itens mais recentes que endDate devem ser ignorados
// (contabilizados como fora da janela, sem indexar nem excluir), itens dentro da janela são
// indexados e um item anterior a startDate interrompe a paginação.
func TestSyncAndCleanRangeRespectsWindowCeiling(t *testing.T) {
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	items := []atendimentoItem{
		{ID: 901, DataChamado: "2026-10-20", LinkWhatsapp: stringPtr("http://chat.local/app/accounts/1/conversations/100")},
		{ID: 902, DataChamado: "2026-10-07", LinkWhatsapp: stringPtr("http://chat.local/app/accounts/1/conversations/101")},
		{ID: 903, DataChamado: "2026-10-05", LinkWhatsapp: stringPtr("http://chat.local/app/accounts/1/conversations/102")},
	}

	var pageRequests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&pageRequests, 1)
		w.Header().Set("Content-Type", "application/json")
		body, _ := json.Marshal(map[string]interface{}{
			"items":        items,
			"totalPaginas": 5,
		})
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)

	client := &Client{httpClient: server.Client(), baseURL: server.URL}
	start := time.Date(2026, 10, 7, 0, 0, 0, 0, config.BrLocation)
	end := time.Date(2026, 10, 7, 23, 59, 59, 0, config.BrLocation)

	result, err := client.SyncAndCleanRange(store, start, end, false)
	if err != nil {
		t.Fatalf("SyncAndCleanRange retornou erro inesperado: %v", err)
	}

	if result.PagesScanned != 1 {
		t.Fatalf("PagesScanned = %d, esperado 1 (parada ao alcançar item anterior a startDate)", result.PagesScanned)
	}
	if result.Scanned != 3 {
		t.Fatalf("Scanned = %d, esperado 3", result.Scanned)
	}
	if result.OutsideWindow != 2 {
		t.Fatalf("OutsideWindow = %d, esperado 2 (item 901 após endDate + item 903 antes de startDate)", result.OutsideWindow)
	}
	if result.Indexed != 1 {
		t.Fatalf("Indexed = %d, esperado 1 (apenas o item 902 dentro da janela)", result.Indexed)
	}
	if reqs := atomic.LoadInt32(&pageRequests); reqs != 1 {
		t.Fatalf("requisições de página = %d, esperado 1", reqs)
	}

	if got, err := store.GetTicket(101); err != nil {
		t.Fatalf("GetTicket(101): %v", err)
	} else if got == nil || got.ERPTicketID != 902 {
		t.Fatalf("conversa 101 deveria estar indexada ao atendimento 902, obtido %+v", got)
	}
	for _, chatwootID := range []int{100, 102} {
		if got, err := store.GetTicket(chatwootID); err != nil {
			t.Fatalf("GetTicket(%d): %v", chatwootID, err)
		} else if got != nil {
			t.Fatalf("conversa %d está fora da janela e não deveria estar indexada, obtido %+v", chatwootID, got)
		}
	}
}
