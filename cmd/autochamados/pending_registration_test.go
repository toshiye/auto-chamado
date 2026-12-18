package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"autochamados/internal/auth"
	"autochamados/internal/chatwoot"
	"autochamados/internal/config"
	"autochamados/internal/erp"
	"autochamados/internal/llm"
	"autochamados/internal/sla"
	"autochamados/internal/storage"
)

// erpStub registra as chamadas ao ERP falso para provar que nenhum POST de atendimento é
// disparado quando o cliente não existe no ERP e que atendimentos existentes ainda são
// atualizados via PATCH/PUT.
type erpStub struct {
	mu            sync.Mutex
	loginCalls    int
	clientGets    int
	clientPosts   int
	createTickets int
	patchTickets  int
	putTickets    int
}

// erpStubCounts é o instantâneo (sem mutex) dos contadores do stub para uso em asserts.
type erpStubCounts struct {
	loginCalls    int
	clientGets    int
	clientPosts   int
	createTickets int
	patchTickets  int
	putTickets    int
}

func (s *erpStub) counts() erpStubCounts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return erpStubCounts{loginCalls: s.loginCalls, clientGets: s.clientGets, clientPosts: s.clientPosts,
		createTickets: s.createTickets, patchTickets: s.patchTickets, putTickets: s.putTickets}
}

func (s *erpStub) bump(field func(*erpStub)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	field(s)
}

func writeStubJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func newERPStub(t *testing.T) (*httptest.Server, *erpStub) {
	t.Helper()
	stub := &erpStub{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == "/api/auth/login":
			stub.bump(func(s *erpStub) { s.loginCalls++ })
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "ok", Path: "/"})
			writeStubJSON(w, http.StatusOK, map[string]bool{"ok": true})
		case path == "/api/clientes" && r.Method == http.MethodGet:
			stub.bump(func(s *erpStub) { s.clientGets++ })
			writeStubJSON(w, http.StatusOK, []map[string]string{})
		case path == "/api/clientes" && r.Method == http.MethodPost:
			stub.bump(func(s *erpStub) { s.clientPosts++ })
			writeStubJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		case path == "/api/atendimentos" && r.Method == http.MethodPost:
			stub.bump(func(s *erpStub) { s.createTickets++ })
			writeStubJSON(w, http.StatusCreated, map[string]int{"id": 9999})
		case strings.HasPrefix(path, "/api/atendimentos/") && r.Method == http.MethodGet:
			writeStubJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		case strings.HasPrefix(path, "/api/atendimentos/") && r.Method == http.MethodPatch:
			stub.bump(func(s *erpStub) { s.patchTickets++ })
			writeStubJSON(w, http.StatusOK, map[string]int{"id": ticketIDFromPath(path)})
		case strings.HasPrefix(path, "/api/atendimentos/") && r.Method == http.MethodPut:
			stub.bump(func(s *erpStub) { s.putTickets++ })
			writeStubJSON(w, http.StatusOK, map[string]int{"id": ticketIDFromPath(path)})
		default:
			writeStubJSON(w, http.StatusNotFound, map[string]string{"error": "rota não mapeada: " + r.Method + " " + path})
		}
	}))
	t.Cleanup(server.Close)
	return server, stub
}

func ticketIDFromPath(path string) int {
	segment := strings.TrimPrefix(path, "/api/atendimentos/")
	segment = strings.TrimSuffix(segment, "/")
	id := 0
	fmt.Sscanf(segment, "%d", &id)
	return id
}

