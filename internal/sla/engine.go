package sla

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"autochamados/internal/chatwoot"
	"autochamados/internal/config"
	"autochamados/internal/storage"
)

const (
	messageTypeIncoming = 0
	messageTypeOutgoing = 1
	messageTypeSystem   = 2

	defaultDepartment = "Sem departamento"
	timeLayout        = "15:04"

	// botAgentID é o ID reservado às contas de integração/bot no Chatwoot.
	// Essas contas nunca representam atendentes humanos e não podem assumir o SLA.
	botAgentID = 1

	// botAgentIDsEnvKey permite complementar o ID reservado com as contas de
	// integração/bot da instalação, em lista separada por vírgula.
	// Ex.: AUTOCHAMADOS_BOT_AGENT_IDS="1,42,57"
	botAgentIDsEnvKey = "AUTOCHAMADOS_BOT_AGENT_IDS"
	// chatwootBotAgentIDsEnvKey é aceito como alias para facilitar o deploy.
	chatwootBotAgentIDsEnvKey = "CHATWOOT_BOT_AGENT_IDS"
)

// ConversationTimestamps consolida os marcos temporais da conversa usados para
// preencher as datas/horas do atendimento no ERP.
type ConversationTimestamps struct {
	CreatedAt       time.Time  // criação da conversa no Chatwoot
	StartedAt       time.Time  // primeira mensagem trocada no WhatsApp
	FirstResponseAt *time.Time // primeira resposta do atendente humano ativo
	LastActivityAt  time.Time  // última atividade registrada
	ClosedAt        *time.Time // encerramento (apenas quando resolvida/fechada)

	// ChamadoAt é a mensagem do cliente imediatamente anterior à primeira resposta
	// do atendente humano ativo (horaChamado no ERP).
	ChamadoAt time.Time
	// InicioEfetivoAt é a primeira resposta do atendente humano ativo
	// (horaInicioEfetivo no ERP) e nunca é anterior a ChamadoAt.
	InicioEfetivoAt *time.Time
	// FinalizadoAt é o encerramento efetivo (dataFinalizacao/horaFinalizacao no ERP),
	// preenchido somente quando a conversa está resolvida/fechada.
	FinalizadoAt *time.Time
}

// AnalysisResult é o resultado da análise determinística de SLA multi-departamento.
// Timeline carrega a passagem do chamado por cada departamento, na ordem cronológica.
// FinalAgentID/FinalAgentName apontam somente para atendentes humanos: contas de
// integração/bot (ex.: Zapeficaz, agent_id == 1 ou IDs configurados) nunca assumem o SLA.
type AnalysisResult struct {
	Timestamps        ConversationTimestamps
	Timeline          []storage.DepartmentSLA
	HasTransfers      bool
	TransferSummary   string
	FinalDepartment   string
	FinalAgentID      int
	FinalAgentName    string
	TotalResponseSecs int64
	// Resolution consolida os eventos de sistema de resolução/reabertura da conversa.
	Resolution ResolutionInfo
}

// segment é o estado interno de uma passagem por departamento antes de virar DepartmentSLA.
type segment struct {
	department    string
	agentID       int
	agentName     string
	lastAgentID   int    // último atendente humano que respondeu no segmento
	lastAgentName string // último atendente humano que respondeu no segmento
	enteredAt     time.Time
	firstReplyAt  *time.Time
	lastReplyAt   *time.Time
	exitedAt      *time.Time
}

// AnalyzeConversation percorre as mensagens em ordem cronológica e monta a timeline de
// SLA por departamento, detectando transferências por dois sinais determinísticos:
// mensagens de sistema que anunciam transferência/atribuição e mudança do departamento
// do atendente que responde.
//
// Contas de integração/bot nunca abrem segmento, nunca contam como primeira resposta e
// nunca assumem FinalAgentName. Os marcos ChamadoAt/InicioEfetivoAt/FinalizadoAt ficam
// alinhados ao atendente humano ativo para preencher horaChamado/horaInicioEfetivo e
// dataFinalizacao/horaFinalizacao no ERP.
func AnalyzeConversation(conv chatwoot.Conversation, messages []chatwoot.Message, orgMap *chatwoot.OrganizationMap) AnalysisResult {
	if orgMap == nil {
		orgMap = emptyOrganizationMap()
	}

	resolution := ExtractResolutionInfo(messages)
	result := AnalysisResult{
		Timestamps: buildTimestamps(conv, messages, orgMap, resolution),
		Resolution: resolution,
	}

	segments := buildSegments(conv, messages, orgMap, result.Timestamps)
	result.Timeline = finalizeTimeline(segments, result.Timestamps)
	for _, entry := range result.Timeline {
		result.TotalResponseSecs += entry.FirstResponseSecs
	}

	result.HasTransfers = len(result.Timeline) > 1
	result.FinalDepartment = defaultDepartment
	if last := len(result.Timeline) - 1; last >= 0 {
		if department := strings.TrimSpace(result.Timeline[last].Department); department != "" {
			result.FinalDepartment = department
		}
	}

	result.FinalAgentID, result.FinalAgentName = resolveFinalHumanAgent(segments, result.Timeline, conv, orgMap, result.Resolution)
	alignInteractionTimestamps(&result.Timestamps, segments, messages, orgMap, result.FinalAgentID, result.FinalAgentName)

	if result.HasTransfers {
		result.TransferSummary = buildTransferSummary(result.Timeline)
	}

	return result
}

