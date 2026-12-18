package erp

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestPatchOrPutTicketPrefersPatch garante que o PATCH é o verbo primário de atualização.
func TestPatchOrPutTicketPrefersPatch(t *testing.T) {
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":88}`))
	}))
	defer server.Close()

	client := &Client{httpClient: server.Client(), baseURL: server.URL}
	id, err := client.patchOrPutTicket(88, []byte(`{"status":"EM_ANDAMENTO"}`), TicketPayload{})
	if err != nil || id != 88 {
		t.Fatalf("PATCH direto falhou: id=%d err=%v", id, err)
	}
	if len(methods) != 1 || methods[0] != http.MethodPatch {
		t.Fatalf("esperava somente PATCH, obtido %v", methods)
	}
}

// TestPatchOrPutTicketFallbackPUT garante que 405/404 no PATCH acionam o PUT legado.
func TestPatchOrPutTicketFallbackPUT(t *testing.T) {
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		switch r.Method {
		case http.MethodPatch:
			w.WriteHeader(http.StatusMethodNotAllowed)
		case http.MethodPut:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":77}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := &Client{httpClient: server.Client(), baseURL: server.URL}
	id, err := client.patchOrPutTicket(77, []byte(`{"status":"EM_ANDAMENTO"}`), TicketPayload{})
	if err != nil {
		t.Fatalf("fallback PUT falhou: %v", err)
	}
	if id != 77 {
		t.Fatalf("id esperado 77, obtido %d", id)
	}
	if len(methods) != 2 || methods[0] != http.MethodPatch || methods[1] != http.MethodPut {
		t.Fatalf("sequência esperada [PATCH PUT], obtido %v", methods)
	}
}