// newPendingTestRunner monta um Runner real (ERP apontando para o httptest + BadgerDB em
// diretório temporário) com o diretório de pendências isolado por teste.
func newPendingTestRunner(t *testing.T, baseURL, pendingDir string, defaultResponsavelID int) (*Runner, *storage.Store) {
	t.Helper()
	cfg := &config.Config{
		ChatwootURL:            "https://chat.exemplo.com",
		ChatwootAccountID:      12,
		InternalBaseURL:        baseURL,
		InternalUsername:       "usuario",
		InternalPassword:       "senha",
		HTTPTimeoutSeconds:     5,
		DefaultResponsavelID:   defaultResponsavelID,
		PendingRegistrationDir: pendingDir,
	}
	authManager, err := auth.NewManager(cfg)
	if err != nil {
		t.Fatalf("auth.NewManager: %v", err)
	}
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return &Runner{cfg: cfg, erpClient: erp.NewClient(authManager, cfg), store: store}, store
}

// pendingCandidate monta um candidato cujo atendente final não existe no Kanban (forçando
// o fallback de responsável) e cuja timeline tem um departamento real apenas no histórico.
func pendingCandidate(convID int) *ticketCandidate {
	var conv chatwoot.Conversation
	conv.ID = convID
	conv.Status = "open"
	conv.CreatedAt = brTime(8, 55).Unix()
	conv.LastActivityAt = brTime(9, 8).Unix()
	conv.Meta.Contact.ID = 900
	conv.Meta.Contact.Name = "Farmácia Pendente LTDA"
	conv.Meta.Contact.PhoneNumber = "+55 11 99999-0000"
	conv.Meta.Contact.Email = "financeiro@farmacia.com"
	conv.Meta.Sender.ID = 900
	conv.Meta.Sender.Name = "Farmácia Pendente LTDA"

	analysis := sampleAnalysis()
	analysis.FinalDepartment = "suporte farmácia"
	analysis.FinalAgentName = "Atendente Novo"
	analysis.Timeline = []storage.DepartmentSLA{
		{Department: "Sem departamento", AgentID: 1, AgentName: "Zapeficaz", EnteredAt: brTime(8, 50)},
		{Department: "suporte fiscal", AgentID: 7, AgentName: "Maria Silva", EnteredAt: brTime(9, 0)},
		{Department: "Sem departamento", AgentID: 0, EnteredAt: brTime(9, 10)},
	}

	return &ticketCandidate{
		conversation: conv,
		messages:     sampleMessages(),
		sanitized: llm.SanitizedConversation{
			CNPJ:          "11222333000181",
			FormattedCNPJ: "11.222.333/0001-81",
			ContentHash:   "hash-pendente",
			CompactPrompt: "Conversa sobre relatório de vendas",
		},
		analysis:    analysis,
		status:      statusEmAndamentoERP,
		contactName: "Farmácia Pendente LTDA",
	}
}

func pendingFields() ticketFields {
	return ticketFields{
		NomePessoaAtendida: "Joana",
		Descricao:          "Linha 1 do resumo\nLinha 2 com detalhe",
		Motivo:             "Não Aplicável",
		Motivos:            []string{"Não Aplicável"},
		Assuntos:           map[string][]string{},
	}
}