// resolveFinalHumanAgent escolhe o atendente humano ativo da conversa (o último que
// efetivamente respondeu), ignorando contas de integração/bot, e preserva o responsável
// mesmo quando ele não pertence a nenhum time do Chatwoot.
func resolveFinalHumanAgent(segments []*segment, timeline []storage.DepartmentSLA, conv chatwoot.Conversation, orgMap *chatwoot.OrganizationMap, resolution ResolutionInfo) (int, string) {
	// Em conversa encerrada, o autor humano da mensagem de sistema de resolução é a
	// verdade sobre quem finalizou o atendimento; uma atribuição posterior (atividade
	// tardia) não pode sobrescrever esse responsável.
	if isClosedStatus(conv.Status) && !resolution.EndsReopened && resolution.Resolved && resolution.ResolverIsHuman() {
		resolver := strings.TrimSpace(resolution.LastResolver)
		return resolverAgentID(resolver, segments, timeline, orgMap), resolver
	}

	for i := len(segments) - 1; i >= 0; i-- {
		seg := segments[i]
		if seg == nil || seg.firstReplyAt == nil {
			continue
		}
		if id, name, ok := humanAgentReference(seg.lastAgentID, seg.lastAgentName); ok {
			return id, name
		}
	}

	for i := len(segments) - 1; i >= 0; i-- {
		seg := segments[i]
		if seg == nil {
			continue
		}
		if id, name, ok := humanAgentReference(seg.agentID, seg.agentName); ok {
			return id, name
		}
	}

	for i := len(timeline) - 1; i >= 0; i-- {
		if id, name, ok := humanAgentReference(timeline[i].AgentID, timeline[i].AgentName); ok {
			return id, name
		}
	}

	if name := humanAssigneeName(conv); name != "" {
		return conv.Meta.Assignee.ID, name
	}
	return 0, ""
}

// resolverAgentID tenta herdar o ID do atendente que resolveu a conversa a partir dos
// segmentos, da timeline e do mapa de agentes do Chatwoot (0 quando desconhecido).
func resolverAgentID(resolver string, segments []*segment, timeline []storage.DepartmentSLA, orgMap *chatwoot.OrganizationMap) int {
	target := normalizeNameForMatch(resolver)
	if target == "" {
		return 0
	}
	for i := len(segments) - 1; i >= 0; i-- {
		seg := segments[i]
		if seg == nil {
			continue
		}
		if seg.lastAgentID > 0 && normalizeNameForMatch(seg.lastAgentName) == target {
			return seg.lastAgentID
		}
		if seg.agentID > 0 && normalizeNameForMatch(seg.agentName) == target {
			return seg.agentID
		}
	}
	for i := len(timeline) - 1; i >= 0; i-- {
		if timeline[i].AgentID > 0 && normalizeNameForMatch(timeline[i].AgentName) == target {
			return timeline[i].AgentID
		}
	}
	if orgMap != nil {
		for id, name := range orgMap.AgentsByID {
			if id > 0 && normalizeNameForMatch(name) == target {
				return id
			}
		}
	}
	return 0
}

// humanAgentReference devolve ID e nome somente quando o atendente é humano.
func humanAgentReference(agentID int, agentName string) (int, string, bool) {
	name := strings.TrimSpace(agentName)
	if name == "" || isBotAgent(agentID, name) {
		return 0, "", false
	}
	if agentID < 0 {
		agentID = 0
	}
	return agentID, name, true
}

// humanAssigneeName devolve o atendente atribuído apenas quando ele é humano.
func humanAssigneeName(conv chatwoot.Conversation) string {
	if isBotAssignee(conv) {
		return ""
	}
	return strings.TrimSpace(conv.Meta.Assignee.Name)
}

