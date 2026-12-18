package erp

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"autochamados/internal/config"
	"autochamados/internal/storage"
)

func brTime(hour, minute int) time.Time {
	return time.Date(2026, 1, 2, hour, minute, 0, 0, config.BrLocation)
}

func timePtr(t time.Time) *time.Time {
	return &t
}

func TestBuildCreatePayloadBaseline(t *testing.T) {
	payload := TicketPayload{
		CNPJ:         stringPtr("12.345.678/0001-95"),
		DataChamado:  "2026-01-05",
		HoraChamado:  "09:15",
		Motivo:       "Suporte",
		Motivos:      []string{"Suporte"},
		Assuntos:     map[string][]string{"Suporte": {"Dúvida"}},
		Descricao:    "  texto  ",
		LinkWhatsapp: stringPtr(" http://cw/app/accounts/1/conversations/55 "),
	}

	out := buildCreatePayload(payload)
	if !out.ClienteSemCadastro {
		t.Fatalf("esperado clienteSemCadastro=true com codigoCliente vazio")
	}
	if out.DataAtendimento != "2026-01-05" {
		t.Fatalf("dataAtendimento deveria herdar dataChamado, veio %q", out.DataAtendimento)
	}
	if out.Status != statusAberto {
		t.Fatalf("status default esperado %q, veio %q", statusAberto, out.Status)
	}
	if out.Descricao != "texto" || stringValue(out.LinkWhatsapp) != "http://cw/app/accounts/1/conversations/55" {
		t.Fatalf("payload não foi normalizado: %+v", out)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), `"assuntos":null`) {
		t.Fatalf("assuntos não pode ser null: %s", raw)
	}

	out2 := buildCreatePayload(TicketPayload{Motivo: "Suporte", Motivos: []string{"Suporte"}})
	if _, ok := out2.Assuntos["Suporte"]; !ok {
		t.Fatalf("motivo selecionado precisa existir em assuntos: %+v", out2.Assuntos)
	}
	out3 := buildCreatePayload(TicketPayload{
		Motivos:  []string{"Suporte"},
		Assuntos: map[string][]string{"Outro": {"x"}},
	})
	if _, ok := out3.Assuntos["Outro"]; ok {
		t.Fatalf("assunto sem motivo correspondente deveria ser descartado: %+v", out3.Assuntos)
	}
	out4 := buildCreatePayload(TicketPayload{CodigoCliente: " 123 ", ClienteSemCadastro: true})
	if out4.ClienteSemCadastro || out4.CodigoCliente != "123" {
		t.Fatalf("clienteSemCadastro deveria ser false com código presente: %+v", out4)
	}
}