// TestPersistTicketUnregisteredClientGoesToPendingArtifact garante que conversa cujo
// cliente não existe no ERP não gera POST /api/atendimentos, vira pendência de cadastro
// (JSON + CSV) e mantém a classificação LLM em cache sem backoff.
func TestPersistTicketUnregisteredClientGoesToPendingArtifact(t *testing.T) {
	server, stub := newERPStub(t)
	pendingDir := t.TempDir()
	runner, store := newPendingTestRunner(t, server.URL, pendingDir, 1)
	candidate := pendingCandidate(4242)
	fields := pendingFields()

	if err := runner.persistTicket(candidate, fields, false); err != nil {
		t.Fatalf("persistTicket: %v", err)
	}
	if !candidate.deferredPending {
		t.Fatal("candidate.deferredPending deveria ser true para cliente sem cadastro no ERP")
	}

	counts := stub.counts()
	if counts.createTickets != 0 || counts.patchTickets != 0 || counts.putTickets != 0 {
		t.Fatalf("nenhum verbo em /api/atendimentos deveria ser chamado: %+v", counts)
	}
	if counts.clientGets == 0 || counts.clientPosts == 0 {
		t.Fatalf("EnsureClientByCNPJ deveria consultar e tentar cadastrar o cliente: %+v", counts)
	}

	// BadgerDB guarda a classificação LLM com ERPTicketID=0 e marcador de pendência.
	rec, err := store.GetTicket(4242)
	if err != nil {
		t.Fatalf("GetTicket: %v", err)
	}
	if rec == nil || rec.ERPTicketID != 0 || strings.TrimSpace(rec.LastError) != pendingRegistrationMarker {
		t.Fatalf("registro de pendência inválido: %+v", rec)
	}
	if rec.Attempts != 0 || !isPendingRegistration(rec) {
		t.Fatalf("pendência não deveria gerar backoff: attempts=%d rec=%+v", rec.Attempts, rec)
	}

	runner.pendingMu.Lock()
	items := append([]pendingRegistrationEntry(nil), runner.pendingItems...)
	runner.pendingMu.Unlock()
	if len(items) != 1 {
		t.Fatalf("esperado 1 item de pendência, obtido %d", len(items))
	}
	item := items[0]
	if item.ChatwootID != 4242 || item.CNPJ != "11.222.333/0001-81" {
		t.Fatalf("identificação da pendência inesperada: %+v", item)
	}
	if item.Telefone != "+55 11 99999-0000" || item.Email != "financeiro@farmacia.com" {
		t.Fatalf("contato do cliente ausente na pendência: %+v", item)
	}
	if item.LinkWhatsapp != "https://chat.exemplo.com/app/accounts/12/conversations/4242" {
		t.Fatalf("linkWhatsapp = %q", item.LinkWhatsapp)
	}
	if item.DepartamentoFinal != "suporte fiscal" {
		t.Fatalf("departamentoFinal = %q, esperado suporte fiscal (fallback pela timeline)", item.DepartamentoFinal)
	}
	if item.AtendenteResponsavel != "Atendente Novo" || item.StatusERP != statusEmAndamentoERP || item.Motivo != "Não Aplicável" {
		t.Fatalf("atendente/status/motivo inesperados: %+v", item)
	}
	if strings.ContainsAny(item.Resumo, "\n\r") || !strings.Contains(item.Resumo, "Linha 1 do resumo") {
		t.Fatalf("resumo deveria ser achatado em linha única: %q", item.Resumo)
	}

	if _, count, err := runner.writePendingRegistrationFile(); err != nil || count != 1 {
		t.Fatalf("writePendingRegistrationFile: count=%d err=%v", count, err)
	}
	jsonFiles, _ := filepath.Glob(filepath.Join(pendingDir, "pendencias_cadastro_*.json"))
	csvFiles, _ := filepath.Glob(filepath.Join(pendingDir, "pendencias_cadastro_*.csv"))
	if len(jsonFiles) != 1 || len(csvFiles) != 1 {
		t.Fatalf("artefato deveria ter 1 JSON e 1 CSV: json=%v csv=%v", jsonFiles, csvFiles)
	}

	rawJSON, err := os.ReadFile(jsonFiles[0])
	if err != nil {
		t.Fatalf("ler JSON: %v", err)
	}
	var report pendingRegistrationReport
	if err := json.Unmarshal(rawJSON, &report); err != nil {
		t.Fatalf("JSON inválido: %v", err)
	}
	if report.Total != 1 || len(report.Pendencias) != 1 || report.Pendencias[0].ChatwootID != 4242 {
		t.Fatalf("conteúdo do JSON inesperado: %+v", report)
	}

	rawCSV, err := os.ReadFile(csvFiles[0])
	if err != nil {
		t.Fatalf("ler CSV: %v", err)
	}
	if !strings.HasPrefix(string(rawCSV), "\ufeff") {
		t.Fatal("CSV deveria iniciar com BOM UTF-8")
	}
	records, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(string(rawCSV), "\ufeff"))).ReadAll()
	if err != nil {
		t.Fatalf("CSV inválido: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("CSV deveria ter cabeçalho + 1 linha, obtido %d linhas", len(records))
	}
	if strings.Join(records[0], ",") != strings.Join(pendingRegistrationCSVHeader, ",") {
		t.Fatalf("cabeçalho CSV inesperado: %v", records[0])
	}
	if records[1][0] != "4242" || records[1][6] != "suporte fiscal" {
		t.Fatalf("linha CSV inesperada: %v", records[1])
	}
}