// emptyOrganizationMap devolve um mapa vazio para evitar verificações nulas espalhadas.
func emptyOrganizationMap() *chatwoot.OrganizationMap {
	return &chatwoot.OrganizationMap{
		TeamsByID:        map[int]string{},
		TeamsByName:      map[string]int{},
		AgentsByID:       map[int]string{},
		AgentDepartments: map[int][]string{},
	}
}

// alignInteractionTimestamps alinha os marcos do ERP ao atendente humano ativo:
// InicioEfetivoAt recebe a primeira resposta humana desse atendente e ChamadoAt a
// mensagem do cliente imediatamente anterior a ela, garantindo InicioEfetivoAt >=
// ChamadoAt. FinalizadoAt acompanha o encerramento quando a conversa está resolvida.
func alignInteractionTimestamps(ts *ConversationTimestamps, segments []*segment, messages []chatwoot.Message, orgMap *chatwoot.OrganizationMap, agentID int, agentName string) {
	if ts == nil {
		return
	}

	openedAt := openingFallback(*ts)

	replyAt, replied := activeHumanFirstReply(messages, orgMap, agentID, agentName, segments)
	if !replied {
		// Sem resposta humana: mantém a abertura normal e não inventa início efetivo.
		ts.ChamadoAt = openedAt
		ts.InicioEfetivoAt = nil
	} else {
		startedAt := replyAt.In(config.BrLocation)
		opened := openedAt
		if triggerAt, found := customerTriggerBefore(messages, startedAt); found {
			opened = triggerAt
		} else if isOutboundConversation(messages) {
			// Conversa iniciada pelo atendente: o chamado começa na primeira resposta,
			// não na criação do registro no Chatwoot.
			opened = startedAt
		}
		if opened.IsZero() || opened.After(startedAt) {
			opened = startedAt
		}
		ts.ChamadoAt = opened
		ts.InicioEfetivoAt = &startedAt
		// A primeira resposta consolidada passa a ser a do atendente ativo, mantendo
		// o fallback de início efetivo coerente com a timeline.
		ts.FirstResponseAt = &startedAt
	}

	ts.FinalizadoAt = nil
	if ts.ClosedAt == nil {
		return
	}

	closed := ts.ClosedAt.In(config.BrLocation)
	if ts.InicioEfetivoAt != nil && closed.Before(*ts.InicioEfetivoAt) {
		closed = *ts.InicioEfetivoAt
	}
	if closed.Before(ts.ChamadoAt) {
		closed = ts.ChamadoAt
	}
	ts.ClosedAt = &closed
	ts.FinalizadoAt = &closed
}

// openingFallback define a abertura do chamado quando não há mensagem do cliente antes
// da resposta humana (ex.: conversa iniciada pelo próprio atendente).
func openingFallback(ts ConversationTimestamps) time.Time {
	switch {
	case !ts.CreatedAt.IsZero():
		return ts.CreatedAt.In(config.BrLocation)
	case !ts.StartedAt.IsZero():
		return ts.StartedAt.In(config.BrLocation)
	default:
		return ts.LastActivityAt.In(config.BrLocation)
	}
}

// activeHumanFirstReply devolve a primeira resposta do atendente humano ativo usando o
// final da timeline como referência quando o ID/nome não chega resolvido.
func activeHumanFirstReply(messages []chatwoot.Message, orgMap *chatwoot.OrganizationMap, agentID int, agentName string, segments []*segment) (time.Time, bool) {
	if at, ok := agentFirstReplyAt(messages, orgMap, agentID, agentName); ok {
		return at, true
	}

	if id, name, ok := lastRepliedHumanSegment(segments); ok {
		if at, found := agentFirstReplyAt(messages, orgMap, id, name); found {
			return at, true
		}
	}

	return time.Time{}, false
}

// lastRepliedHumanSegment devolve o atendente humano que respondeu por último.
func lastRepliedHumanSegment(segments []*segment) (int, string, bool) {
	for i := len(segments) - 1; i >= 0; i-- {
		seg := segments[i]
		if seg == nil || seg.firstReplyAt == nil {
			continue
		}
		if id, name, ok := humanAgentReference(seg.lastAgentID, seg.lastAgentName); ok {
			return id, name, true
		}
	}
	return 0, "", false
}