func TestBuildUpdatePayloadDiff(t *testing.T) {
	current := &atendimentoDetalhe{
		ID:                 77,
		CodigoCliente:      "123",
		CNPJ:               stringPtr("12.345.678/0001-95"),
		NomePessoaAtendida: "Maria",
		DataChamado:        "2026-01-05",
		HoraChamado:        "09:15",
		DataInicioEfetivo:  "2026-01-05",
		HoraInicioEfetivo:  "09:20",
		Motivo:             "Suporte",
		Motivos:            []string{"Suporte"},
		Assuntos:           json.RawMessage(`{"Suporte":["Dúvida"]}`),
		Descricao:          "atendimento original",
		LinkWhatsapp:       stringPtr("http://cw/app/accounts/1/conversations/55"),
		Status:             "ABERTO",
		SLATimeline:        []SLATimelineEntry{{UsuarioID: 7, UsuarioNome: "Maria", InicioEm: "2026-01-05T09:20:00", FimEm: "2026-01-05T10:20:00", Horas: 1}},
	}
	existing := &storage.TicketRecord{
		ChatwootID:         55,
		ERPTicketID:        77,
		CNPJ:               "12.345.678/0001-95",
		CodigoCliente:      "123",
		Status:             "ABERTO",
		NomePessoaAtendida: "Maria",
		Descricao:          "atendimento original",
		Motivo:             "Suporte",
		Motivos:            []string{"Suporte"},
		Assuntos:           json.RawMessage(`{"Suporte":["Dúvida"]}`),
		SLATimeline: []storage.DepartmentSLA{{
			Department: "Suporte", AgentID: 7, AgentName: "Maria",
			EnteredAt: brTime(9, 15), FirstResponseAt: timePtr(brTime(9, 20)), ExitedAt: timePtr(brTime(10, 20)),
		}},
	}

	same := TicketPayload{
		CodigoCliente:      "123",
		CNPJ:               stringPtr("12.345.678/0001-95"),
		NomePessoaAtendida: stringPtr("Maria"),
		DataChamado:        "2026-01-05",
		HoraChamado:        "09:15",
		DataInicioEfetivo:  "2026-01-05",
		HoraInicioEfetivo:  "09:20",
		Motivo:             "Suporte",
		Motivos:            []string{"Suporte"},
		Assuntos:           map[string][]string{"Suporte": {"Dúvida"}},
		Descricao:          "atendimento original",
		LinkWhatsapp:       stringPtr("http://cw/app/accounts/1/conversations/55"),
		Status:             "ABERTO",
		SLATimeline:        []SLATimelineEntry{{UsuarioID: 7, UsuarioNome: "Maria", InicioEm: "2026-01-05T09:20:00", FimEm: "2026-01-05T10:20:00", Horas: 1}},
	}

	update, notes := buildUpdatePayload(existing, current, same)
	if !update.empty() {
		t.Fatalf("estado idêntico não deveria gerar PUT: %+v", update)
	}
	if len(notes) != 0 {
		t.Fatalf("estado idêntico não deveria gerar notas: %v", notes)
	}

	// Status alterado: só o status deve ir no PUT (datas preservadas).
	changed := same
	changed.Status = "RESOLVIDO"
	update, _ = buildUpdatePayload(existing, current, changed)
	if update.Status == nil || *update.Status != "RESOLVIDO" {
		t.Fatalf("status alterado deveria ser enviado: %+v", update)
	}
	if update.DataChamado != nil || update.HoraChamado != nil ||
		update.DataFinalizacao != nil || update.HoraFinalizacao != nil ||
		update.DataInicioEfetivo != nil || update.HoraInicioEfetivo != nil {
		t.Fatalf("datas/horas inalteradas não deveriam ser reenviadas: %+v", update)
	}
	if update.CodigoCliente != nil || update.CNPJ != nil || update.NomePessoaAtendida != nil {
		t.Fatalf("campos inalterados não deveriam ser reenviados: %+v", update)
	}
	if len(update.SLATimeline) != 0 {
		t.Fatalf("slaTimeline inalterada não deveria ser reenviada: %+v", update)
	}

	// Valores ausentes no payload: vínculo atual preservado e nota explicativa na descrição.
	sparse := TicketPayload{Status: "ABERTO", Descricao: "atendimento original"}
	update, notes = buildUpdatePayload(existing, current, sparse)
	if len(notes) == 0 {
		t.Fatalf("payload sem CNPJ/código deveria registrar notas explicativas")
	}
	if update.CNPJ != nil || update.CodigoCliente != nil || update.ClienteSemCadastro != nil {
		t.Fatalf("vínculo existente não pode ser sobrescrito: %+v", update)
	}
	if update.Descricao == nil || !strings.Contains(*update.Descricao, marcadorNotaAutomatica) {
		t.Fatalf("descrição deveria carregar as notas: %+v", update.Descricao)
	}

	// Idempotência: repetir o diff sobre o estado já atualizado não reescreve a descrição.
	current.Descricao = *update.Descricao
	again, _ := buildUpdatePayload(existing, current, sparse)
	if again.Descricao != nil {
		t.Fatalf("notas repetidas não deveriam alterar a descrição: %+v", *again.Descricao)
	}

	// Atendimento sem nada no ERP: codigoCliente vazio deve virar clienteSemCadastro=true.
	emptyDetail := &atendimentoDetalhe{ID: 88}
	update, _ = buildUpdatePayload(&storage.TicketRecord{ERPTicketID: 88}, emptyDetail, TicketPayload{Status: "ABERTO"})
	if update.ClienteSemCadastro == nil || !*update.ClienteSemCadastro {
		t.Fatalf("codigoCliente vazio deveria marcar clienteSemCadastro=true: %+v", update)
	}
}