// TestPersistTicketExistingERPTicketStillUpdatesWithoutClient garante que atendimentos já
// existentes no ERP (ERPTicketID > 0) continuam recebendo atualização (PATCH/PUT) mesmo
// sem cliente cadastrado, sem virar pendência de cadastro.
func TestPersistTicketExistingERPTicketStillUpdatesWithoutClient(t *testing.T) {
	server, stub := newERPStub(t)
	runner, store := newPendingTestRunner(t, server.URL, t.TempDir(), 0)
	candidate := pendingCandidate(5151)
	candidate.existing = &storage.TicketRecord{
		ChatwootID:  5151,
		ERPTicketID: 4321,
		ContentHash: "hash-antigo",
		Status:      statusEmAndamentoERP,
	}
	fields := pendingFields()

	if err := runner.persistTicket(candidate, fields, false); err != nil {
		t.Fatalf("persistTicket: %v", err)
	}
	if candidate.deferredPending {
		t.Fatal("atendimento existente no ERP não deveria virar pendência de cadastro")
	}
	counts := stub.counts()
	if counts.patchTickets+counts.putTickets == 0 {
		t.Fatalf("atendimento existente deveria ser atualizado via PATCH/PUT: %+v", counts)
	}
	if counts.createTickets != 0 {
		t.Fatalf("nenhum POST /api/atendimentos deveria ser feito para atendimento existente: %+v", counts)
	}
	runner.pendingMu.Lock()
	pending := len(runner.pendingItems)
	runner.pendingMu.Unlock()
	if pending != 0 {
		t.Fatalf("nenhuma pendência deveria ser registrada, obtido %d", pending)
	}
	rec, err := store.GetTicket(5151)
	if err != nil {
		t.Fatalf("GetTicket: %v", err)
	}
	if rec == nil || rec.ERPTicketID != 4321 {
		t.Fatalf("registro existente deveria preservar ERPTicketID 4321: %+v", rec)
	}
	if strings.TrimSpace(rec.LastError) == pendingRegistrationMarker {
		t.Fatalf("registro existente não deveria receber marcador de pendência: %+v", rec)
	}
}

// TestPersistTicketDryRunUnregisteredClientMarksPending garante que o dry-run também
// registra a pendência (ClienteExiste=false, decisão PENDENTE_CADASTRO) sem POST algum.
func TestPersistTicketDryRunUnregisteredClientMarksPending(t *testing.T) {
	server, stub := newERPStub(t)
	pendingDir := t.TempDir()
	runner, _ := newPendingTestRunner(t, server.URL, pendingDir, 1)
	runner.dryRunActive = true
	candidate := pendingCandidate(6060)

	if err := runner.persistTicket(candidate, pendingFields(), true); err != nil {
		t.Fatalf("persistTicket (dry-run): %v", err)
	}
	if !candidate.deferredPending {
		t.Fatal("dry-run deveria marcar deferredPending para cliente sem cadastro")
	}
	if len(runner.dryRunItems) != 1 {
		t.Fatalf("esperado 1 item de dry-run, obtido %d", len(runner.dryRunItems))
	}
	entry := runner.dryRunItems[0]
	if entry.ClienteExiste || entry.Decisao != string(scenarioPendenteCadastro) {
		t.Fatalf("entrada de dry-run inesperada: %+v", entry)
	}
	if entry.DepartamentoFinal != "suporte fiscal" || entry.ChatwootID != 6060 {
		t.Fatalf("departamentoFinal/ID inesperados no dry-run: %+v", entry)
	}
	if entry.PayloadERP.CodigoCliente != "" || !entry.PayloadERP.ClienteSemCadastro {
		t.Fatalf("payload de dry-run deveria manter clienteSemCadastro=true sem código: %+v", entry.PayloadERP)
	}
	if len(runner.pendingItems) != 1 {
		t.Fatalf("dry-run deveria registrar 1 pendência, obtido %d", len(runner.pendingItems))
	}
	counts := stub.counts()
	if counts.createTickets != 0 || counts.clientPosts != 0 {
		t.Fatalf("dry-run não deveria fazer POST algum: %+v", counts)
	}
}