// agentFirstReplyAt localiza a primeira mensagem de saída do atendente humano informado,
// casando primeiro pelo ID e, na falta dele, pelo nome normalizado.
func agentFirstReplyAt(messages []chatwoot.Message, orgMap *chatwoot.OrganizationMap, agentID int, agentName string) (time.Time, bool) {
	if agentID > 0 {
		for _, msg := range messages {
			if !isHumanAgentMessage(msg, orgMap) || msg.Sender.ID != agentID {
				continue
			}
			if at := messageTime(msg); !at.IsZero() {
				return at, true
			}
		}
	}

	name := normalizeNameForMatch(agentName)
	if name == "" {
		return time.Time{}, false
	}

	for _, msg := range messages {
		if !isHumanAgentMessage(msg, orgMap) {
			continue
		}
		if normalizeNameForMatch(msg.Sender.Name) != name {
			continue
		}
		if at := messageTime(msg); !at.IsZero() {
			return at, true
		}
	}

	return time.Time{}, false
}

// isOutboundConversation indica se a primeira mensagem não-sistema partiu do atendente
// (conversa iniciada pelo próprio atendimento, sem gatilho do cliente).
func isOutboundConversation(messages []chatwoot.Message) bool {
	for _, msg := range messages {
		if msg.MessageType == messageTypeSystem {
			continue
		}
		return msg.MessageType == messageTypeOutgoing
	}
	return false
}

// customerTriggerBefore devolve a última mensagem do cliente anterior à resposta humana
// (a que disparou o atendimento). Notas internas e automações não contam.
func customerTriggerBefore(messages []chatwoot.Message, before time.Time) (time.Time, bool) {
	var trigger time.Time
	found := false

	for _, msg := range messages {
		if msg.MessageType != messageTypeIncoming {
			continue
		}
		at := messageTime(msg)
		if at.IsZero() {
			continue
		}
		if !before.IsZero() && at.After(before) {
			break
		}
		trigger = at
		found = true
	}

	return trigger, found
}

