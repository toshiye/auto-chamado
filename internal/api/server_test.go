package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"autochamados/internal/config"
)

// jsonRunRequest monta uma requisição de gatilho manual com corpo JSON.
func jsonRunRequest(t *testing.T, target, body string) *http.Request {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	return req
}

// TestResolveRunWindow garante que o gatilho manual nunca use default_start_date
// como data inicial e que janelas longas exijam confirmação explícita.
func TestResolveRunWindow(t *testing.T) {
	s := &Server{cfg: &config.Config{DefaultStartDate: "2026-01-01"}}
	hoje := time.Now().In(config.BrLocation).Format(dateLayout)

	t.Run("sem datas usa apenas o dia corrente", func(t *testing.T) {
		inicio, fim, origem, err := s.resolveRunWindow(httptest.NewRequest(http.MethodPost, "/api/worker/run", nil))
		if err != nil {
			t.Fatalf("janela padrão deveria ser válida: %v", err)
		}
		if origem != "padrao-dia-corrente" {
			t.Errorf("origem = %q, esperado %q", origem, "padrao-dia-corrente")
		}
		if got := inicio.Format(dateLayout); got != hoje {
			t.Errorf("inicio = %q, esperado %q (default_start_date ignorado)", got, hoje)
		}
		if got := fim.Format(dateLayout); got != hoje {
			t.Errorf("fim = %q, esperado %q", got, hoje)
		}
	})

	t.Run("janela acima do teto exige confirmação", func(t *testing.T) {
		alvo := "/api/worker/run?inicio=2026-01-01&fim=2026-03-01"
		if _, _, _, err := s.resolveRunWindow(httptest.NewRequest(http.MethodPost, alvo, nil)); err == nil {
			t.Fatal("esperava erro para janela acima do teto sem confirmação")
		}
		confirmado := alvo + "&" + confirmLongWindowParam + "=true"
		if _, _, _, err := s.resolveRunWindow(httptest.NewRequest(http.MethodPost, confirmado, nil)); err != nil {
			t.Fatalf("janela longa confirmada deveria ser aceita: %v", err)
		}
	})

	t.Run("janela explícita curta é preservada", func(t *testing.T) {
		inicio, _, origem, err := s.resolveRunWindow(
			httptest.NewRequest(http.MethodPost, "/api/worker/run?inicio=2026-01-01&fim=2026-01-31", nil))
		if err != nil {
			t.Fatalf("janela curta explícita falhou: %v", err)
		}
		if origem != "explicito" {
			t.Errorf("origem = %q, esperado %q", origem, "explicito")
		}
		if got := inicio.Format(dateLayout); got != "2026-01-01" {
			t.Errorf("inicio = %q, esperado %q", got, "2026-01-01")
		}
	})

	t.Run("corpo JSON define a janela", func(t *testing.T) {
		inicio, fim, origem, err := s.resolveRunWindow(jsonRunRequest(t, "/api/worker/run",
			`{"data_inicio":"2026-02-01","data_fim":"2026-02-10"}`))
		if err != nil {
			t.Fatalf("janela via corpo JSON falhou: %v", err)
		}
		if origem != "explicito" {
			t.Errorf("origem = %q, esperado %q", origem, "explicito")
		}
		if got := inicio.Format(dateLayout); got != "2026-02-01" {
			t.Errorf("inicio = %q, esperado %q", got, "2026-02-01")
		}
		if got := fim.Format(dateLayout); got != "2026-02-10" {
			t.Errorf("fim = %q, esperado %q", got, "2026-02-10")
		}
	})

	t.Run("corpo JSON vazio mantém o dia corrente", func(t *testing.T) {
		inicio, fim, origem, err := s.resolveRunWindow(jsonRunRequest(t, "/api/worker/run", `{}`))
		if err != nil {
			t.Fatalf("corpo JSON vazio deveria usar o dia corrente: %v", err)
		}
		if origem != "padrao-dia-corrente" {
			t.Errorf("origem = %q, esperado %q", origem, "padrao-dia-corrente")
		}
		if got := inicio.Format(dateLayout); got != hoje {
			t.Errorf("inicio = %q, esperado %q (default_start_date ignorado)", got, hoje)
		}
		if got := fim.Format(dateLayout); got != hoje {
			t.Errorf("fim = %q, esperado %q", got, hoje)
		}
	})

	t.Run("query tem prioridade sobre o corpo JSON", func(t *testing.T) {
		inicio, fim, origem, err := s.resolveRunWindow(jsonRunRequest(t,
			"/api/worker/run?inicio=2026-01-05&fim=2026-01-07",
			`{"data_inicio":"2026-01-01","data_fim":"2026-03-01"}`))
		if err != nil {
			t.Fatalf("a query deveria prevalecer sobre o corpo JSON: %v", err)
		}
		if origem != "explicito" {
			t.Errorf("origem = %q, esperado %q", origem, "explicito")
		}
		if got := inicio.Format(dateLayout); got != "2026-01-05" {
			t.Errorf("inicio = %q, esperado %q (query vence o corpo)", got, "2026-01-05")
		}
		if got := fim.Format(dateLayout); got != "2026-01-07" {
			t.Errorf("fim = %q, esperado %q (query vence o corpo)", got, "2026-01-07")
		}
	})

	t.Run("corpo JSON completa a data ausente na query", func(t *testing.T) {
		inicio, fim, origem, err := s.resolveRunWindow(jsonRunRequest(t,
			"/api/worker/run?inicio=2026-01-05", `{"data_fim":"2026-01-09"}`))
		if err != nil {
			t.Fatalf("complemento do corpo JSON falhou: %v", err)
		}
		if origem != "explicito" {
			t.Errorf("origem = %q, esperado %q", origem, "explicito")
		}
		if got := inicio.Format(dateLayout); got != "2026-01-05" {
			t.Errorf("inicio = %q, esperado %q", got, "2026-01-05")
		}
		if got := fim.Format(dateLayout); got != "2026-01-09" {
			t.Errorf("fim = %q, esperado %q", got, "2026-01-09")
		}
	})

	t.Run("corpo JSON com janela longa exige confirmação", func(t *testing.T) {
		alvo := "/api/worker/run"
		if _, _, _, err := s.resolveRunWindow(jsonRunRequest(t, alvo,
			`{"data_inicio":"2026-01-01","data_fim":"2026-03-01"}`)); err == nil {
			t.Fatal("esperava erro para janela longa via corpo JSON sem confirmação")
		}
		if _, _, _, err := s.resolveRunWindow(jsonRunRequest(t, alvo,
			`{"data_inicio":"2026-01-01","data_fim":"2026-03-01","confirmar_intervalo_longo":true}`)); err != nil {
			t.Fatalf("janela longa confirmada no corpo deveria ser aceita: %v", err)
		}
		if _, _, _, err := s.resolveRunWindow(jsonRunRequest(t, alvo,
			`{"data_inicio":"2026-01-01","data_fim":"2026-03-01","confirmar_intervalo_longo":"true"}`)); err != nil {
			t.Fatalf("confirmação textual no corpo deveria ser aceita: %v", err)
		}
	})

	t.Run("corpo JSON inválido retorna erro", func(t *testing.T) {
		if _, _, _, err := s.resolveRunWindow(jsonRunRequest(t, "/api/worker/run", `{"data_inicio":`)); err == nil {
			t.Fatal("esperava erro para corpo JSON malformado")
		}
	})

	t.Run("corpo não JSON é ignorado", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/worker/run", strings.NewReader("data_inicio=2026-01-01"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		inicio, _, origem, err := s.resolveRunWindow(req)
		if err != nil {
			t.Fatalf("corpo não JSON não deveria falhar: %v", err)
		}
		if origem != "padrao-dia-corrente" {
			t.Errorf("origem = %q, esperado %q", origem, "padrao-dia-corrente")
		}
		if got := inicio.Format(dateLayout); got != hoje {
			t.Errorf("inicio = %q, esperado %q (corpo ignorado)", got, hoje)
		}
	})

	t.Run("query aceita os aliases data_inicio e data_fim", func(t *testing.T) {
		inicio, fim, origem, err := s.resolveRunWindow(httptest.NewRequest(http.MethodPost,
			"/api/worker/run?data_inicio=2026-02-02&data_fim=2026-02-04", nil))
		if err != nil {
			t.Fatalf("aliases da query deveriam ser aceitos: %v", err)
		}
		if origem != "explicito" {
			t.Errorf("origem = %q, esperado %q", origem, "explicito")
		}
		if got := inicio.Format(dateLayout); got != "2026-02-02" {
			t.Errorf("inicio = %q, esperado %q", got, "2026-02-02")
		}
		if got := fim.Format(dateLayout); got != "2026-02-04" {
			t.Errorf("fim = %q, esperado %q", got, "2026-02-04")
		}
	})

	t.Run("query inicio/fim tem prioridade sobre os aliases", func(t *testing.T) {
		inicio, fim, _, err := s.resolveRunWindow(httptest.NewRequest(http.MethodPost,
			"/api/worker/run?inicio=2026-02-05&fim=2026-02-06&data_inicio=2026-01-01&data_fim=2026-01-02", nil))
		if err != nil {
			t.Fatalf("query canônica deveria prevalecer: %v", err)
		}
		if got := inicio.Format(dateLayout); got != "2026-02-05" {
			t.Errorf("inicio = %q, esperado %q", got, "2026-02-05")
		}
		if got := fim.Format(dateLayout); got != "2026-02-06" {
			t.Errorf("fim = %q, esperado %q", got, "2026-02-06")
		}
	})

	t.Run("corpo JSON sem Content-Type é reconhecido", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/worker/run",
			strings.NewReader(`{"data_inicio":"2026-02-07","data_fim":"2026-02-08"}`))

		inicio, fim, origem, err := s.resolveRunWindow(req)
		if err != nil {
			t.Fatalf("corpo JSON sem header falhou: %v", err)
		}
		if origem != "explicito" {
			t.Errorf("origem = %q, esperado %q", origem, "explicito")
		}
		if got := inicio.Format(dateLayout); got != "2026-02-07" {
			t.Errorf("inicio = %q, esperado %q", got, "2026-02-07")
		}
		if got := fim.Format(dateLayout); got != "2026-02-08" {
			t.Errorf("fim = %q, esperado %q", got, "2026-02-08")
		}
	})
}