func TestParseAtendimentosPagina(t *testing.T) {
	body := []byte(`{"items":[{"id":10,"dataChamado":"2026-01-05","linkWhatsapp":"http://cw/app/accounts/1/conversations/55"}],"pagina":1,"totalPaginas":3}`)
	items, totalPages, hasMore, err := parseAtendimentosPage(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(items) != 1 || items[0].ID != 10 || totalPages != 3 || hasMore != nil {
		t.Fatalf("contrato items/totalPaginas nao foi lido: %+v %d %v", items, totalPages, hasMore)
	}

	nested := []byte(`{"data":{"items":[{"id":11}],"totalPaginas":2}}`)
	items, totalPages, _, err = parseAtendimentosPage(nested)
	if err != nil || len(items) != 1 || totalPages != 2 {
		t.Fatalf("envelope aninhado deveria continuar suportado: %+v %d %v", items, totalPages, err)
	}

	// "data" como objeto nao pode impedir a leitura de items no nivel superior.
	mixed := []byte(`{"data":{"foo":"bar"},"items":[{"id":12}],"totalPaginas":1}`)
	items, totalPages, _, err = parseAtendimentosPage(mixed)
	if err != nil || len(items) != 1 || items[0].ID != 12 || totalPages != 1 {
		t.Fatalf("items deveria ter prioridade sobre data: %+v %d %v", items, totalPages, err)
	}

	if _, _, _, err = parseAtendimentosPage([]byte(`{"mensagem":"ok"}`)); err == nil {
		t.Fatalf("payload alheio deveria sinalizar erro para acionar o fallback")
	}

	if !isWithinWindow("2026-01-05T10:00:00", "2026-01-01", "2026-01-31") ||
		isWithinWindow("2025-12-31", "2026-01-01", "2026-01-31") ||
		isWithinWindow("", "2026-01-01", "2026-01-31") {
		t.Fatalf("isWithinWindow incorreto")
	}
}

func TestBuildCreatePayloadSchemaAlvo(t *testing.T) {
	payload := TicketPayload{
		CodigoCliente:     "123",
		CNPJ:              stringPtr("12.345.678/0001-95"),
		DataAtendimento:   "2026-01-05",
		DataChamado:       "2026-01-05",
		HoraChamado:       "09:15",
		DataInicioEfetivo: "2026-01-05",
		HoraInicioEfetivo: "09:20",
		Motivo:            "Suporte",
		Motivos:           []string{"Suporte"},
		Assuntos:          map[string][]string{"Suporte": {}},
		Descricao:         "texto",
		Status:            "EM_ANDAMENTO",
		SLATimeline: []SLATimelineEntry{{
			UsuarioID: 7, UsuarioNome: "Maria",
			InicioEm: "2026-01-05T09:20:00", FimEm: "2026-01-05T10:20:00", Horas: 1,
		}},
	}

	out := buildCreatePayload(payload)
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	required := []string{
		"codigoCliente", "clienteSemCadastro", "cnpj", "nomePessoaAtendida",
		"dataAtendimento", "dataChamado", "horaChamado", "dataInicioEfetivo", "horaInicioEfetivo",
		"dataFinalizacao", "horaFinalizacao", "motivos", "assuntos", "descricao",
		"linkWhatsapp", "status", "lojaEhRede", "rede", "slaTimeline",
	}
	for _, key := range required {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("campo %q ausente no payload: %s", key, raw)
		}
	}
	if _, ok := decoded["motivo"]; ok {
		t.Fatalf("campo legado motivo não deveria ser serializado: %s", raw)
	}
	for _, key := range []string{"nomePessoaAtendida", "dataFinalizacao", "horaFinalizacao", "linkWhatsapp", "rede"} {
		if string(decoded[key]) != "null" {
			t.Fatalf("%s deveria serializar null: %s", key, raw)
		}
	}
	if got := string(decoded["motivos"]); got != `["Suporte"]` {
		t.Fatalf("motivos = %s, esperado [\"Suporte\"]", got)
	}
	if got := string(decoded["assuntos"]); got != `{"Suporte":[]}` {
		t.Fatalf("assuntos = %s, esperado {\"Suporte\":[]}", got)
	}
	if !strings.Contains(string(decoded["slaTimeline"]), `"usuarioId":7`) {
		t.Fatalf("slaTimeline sem usuarioId esperado: %s", decoded["slaTimeline"])
	}
}

