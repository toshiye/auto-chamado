package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"autochamados/internal/config"
)

func newTestClient(t *testing.T, url string, rpm int) *Client {
	t.Helper()
	client := NewClient(&config.Config{
		LLMAPIURL:            url,
		LLMModel:             "test-model",
		LLMWorkers:           1,
		LLMRequestsPerMinute: rpm,
	})
	t.Cleanup(client.Close)
	return client
}

func TestIsPermanentUsaErrorsAs(t *testing.T) {
	if IsPermanent(nil) {
		t.Fatal("erro nulo não pode ser permanente")
	}
	if IsPermanent(errors.New("falha transitória")) {
		t.Fatal("erro comum não pode ser permanente")
	}

	base := errors.New("payload rejeitado")
	wrapped := fmt.Errorf("contexto adicional: %w", &PermanentError{Err: base})
	if !IsPermanent(wrapped) {
		t.Fatal("erro embrulhado com PermanentError deveria ser permanente")
	}
	if !errors.Is(wrapped, base) {
		t.Fatal("PermanentError deve preservar a cadeia de Unwrap")
	}
}

func TestProcessOneMarcaPromptVazioComoPermanente(t *testing.T) {
	client := newTestClient(t, "http://127.0.0.1:1/unused", 6000)

	out := client.ProcessOne(context.Background(), AnalysisJob{ChatwootID: 5, CompactPrompt: "   "})

	if out.Err == nil {
		t.Fatal("prompt vazio deveria falhar")
	}
	if !IsPermanent(out.Err) {
		t.Fatalf("prompt vazio deveria ser falha permanente, obtido: %v", out.Err)
	}
	if out.Attempts != 0 {
		t.Fatalf("prompt vazio não deveria tentar a LLM, attempts = %d", out.Attempts)
	}
}

func TestProcessOneMarcaRejeicaoDePayloadComoPermanente(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		status := status
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"erro":"payload inválido"}`))
			}))
			defer server.Close()

			client := newTestClient(t, server.URL, 6000)
			out := client.ProcessOne(context.Background(), AnalysisJob{
				ChatwootID:    42,
				CNPJ:          "12345678000199",
				ContentHash:   "hash",
				CompactPrompt: "Cliente: sistema travado",
			})

			if out.Err == nil {
				t.Fatalf("status %d deveria falhar", status)
			}
			if !IsPermanent(out.Err) {
				t.Fatalf("status %d deveria ser falha permanente, obtido: %v", status, out.Err)
			}
			if out.Attempts != 1 {
				t.Fatalf("status %d não deveria retentar, attempts = %d", status, out.Attempts)
			}
		})
	}
}

func TestProcessOneRespostaInvalidaNaoEPermanente(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer server.Close()

	client := newTestClient(t, server.URL, 6000)
	out := client.ProcessOne(context.Background(), AnalysisJob{
		ChatwootID:    8,
		CompactPrompt: "Cliente: dúvida sobre relatório",
	})

	if out.Err == nil {
		t.Fatal("resposta sem choices deveria falhar")
	}
	if IsPermanent(out.Err) {
		t.Fatalf("resposta inválida da LLM não é falha permanente: %v", out.Err)
	}
}

func TestProcessOneCanceladoNaoEPermanente(t *testing.T) {
	// rpm=1: o pacer não repõe o token durante o teste, forçando a espera pelo contexto.
	client := newTestClient(t, "http://127.0.0.1:1/unused", 1)
	<-client.limiter

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	out := client.ProcessOne(ctx, AnalysisJob{ChatwootID: 9, CompactPrompt: "Cliente: erro ao emitir NF"})

	if out.Err == nil {
		t.Fatal("contexto cancelado deveria interromper o job")
	}
	if !errors.Is(out.Err, context.Canceled) {
		t.Fatalf("erro deveria preservar context.Canceled, obtido: %v", out.Err)
	}
	if IsPermanent(out.Err) {
		t.Fatalf("cancelamento não é falha permanente: %v", out.Err)
	}
}