// TestDepartamentoFinalForPrecedence cobre a precedência do departamentoFinal: o valor do
// motor de SLA prevalece quando o dono foi pareado; com fallback default_responsavel_id
// (ex.: 1) ou com o rótulo padrão do motor, vale o último departamento humano da timeline.
func TestDepartamentoFinalForPrecedence(t *testing.T) {
	timeline := []storage.DepartmentSLA{
		{Department: "Sem departamento", AgentID: 1, AgentName: "Zapeficaz"},
		{Department: "suporte fiscal", AgentID: 7, AgentName: "Maria Silva"},
		{Department: "Sem departamento", AgentID: 0},
	}
	timelineComBotFinal := []storage.DepartmentSLA{
		{Department: "suporte fiscal", AgentID: 7, AgentName: "Maria Silva"},
		{Department: "Departamento Bot", AgentID: 1, AgentName: "Zapeficaz"},
	}
	timelineSoPadrao := []storage.DepartmentSLA{
		{Department: "Sem departamento", AgentID: 1, AgentName: "Zapeficaz"},
		{Department: "Sem departamento", AgentID: 0},
	}
	responsaveis := []erp.Responsavel{{ID: 7, Nome: "Maria Silva", Usuario: "maria"}}

	cases := []struct {
		name             string
		defaultResponsav int
		finalDepartment  string
		finalAgent       string
		timeline         []storage.DepartmentSLA
		want             string
	}{
		{"dono pareado preserva departamento do motor", 0, "suporte farmácia", "Maria Silva", timelineComBotFinal, "suporte farmácia"},
		{"fallback default_responsavel_id usa timeline", 1, "suporte farmácia", "Atendente Novo", timeline, "suporte fiscal"},
		{"rótulo padrão do motor cai na timeline", 0, "Sem departamento", "Maria Silva", timeline, "suporte fiscal"},
		{"entrada de bot no fim da timeline é ignorada", 0, "", "Maria Silva", timelineComBotFinal, "suporte fiscal"},
		{"fallback sem timeline real preserva o motor", 1, "suporte farmácia", "Atendente Novo", nil, "suporte farmácia"},
		{"sem departamento real mantém rótulo padrão", 0, "Sem departamento", "Maria Silva", timelineSoPadrao, defaultDepartmentLabel},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &Runner{
				cfg:          &config.Config{DefaultResponsavelID: tc.defaultResponsav},
				responsaveis: responsaveis,
			}
			candidate := &ticketCandidate{
				conversation: chatwoot.Conversation{ID: 77},
				analysis: sla.AnalysisResult{
					FinalDepartment: tc.finalDepartment,
					FinalAgentName:  tc.finalAgent,
					Timeline:        tc.timeline,
				},
			}
			if got := runner.departamentoFinalFor(candidate); got != tc.want {
				t.Fatalf("departamentoFinalFor = %q, esperado %q", got, tc.want)
			}
			// A resolução de dono deve ser idempotente entre a decisão do departamento e
			// os demais consumidores do candidato.
			if got := runner.departamentoFinalFor(candidate); got != tc.want {
				t.Fatalf("segunda chamada divergiu: %q, esperado %q", got, tc.want)
			}
		})
	}
}