func TestBuildSLATimelineRules(t *testing.T) {
	base := brTime(9, 0)
	first := brTime(9, 5)
	exited := brTime(10, 5)

	entries := []storage.DepartmentSLA{
		{Department: "Suporte", AgentID: 7, AgentName: "Maria Silva", EnteredAt: base, FirstResponseAt: &first, ExitedAt: &exited},
		{Department: "Financeiro", AgentID: 0, AgentName: "", EnteredAt: base, TransferredNoReply: true, ExitedAt: &exited},
		{Department: "Técnico", AgentID: 0, EnteredAt: base, RetentionSecs: 1200},
		{Department: "Vazio"},
	}

	got := BuildSLATimeline(entries)
	if len(got) != 3 {
		t.Fatalf("esperadas 3 passagens válidas, obtido %d: %+v", len(got), got)
	}

	firstEntry := got[0]
	if firstEntry.UsuarioID != 7 || firstEntry.UsuarioNome != "Maria Silva" ||
		firstEntry.InicioEm != "2026-01-02T09:05:00" || firstEntry.FimEm != "2026-01-02T10:05:00" ||
		firstEntry.Horas != 1 {
		t.Fatalf("passagem com resposta humana incorreta: %+v", firstEntry)
	}

	transferred := got[1]
	if transferred.UsuarioID != 0 || transferred.UsuarioNome != "Financeiro" ||
		transferred.InicioEm != "2026-01-02T09:00:00" || transferred.FimEm != "2026-01-02T10:05:00" ||
		transferred.Horas != 1.08 {
		t.Fatalf("passagem transferred_no_reply incorreta: %+v", transferred)
	}

	open := got[2]
	if open.UsuarioID != 0 || open.UsuarioNome != "Técnico" ||
		open.InicioEm != "2026-01-02T09:00:00" || open.FimEm != "2026-01-02T09:20:00" ||
		open.Horas != 0.33 {
		t.Fatalf("passagem aberta deveria usar EnteredAt+RetentionSecs: %+v", open)
	}

	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, key := range []string{"usuarioId", "usuarioNome", "inicioEm", "fimEm", "horas"} {
		if !strings.Contains(string(raw), `"`+key+`"`) {
			t.Fatalf("chave %q ausente na slaTimeline: %s", key, raw)
		}
	}
}