// buildSegments caminha pelas mensagens identificando em qual departamento cada
// atendente humano atuou, fechando o segmento anterior sempre que houver transferência.
func buildSegments(conv chatwoot.Conversation, messages []chatwoot.Message, orgMap *chatwoot.OrganizationMap, ts ConversationTimestamps) []*segment {
	segments := make([]*segment, 0, 2)

	open := func(department string, agentID int, agentName string, at time.Time) {
		if at.IsZero() {
			at = ts.StartedAt
		}
		segments = append(segments, &segment{
			department: normalizeDepartment(department),
			agentID:    agentID,
			agentName:  strings.TrimSpace(agentName),
			enteredAt:  at.In(config.BrLocation),
		})
	}

	current := func() *segment {
		if len(segments) == 0 {
			return nil
		}
		return segments[len(segments)-1]
	}

	closeCurrent := func(at time.Time) {
		seg := current()
		if seg == nil || seg.exitedAt != nil {
			return
		}
		stamp := at.In(config.BrLocation)
		if stamp.Before(seg.enteredAt) {
			stamp = seg.enteredAt
		}
		seg.exitedAt = &stamp
	}

	// Segmento inicial: departamento/atendente humano em que a conversa foi aberta.
	initialTeam := strings.TrimSpace(conv.Meta.Team.Name)
	initialAgentID := conv.Meta.Assignee.ID
	initialAgentName := strings.TrimSpace(conv.Meta.Assignee.Name)
	if isBotAssignee(conv) || isBotAgent(initialAgentID, initialAgentName) {
		// Conta de integração/bot: o SLA herda apenas o departamento, nunca o "atendente".
		initialAgentID = 0
		initialAgentName = ""
	}
	if initialTeam != "" || initialAgentID != 0 || initialAgentName != "" {
		open(initialTeam, initialAgentID, initialAgentName, ts.StartedAt)
		if seg := current(); seg != nil && initialAgentName != "" {
			seg.lastAgentID = initialAgentID
			seg.lastAgentName = initialAgentName
		}
	}

	// Atividade tardia (ex.: atribuição/reações depois da resolução) não pode abrir
	// novos segmentos nem esticar o fimEm da timeline de uma conversa já encerrada.
	var lateCutoff time.Time
	if isClosedStatus(conv.Status) && ts.ClosedAt != nil && !ts.ClosedAt.IsZero() {
		lateCutoff = *ts.ClosedAt
	}

	for _, msg := range messages {
		at := messageTime(msg)
		if !lateCutoff.IsZero() && !at.IsZero() && at.After(lateCutoff) {
			continue
		}

		if msg.MessageType == messageTypeSystem {
			if target := transferTarget(msg.Content, orgMap, departmentOf(current())); target != "" {
				closeCurrent(at)
				open(target, 0, "", at)
			}
			continue
		}

		if !isAgentMessage(msg) {
			continue
		}

		// Integrações/bots respondem automaticamente: não contam como primeira
		// resposta humana, não abrem segmentos e não assumem a titularidade do SLA.
		if isBotSender(orgMap, msg.Sender.ID, msg.Sender.Name) {
			continue
		}

		agentTeam := agentDepartment(orgMap, msg.Sender.ID)
		department := agentTeam
		agentName := strings.TrimSpace(msg.Sender.Name)

		seg := current()
		if seg == nil && agentTeam == "" {
			// Atendente sem time cadastrado: herda o departamento da conversa para
			// abrir a linha do tempo sem rótulo vazio (nunca quebra o cálculo).
			department = strings.TrimSpace(conv.Meta.Team.Name)
		}

		switch {
		case seg == nil:
			// Primeira resposta humana da conversa. Sem time cadastrado o segmento abre
			// no início da conversa (fallback de departamento) para não zerar o SLA.
			enteredAt := at
			if agentTeam == "" && !ts.StartedAt.IsZero() && (enteredAt.IsZero() || ts.StartedAt.Before(enteredAt)) {
				enteredAt = ts.StartedAt
			}
			open(department, msg.Sender.ID, agentName, enteredAt)
			seg = current()
		case agentTeam != "" && seg.department != "" &&
			!strings.EqualFold(agentTeam, seg.department) && seg.agentID != msg.Sender.ID:
			closeCurrent(at)
			open(agentTeam, msg.Sender.ID, agentName, at)
			seg = current()
		default:
			if seg.agentID == 0 {
				seg.agentID = msg.Sender.ID
			}
			if seg.agentName == "" {
				seg.agentName = agentName
			}
		}

		if seg != nil && agentName != "" {
			seg.lastAgentID = msg.Sender.ID
			seg.lastAgentName = agentName
		}

		if seg != nil && !at.IsZero() {
			reply := at
			if reply.Before(seg.enteredAt) {
				reply = seg.enteredAt
			}
			if seg.firstReplyAt == nil {
				seg.firstReplyAt = &reply
			}
			if seg.lastReplyAt == nil || reply.After(*seg.lastReplyAt) {
				seg.lastReplyAt = &reply
			}
		}
	}

	// Encerra o último segmento apenas se a conversa já foi resolvida/fechada e não
	// foi reaberta (ClosedAt nil). O encerramento usa o horário da resolução para que
	// atividade tardia (ex.: atribuição após resolver) não estenda o fimEm da timeline.
	if seg := current(); seg != nil && seg.exitedAt == nil && isClosedStatus(conv.Status) && ts.ClosedAt != nil {
		closed := ts.LastActivityAt
		if ts.ClosedAt != nil && !ts.ClosedAt.IsZero() {
			closed = *ts.ClosedAt
		}
		if closed.IsZero() {
			closed = seg.enteredAt
		}
		closeCurrent(closed)
	}

	return segments
}

// finalizeTimeline converte os segmentos internos em storage.DepartmentSLA,
// calculando tempo de primeira resposta, retenção e transferência sem resposta.
func finalizeTimeline(segments []*segment, ts ConversationTimestamps) []storage.DepartmentSLA {
	timeline := make([]storage.DepartmentSLA, 0, len(segments))

	for i, seg := range segments {
		entry := storage.DepartmentSLA{
			Department: seg.department,
			AgentID:    seg.agentID,
			AgentName:  seg.agentName,
			EnteredAt:  seg.enteredAt,
		}

		// O responsável do segmento é o último atendente humano que respondeu nele.
		if id, name, ok := humanAgentReference(seg.lastAgentID, seg.lastAgentName); ok {
			entry.AgentID = id
			entry.AgentName = name
		}

		// Defensivo: nenhuma conta de integração/bot pode aparecer como atendente humano.
		if entry.AgentName != "" && isBotAgent(entry.AgentID, entry.AgentName) {
			entry.AgentID = 0
			entry.AgentName = ""
		}

		if seg.firstReplyAt != nil {
			reply := *seg.firstReplyAt
			entry.FirstResponseAt = &reply
			if delta := reply.Sub(seg.enteredAt); delta > 0 {
				entry.FirstResponseSecs = int64(delta.Seconds())
			}
		}

		if seg.exitedAt != nil {
			exit := *seg.exitedAt
			entry.ExitedAt = &exit
			if delta := exit.Sub(seg.enteredAt); delta > 0 {
				entry.RetentionSecs = int64(delta.Seconds())
			}
		} else if !ts.LastActivityAt.IsZero() {
			if delta := ts.LastActivityAt.Sub(seg.enteredAt); delta > 0 {
				entry.RetentionSecs = int64(delta.Seconds())
			}
		}

		// Segmento intermediário encerrado sem nenhuma resposta do atendente.
		if i < len(segments)-1 && seg.firstReplyAt == nil {
			entry.TransferredNoReply = true
		}

		timeline = append(timeline, entry)
	}

	return timeline
}