// TestHandleWorkerRunJSONBody valida o fluxo HTTP completo com corpo JSON,
// a proteção contra execuções concorrentes e o limite de janela longa.
func TestHandleWorkerRunJSONBody(t *testing.T) {
	type chamada struct{ inicio, fim time.Time }

	execucoes := make(chan chamada, 4)
	bloqueio := make(chan struct{})
	s := NewServer(&config.Config{}, nil, func(inicio, fim time.Time) error {
		execucoes <- chamada{inicio: inicio, fim: fim}
		<-bloqueio
		return nil
	})

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, jsonRunRequest(t, "/api/worker/run",
		`{"data_inicio":"2026-02-01","data_fim":"2026-02-03"}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, esperado %d (%s)", rec.Code, http.StatusAccepted, rec.Body.String())
	}

	var w WorkerRunResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &w); err != nil {
		t.Fatalf("resposta inválida: %v", err)
	}
	if w.Inicio != "2026-02-01" || w.Fim != "2026-02-03" {
		t.Errorf("janela devolvida = %s..%s, esperado 2026-02-01..2026-02-03", w.Inicio, w.Fim)
	}

	select {
	case got := <-execucoes:
		if got.inicio.Format(dateLayout) != "2026-02-01" || got.fim.Format(dateLayout) != "2026-02-03" {
			t.Errorf("gatilho recebeu %s..%s, esperado 2026-02-01..2026-02-03",
				got.inicio.Format(dateLayout), got.fim.Format(dateLayout))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("o gatilho não foi executado")
	}

	// Enquanto o ciclo anterior está em andamento, um novo disparo devolve 409.
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, jsonRunRequest(t, "/api/worker/run", `{}`))
	if rec2.Code != http.StatusConflict {
		t.Errorf("status concorrente = %d, esperado %d", rec2.Code, http.StatusConflict)
	}

	// Janela longa sem confirmação é rejeitada com 400 (após o ciclo anterior terminar).
	close(bloqueio)
	aguardarCicloLivre(t, s)

	rec3 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec3, jsonRunRequest(t, "/api/worker/run",
		`{"data_inicio":"2026-01-01","data_fim":"2026-03-01"}`))
	if rec3.Code != http.StatusBadRequest {
		t.Errorf("status janela longa = %d, esperado %d", rec3.Code, http.StatusBadRequest)
	}
}

// aguardarCicloLivre espera a liberação da trava de execução do servidor.
func aguardarCicloLivre(t *testing.T, s *Server) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for s.running.Load() {
		if time.Now().After(deadline) {
			t.Fatal("a trava de execução não foi liberada")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestHandlerCORS valida o preflight OPTIONS e os cabeçalhos liberados no Kanban.
func TestHandlerCORS(t *testing.T) {
	s := &Server{cfg: &config.Config{}}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/api/worker/run", nil)
	req.Header.Set("Access-Control-Request-Headers", "content-type, x-kanban-token")
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status do preflight = %d, esperado %d", rec.Code, http.StatusNoContent)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Allow-Origin = %q, esperado %q", got, "*")
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); got != "content-type, x-kanban-token" {
		t.Errorf("Allow-Headers = %q, esperado o valor solicitado", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); got == "" {
		t.Error("Allow-Methods não deveria ser vazio")
	}
}

// TestWorkerRunRequiresTokenWhenConfigured valida a proteção opcional do gatilho
// manual: sem token configurado o comportamento legado é mantido; com token, o
// POST exige Authorization Bearer (ou X-Api-Token) correto.
func TestWorkerRunRequiresTokenWhenConfigured(t *testing.T) {
	liberado := make(chan struct{})
	s := &Server{
		cfg: &config.Config{APIToken: "segredo"},
		triggerFn: func(inicio, fim time.Time) error {
			close(liberado)
			return nil
		},
	}

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/worker/run", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("sem token: status = %d, esperado %d", rec.Code, http.StatusUnauthorized)
	}

	reqErrado := httptest.NewRequest(http.MethodPost, "/api/worker/run", nil)
	reqErrado.Header.Set("Authorization", "Bearer errado")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, reqErrado)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("token errado: status = %d, esperado %d", rec.Code, http.StatusUnauthorized)
	}

	reqOK := httptest.NewRequest(http.MethodPost, "/api/worker/run", nil)
	reqOK.Header.Set("X-Api-Token", "segredo")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, reqOK)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("token válido: status = %d, esperado %d", rec.Code, http.StatusAccepted)
	}

	select {
	case <-liberado:
	case <-time.After(2 * time.Second):
		t.Fatal("o ciclo manual não foi disparado com token válido")
	}
}

// TestWorkerRunSemTokenMantemComportamentoLegado garante compatibilidade quando
// api_token não está configurado.
func TestWorkerRunSemTokenMantemComportamentoLegado(t *testing.T) {
	liberado := make(chan struct{})
	s := &Server{
		cfg: &config.Config{},
		triggerFn: func(inicio, fim time.Time) error {
			close(liberado)
			return nil
		},
	}

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/worker/run", nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("sem token configurado: status = %d, esperado %d", rec.Code, http.StatusAccepted)
	}
	select {
	case <-liberado:
	case <-time.After(2 * time.Second):
		t.Fatal("o ciclo manual não foi disparado sem token configurado")
	}
}

// TestNewServerUsesConfiguredBindHost valida api_bind_host na composição do endereço.
func TestNewServerUsesConfiguredBindHost(t *testing.T) {
	s := NewServer(&config.Config{APIPort: 9099, APIBindHost: "127.0.0.1"}, nil, nil)
	if got, want := s.Addr(), "127.0.0.1:9099"; got != want {
		t.Fatalf("Addr = %q, esperado %q", got, want)
	}
}

// TestHandlerCORSRestrictWhenTokenConfigured garante que, com token configurado,
// o CORS não ecoa cabeçalhos arbitrários.
func TestHandlerCORSRestrictWhenTokenConfigured(t *testing.T) {
	s := &Server{cfg: &config.Config{APIToken: "segredo"}}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/api/worker/run", nil)
	req.Header.Set("Access-Control-Request-Headers", "x-arbitrario")
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status do preflight = %d, esperado %d", rec.Code, http.StatusNoContent)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); strings.Contains(strings.ToLower(got), "x-arbitrario") {
		t.Errorf("Allow-Headers não deveria ecoar cabeçalho arbitrário: %q", got)
	}
}