func TestBuildUpdatePayloadTimelineDiff(t *testing.T) {
	slaEntry := storage.DepartmentSLA{
		Department: "Suporte", AgentID: 7, AgentName: "Maria Silva",
		EnteredAt: brTime(9, 0), FirstResponseAt: timePtr(brTime(9, 5)), ExitedAt: timePtr(brTime(9, 35)),
	}
	existing := &storage.TicketRecord{
		ERPTicketID:        1,
		CNPJ:               "12.345.678/0001-95",
		CodigoCliente:      "123",
		Status:             "EM_ANDAMENTO",
		NomePessoaAtendida: "Maria",
		Descricao:          "texto",
		Motivos:            []string{"Suporte"},
		Assuntos:           json.RawMessage(`{"Suporte":[]}`),
		SLATimeline:        []storage.DepartmentSLA{slaEntry},
	}
	current := &atendimentoDetalhe{
		ID:                 1,
		CNPJ:               stringPtr("12.345.678/0001-95"),
		CodigoCliente:      "123",
		Status:             "EM_ANDAMENTO",
		NomePessoaAtendida: "Maria",
		Descricao:          "texto",
		Motivos:            []string{"Suporte"},
		Assuntos:           json.RawMessage(`{"Suporte":[]}`),
		SLATimeline:        BuildSLATimeline(existing.SLATimeline),
	}
	desired := TicketPayload{
		CNPJ:               stringPtr("12.345.678/0001-95"),
		CodigoCliente:      "123",
		Status:             "EM_ANDAMENTO",
		NomePessoaAtendida: stringPtr("Maria"),
		Motivos:            []string{"Suporte"},
		Assuntos:           map[string][]string{"Suporte": {}},
		Descricao:          "texto",
		SLATimeline:        BuildSLATimeline(existing.SLATimeline),
	}

	update, _ := buildUpdatePayload(existing, current, desired)
	if !update.empty() {
		t.Fatalf("timeline igual não deveria gerar PUT: %+v", update)
	}

	desired.SLATimeline = []SLATimelineEntry{{
		UsuarioID: 8, UsuarioNome: "João",
		InicioEm: "2026-01-02T09:40:00", FimEm: "2026-01-02T10:00:00", Horas: 0.33,
	}}
	update, _ = buildUpdatePayload(existing, current, desired)
	if len(update.SLATimeline) != 1 || update.SLATimeline[0].UsuarioID != 8 {
		t.Fatalf("timeline alterada deveria ser enviada no PUT: %+v", update)
	}

	// GET sem slaTimeline: fallback para a timeline persistida no BadgerDB (cache/E2).
	current.SLATimeline = nil
	desired.SLATimeline = BuildSLATimeline(existing.SLATimeline)
	update, _ = buildUpdatePayload(existing, current, desired)
	if len(update.SLATimeline) != 0 {
		t.Fatalf("fallback E2 igual não deveria reenviar timeline: %+v", update)
	}
}

func TestIsResolvedStatusEnum(t *testing.T) {
	cases := map[string]bool{
		"RESOLVIDO":     true,
		"Resolvido":     true,
		"FINALIZADO":    true,
		"EM_ANDAMENTO":  false,
		"NAO_RESOLVIDO": false,
		"Não resolvido": false,
		"NÃO_RESOLVIDO": false,
		"":              false,
	}
	for status, want := range cases {
		if got := isResolvedStatus(status); got != want {
			t.Fatalf("isResolvedStatus(%q) = %v, esperado %v", status, got, want)
		}
	}
}