// buildTransferSummary descreve a etapa inicial de cada transferência para orientar a LLM.
func buildTransferSummary(timeline []storage.DepartmentSLA) string {
	if len(timeline) < 2 {
		return ""
	}

	parts := make([]string, 0, len(timeline)-1)
	for i := 0; i < len(timeline)-1; i++ {
		current := timeline[i]
		next := timeline[i+1]

		agent := ""
		if name := strings.TrimSpace(current.AgentName); name != "" {
			agent = fmt.Sprintf(" (atendente %s)", name)
		}

		window := ""
		if current.ExitedAt != nil {
			window = fmt.Sprintf(", das %s às %s",
				current.EnteredAt.In(config.BrLocation).Format(timeLayout),
				current.ExitedAt.In(config.BrLocation).Format(timeLayout))
		} else {
			window = fmt.Sprintf(", a partir das %s",
				current.EnteredAt.In(config.BrLocation).Format(timeLayout))
		}

		parts = append(parts, fmt.Sprintf("O departamento %s%s atendeu o cliente%s e transferiu o chamado para %s.",
			current.Department, agent, window, next.Department))
	}

	return strings.Join(parts, " ")
}

// buildTimestamps consolida criação, início efetivo, primeira resposta humana, última atividade e encerramento.
func buildTimestamps(conv chatwoot.Conversation, messages []chatwoot.Message, orgMap *chatwoot.OrganizationMap, resolution ResolutionInfo) ConversationTimestamps {
	ts := ConversationTimestamps{}

	if conv.CreatedAt > 0 {
		ts.CreatedAt = time.Unix(conv.CreatedAt, 0).In(config.BrLocation)
	}

	for _, msg := range messages {
		if msg.MessageType == messageTypeSystem {
			continue
		}
		if at := messageTime(msg); !at.IsZero() {
			ts.StartedAt = at
			break
		}
	}
	if ts.StartedAt.IsZero() {
		ts.StartedAt = ts.CreatedAt
	}
	if ts.CreatedAt.IsZero() {
		ts.CreatedAt = ts.StartedAt
	}

	for _, msg := range messages {
		if !isHumanAgentMessage(msg, orgMap) {
			continue
		}
		if at := messageTime(msg); !at.IsZero() {
			ts.FirstResponseAt = &at
			break
		}
	}

	lastActivity := conv.LastActivityAt
	if lastActivity == 0 && conv.UpdatedAt > 0 {
		lastActivity = int64(conv.UpdatedAt)
	}
	if lastActivity > 0 {
		ts.LastActivityAt = time.Unix(lastActivity, 0).In(config.BrLocation)
	} else if len(messages) > 0 {
		ts.LastActivityAt = messageTime(messages[len(messages)-1])
	}

	// A última mensagem da conversa nunca pode ser posterior à última atividade.
	if lastMessageAt := lastMessageTime(messages); !lastMessageAt.IsZero() &&
		(ts.LastActivityAt.IsZero() || lastMessageAt.After(ts.LastActivityAt)) {
		ts.LastActivityAt = lastMessageAt
	}

	if ts.LastActivityAt.IsZero() {
		ts.LastActivityAt = ts.StartedAt
	}

	// Encerramento consistente: nunca antes do início real da conversa. Quando há
	// mensagem de sistema de resolução (e nenhuma reabertura posterior), o horário
	// dessa mensagem é o encerramento efetivo, ignorando atividade tardia.
	if resolution.EndsReopened {
		// Conversa reaberta não tem encerramento efetivo: o ERP deve limpar a finalização.
		return ts
	}
	if isClosedStatus(conv.Status) {
		closed := ts.LastActivityAt
		if resolution.Resolved && resolution.LastResolvedAt != nil &&
			!resolution.LastResolvedAt.IsZero() {
			closed = *resolution.LastResolvedAt
		}
		if closed.IsZero() {
			closed = ts.StartedAt
		}
		if !ts.StartedAt.IsZero() && closed.Before(ts.StartedAt) {
			closed = ts.StartedAt
		}
		ts.ClosedAt = &closed
	}

	return ts
}

// lastMessageTime devolve o horário da última mensagem conhecida (zero quando ausente).
func lastMessageTime(messages []chatwoot.Message) time.Time {
	for i := len(messages) - 1; i >= 0; i-- {
		if at := messageTime(messages[i]); !at.IsZero() {
			return at
		}
	}
	return time.Time{}
}

// messageTime converte o epoch (segundos) da mensagem para o fuso oficial de operação.
func messageTime(msg chatwoot.Message) time.Time {
	if msg.CreatedAt <= 0 {
		return time.Time{}
	}
	return time.Unix(msg.CreatedAt, 0).In(config.BrLocation)
}

// nonHumanSenderTypes listam os tipos de remetente que nunca representam um atendente
// humano (contatos e contas de integração/bot do Chatwoot).
var nonHumanSenderTypes = map[string]struct{}{
	"contact":     {},
	"agent_bot":   {},
	"agentbot":    {},
	"bot":         {},
	"integration": {},
	"system":      {},
}

// isAgentMessage indica se a mensagem partiu de um atendente humano (mensagem de saída).
func isAgentMessage(msg chatwoot.Message) bool {
	if msg.MessageType != messageTypeOutgoing {
		return false
	}

	senderType := strings.ToLower(strings.TrimSpace(msg.Sender.Type))
	if _, blocked := nonHumanSenderTypes[senderType]; blocked {
		return false
	}

	return true
}

// isHumanAgentMessage reforça isAgentMessage excluindo contas de integração/bot,
// que respondem automaticamente e não devem contaminar métricas humanas de SLA.
func isHumanAgentMessage(msg chatwoot.Message, orgMap *chatwoot.OrganizationMap) bool {
	if !isAgentMessage(msg) {
		return false
	}
	return !isBotSender(orgMap, msg.Sender.ID, msg.Sender.Name)
}

// botNameMarkers listam fragmentos de nome usados por integrações/automações no Chatwoot.
// A comparação é feita por palavra inteira para não confundir nomes humanos (ex.: "Botelho").
var botNameMarkers = []string{
	"zapeficaz",
	"zapficaz",
	"zapeficaz bot",
	"bot",
	"chatbot",
	"chat bot",
	"robo",
	"robot",
	"automacao",
	"automatico",
	"automatica",
	"atendimento automatico",
	"atendimento virtual",
	"integracao",
	"integration",
	"webhook",
	"noreply",
	"no reply",
	"notificacao",
	"notificacoes",
}

// botAccentReplacer remove acentos para comparar nomes de integração sem depender da grafia.
var botAccentReplacer = strings.NewReplacer(
	"á", "a", "à", "a", "â", "a", "ã", "a", "ä", "a",
	"é", "e", "è", "e", "ê", "e", "ë", "e",
	"í", "i", "ì", "i", "î", "i", "ï", "i",
	"ó", "o", "ò", "o", "ô", "o", "õ", "o", "ö", "o",
	"ú", "u", "ù", "u", "û", "u", "ü", "u",
	"ç", "c", "ñ", "n",
)

// configuredBotIDsCache guarda a lista de IDs de integração/bot configurada no ambiente.
var (
	configuredBotIDsOnce sync.Once
	configuredBotIDsSet  map[int]struct{}
)

// normalizeNameForMatch padroniza o nome para comparação (minúsculas, sem acento, sem espaços extras).
func normalizeNameForMatch(name string) string {
	trimmed := strings.TrimSpace(strings.ToLower(name))
	if trimmed == "" {
		return ""
	}
	return botAccentReplacer.Replace(trimmed)
}

// configuredBotAgentIDs devolve os IDs de integração/bot informados no ambiente
// (AUTOCHAMADOS_BOT_AGENT_IDS ou CHATWOOT_BOT_AGENT_IDS, separados por vírgula),
// mantendo o ID reservado sempre incluído.
func configuredBotAgentIDs() map[int]struct{} {
	configuredBotIDsOnce.Do(func() {
		ids := map[int]struct{}{botAgentID: {}}
		for _, key := range []string{botAgentIDsEnvKey, chatwootBotAgentIDsEnvKey} {
			for _, part := range strings.Split(os.Getenv(key), ",") {
				trimmed := strings.TrimSpace(part)
				if trimmed == "" {
					continue
				}
				id, err := strconv.Atoi(trimmed)
				if err != nil || id <= 0 {
					continue
				}
				ids[id] = struct{}{}
			}
		}
		configuredBotIDsSet = ids
	})

	return configuredBotIDsSet
}