func TestResolveResponsavelIDRules(t *testing.T) {
	responsaveis := []Responsavel{
		{ID: 7, Nome: "Maria Silva", Usuario: "maria.silva"},
		{ID: 12, Nome: "Aron Silva", Usuario: "aron"},
		{ID: 21, Nome: "Carlos Henrique", Usuario: "carlos.h"},
		{ID: 22, Nome: "Carlos Silva", Usuario: "carlos.s"},
		{ID: 31, Nome: "Vinicius Souza", Usuario: "vinicius.s"},
		{ID: 32, Nome: "Vinicius Lima", Usuario: "vinicius.l"},
		{ID: 41, Nome: "João Pedro", Usuario: "joao.pedro"},
		{ID: 51, Nome: "Célia Nunes", Usuario: "celia"},
	}

	assertID := func(name string, want int) {
		t.Helper()
		id := ResolveResponsavelID(name, responsaveis)
		if want == 0 {
			if id != nil {
				t.Fatalf("ResolveResponsavelID(%q) = %d, esperado nil", name, *id)
			}
			return
		}
		if id == nil || *id != want {
			t.Fatalf("ResolveResponsavelID(%q) = %v, esperado %d", name, id, want)
		}
	}

	// 1. Match exato por nome completo (case/espaços normalizados).
	assertID("  maria   SILVA ", 7)
	// Acentos removidos nos dois lados.
	assertID("CELIA NUNES", 51)
	assertID("Célia Nunes", 51)
	// 2. Match exato por usuário quando o nome não bate.
	assertID("aron", 12)
	// 3. Nome de token único: candidato único por primeiro nome.
	assertID("joao", 41)
	// Ambiguidade por primeiro nome: não adivinha.
	assertID("carlos", 0)
	assertID("vinicius", 0)
	// Desconhecido -> nil.
	assertID("ninguem", 0)

	// Fallback configurado é aplicado quando não há resolução segura.
	if id := ResolveResponsavelIDWithFallback("carlos", responsaveis, 99); id == nil || *id != 99 {
		t.Fatalf("fallback esperado 99, obtido %v", id)
	}
	if id := ResolveResponsavelIDWithFallback("carlos", responsaveis, 0); id != nil {
		t.Fatalf("sem fallback deveria ser nil, obtido %v", id)
	}
}

func TestParseResponsaveisBody(t *testing.T) {
	direct := []byte(`[{"id":7,"nome":"Maria Silva","usuario":"maria.silva"},{"id":12,"name":"Aron","username":"aron"}]`)
	got := parseResponsaveisBody(direct)
	if len(got) != 2 || got[0].ID != 7 || got[1].ID != 12 || got[1].Nome != "Aron" || got[1].Usuario != "aron" {
		t.Fatalf("lista direta mal interpretada: %+v", got)
	}
	wrapped := []byte(`{"data":{"items":[{"id":21,"nome":"Carlos"}]}}`)
	got = parseResponsaveisBody(wrapped)
	if len(got) != 1 || got[0].ID != 21 {
		t.Fatalf("envelope data.items mal interpretado: %+v", got)
	}
	if got := parseResponsaveisBody([]byte(`{"items":[{"id":0,"nome":"sem id"}]}`)); len(got) != 0 {
		t.Fatalf("itens sem id válido deveriam ser descartados: %+v", got)
	}
}

func TestBuildCreatePayloadIncluiAtendenteResponsavel(t *testing.T) {
	responsavelID := 42
	out := buildCreatePayload(TicketPayload{
		CodigoCliente:        "123",
		Motivo:               "Suporte",
		Motivos:              []string{"Suporte"},
		AtendenteResponsavel: &responsavelID,
	})
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"atendenteResponsavel":42`) {
		t.Fatalf("atendenteResponsavel ausente no POST: %s", raw)
	}

	zero := 0
	cleaned := buildCreatePayload(TicketPayload{AtendenteResponsavel: &zero})
	rawClean, err := json.Marshal(cleaned)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(rawClean), `"atendenteResponsavel":0`) {
		t.Fatalf("atendenteResponsavel inválido deveria ser normalizado: %s", rawClean)
	}
}

func TestBuildUpdatePayloadAtendenteResponsavel(t *testing.T) {
	current := &atendimentoDetalhe{ID: 5, AtendenteResponsavel: json.RawMessage(`{"id":7}`)}
	existing := &storage.TicketRecord{ERPTicketID: 5}

	seven := 7
	update, _ := buildUpdatePayload(existing, current, TicketPayload{AtendenteResponsavel: &seven})
	if update.AtendenteResponsavel != nil {
		t.Fatalf("responsável inalterado não deveria ser reenviado: %+v", update)
	}

	eight := 8
	update, _ = buildUpdatePayload(existing, current, TicketPayload{AtendenteResponsavel: &eight})
	if update.AtendenteResponsavel == nil || *update.AtendenteResponsavel != 8 {
		t.Fatalf("responsável alterado deveria ir no update: %+v", update)
	}
}