// isBotAgent identifica contas de integração/bot por ID reservado, por ID configurado
// no ambiente ou por padrão de nome.
func isBotAgent(agentID int, agentName string) bool {
	if agentID > 0 {
		if _, bot := configuredBotAgentIDs()[agentID]; bot {
			return true
		}
	}

	name := normalizeNameForMatch(agentName)
	if name == "" {
		return false
	}

	for _, marker := range botNameMarkers {
		if containsWholePhrase(name, marker) {
			return true
		}
	}

	return false
}

// isBotSender resolve o nome do remetente (mensagem ou mapa da organização) antes de classificar.
func isBotSender(orgMap *chatwoot.OrganizationMap, agentID int, agentName string) bool {
	name := strings.TrimSpace(agentName)
	if name == "" && orgMap != nil && agentID > 0 {
		name = strings.TrimSpace(orgMap.AgentsByID[agentID])
	}
	return isBotAgent(agentID, name)
}

// isBotAssignee verifica o tipo do atendente atribuído à conversa (User x AgentBot).
func isBotAssignee(conv chatwoot.Conversation) bool {
	switch strings.ToLower(strings.TrimSpace(conv.Meta.Assignee.Type)) {
	case "agentbot", "agent_bot", "bot":
		return true
	}
	return isBotAgent(conv.Meta.Assignee.ID, conv.Meta.Assignee.Name)
}

// containsWholePhrase verifica se phrase aparece em text respeitando limites de palavra.
func containsWholePhrase(text, phrase string) bool {
	if text == "" || phrase == "" {
		return false
	}

	for offset := 0; offset < len(text); {
		idx := strings.Index(text[offset:], phrase)
		if idx < 0 {
			return false
		}

		begin := offset + idx
		end := begin + len(phrase)
		leftOK := begin == 0 || !isNameWordByte(text[begin-1])
		rightOK := end == len(text) || !isNameWordByte(text[end])
		if leftOK && rightOK {
			return true
		}

		offset = begin + 1
	}

	return false
}

// isNameWordByte indica se o byte pertence a uma palavra (letra, dígito, "_" ou não-ASCII).
func isNameWordByte(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z':
		return true
	case b >= '0' && b <= '9':
		return true
	case b == '_':
		return true
	case b >= 0x80:
		return true
	}
	return false
}

// agentDepartment resolve o departamento do atendente ("" quando não mapeado).
func agentDepartment(orgMap *chatwoot.OrganizationMap, agentID int) string {
	if orgMap == nil || agentID <= 0 {
		return ""
	}

	for _, department := range orgMap.AgentDepartments[agentID] {
		if trimmed := strings.TrimSpace(department); trimmed != "" {
			return trimmed
		}
	}

	return ""
}

// transferTarget identifica o departamento de destino anunciado em uma mensagem de sistema.
func transferTarget(content string, orgMap *chatwoot.OrganizationMap, currentDepartment string) string {
	lower := strings.ToLower(strings.TrimSpace(content))
	if lower == "" || orgMap == nil {
		return ""
	}

	if !strings.Contains(lower, "transfer") &&
		!strings.Contains(lower, "atribu") &&
		!strings.Contains(lower, "encaminh") {
		return ""
	}

	names := make([]string, 0, len(orgMap.TeamsByID))
	for _, name := range orgMap.TeamsByID {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			names = append(names, trimmed)
		}
	}

	// Nomes maiores primeiro para casar "Suporte Avançado" antes de "Suporte".
	sort.Slice(names, func(i, j int) bool {
		if len(names[i]) == len(names[j]) {
			return names[i] < names[j]
		}
		return len(names[i]) > len(names[j])
	})

	for _, name := range names {
		if currentDepartment != "" && strings.EqualFold(name, currentDepartment) {
			continue
		}
		if strings.Contains(lower, strings.ToLower(name)) {
			return name
		}
	}

	return ""
}

// departmentOf devolve o departamento do segmento informado (tolerante a nil).
func departmentOf(seg *segment) string {
	if seg == nil {
		return ""
	}
	return seg.department
}

// normalizeDepartment aplica o rótulo padrão quando o departamento é desconhecido.
func normalizeDepartment(department string) string {
	if trimmed := strings.TrimSpace(department); trimmed != "" {
		return trimmed
	}
	return defaultDepartment
}

// isClosedStatus indica status finais do Chatwoot.
func isClosedStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "resolved", "closed":
		return true
	}
	return false
}
