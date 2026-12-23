package erp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
)

// Responsavel representa um atendente/responsável do Kanban retornado por
// GET /api/responsaveis. Apenas o ID numérico é enviado ao ERP (atendenteResponsavel);
// Nome e Usuario servem exclusivamente ao mapeamento a partir do agente do Chatwoot.
type Responsavel struct {
	ID      int    `json:"id"`
	Nome    string `json:"nome"`
	Usuario string `json:"usuario"`
}

// responsavelItem cobre os aliases de campo aceitos na resposta de /api/responsaveis.
type responsavelItem struct {
	ID       int    `json:"id"`
	Nome     string `json:"nome"`
	Name     string `json:"name"`
	Usuario  string `json:"usuario"`
	Username string `json:"username"`
	Login    string `json:"login"`
}

func (item responsavelItem) toResponsavel() Responsavel {
	return Responsavel{
		ID:      item.ID,
		Nome:    firstNonEmpty(item.Nome, item.Name),
		Usuario: firstNonEmpty(item.Usuario, item.Username, item.Login),
	}
}

// FetchResponsaveis consulta GET /api/responsaveis e devolve os responsáveis do Kanban.
// Quando o endpoint não existe (404/405), retorna nil sem erro para que o processamento
// siga com o fallback de atendenteResponsavel.
func (c *Client) FetchResponsaveis() ([]Responsavel, error) {
	endpoint := fmt.Sprintf("%s/api/responsaveis", c.baseURL)
	body, err := c.doRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		var httpErr *apiError
		if errors.As(err, &httpErr) && httpErr.isRouteUnavailable() {
			log.Printf("[AVISO ERP] Endpoint /api/responsaveis indisponível (HTTP %d); atendenteResponsavel ficará sem mapeamento.", httpErr.StatusCode)
			return nil, nil
		}
		return nil, fmt.Errorf("falha ao carregar responsaveis do ERP: %w", err)
	}
	return parseResponsaveisBody(body), nil
}

// parseResponsaveisBody interpreta o corpo de GET /api/responsaveis aceitando tanto uma
// lista direta ([{...}]) quanto envelopes com items/results/responsaveis ou data (lista ou
// objeto paginado).
func parseResponsaveisBody(body []byte) []Responsavel {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '[' {
		var items []responsavelItem
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil
		}
		return toResponsaveis(items)
	}

	var envelope struct {
		Data         json.RawMessage   `json:"data"`
		Items        []responsavelItem `json:"items"`
		Results      []responsavelItem `json:"results"`
		Responsaveis []responsavelItem `json:"responsaveis"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return nil
	}
	if items := firstResponsavelItems(envelope.Items, envelope.Results, envelope.Responsaveis); len(items) > 0 {
		return toResponsaveis(items)
	}
	if len(envelope.Data) > 0 {
		return parseNestedResponsaveis(bytes.TrimSpace(envelope.Data))
	}
	return nil
}

func parseNestedResponsaveis(raw []byte) []Responsavel {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	if raw[0] == '[' {
		var items []responsavelItem
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil
		}
		return toResponsaveis(items)
	}
	var inner struct {
		Items        []responsavelItem `json:"items"`
		Results      []responsavelItem `json:"results"`
		Responsaveis []responsavelItem `json:"responsaveis"`
	}
	if err := json.Unmarshal(raw, &inner); err != nil {
		return nil
	}
	return toResponsaveis(firstResponsavelItems(inner.Items, inner.Results, inner.Responsaveis))
}

func firstResponsavelItems(lists ...[]responsavelItem) []responsavelItem {
	for _, list := range lists {
		if len(list) > 0 {
			return list
		}
	}
	return nil
}

func toResponsaveis(items []responsavelItem) []Responsavel {
	if len(items) == 0 {
		return nil
	}
	out := make([]Responsavel, 0, len(items))
	for _, item := range items {
		mapped := item.toResponsavel()
		if mapped.ID <= 0 {
			continue
		}
		out = append(out, mapped)
	}
	return out
}

// responsavelAccentReplacer remove diacríticos comuns do português para permitir
// comparação de nomes sem depender de normalização Unicode externa.
var responsavelAccentReplacer = strings.NewReplacer(
	"á", "a", "à", "a", "â", "a", "ã", "a", "ä", "a",
	"é", "e", "è", "e", "ê", "e", "ë", "e",
	"í", "i", "ì", "i", "î", "i", "ï", "i",
	"ó", "o", "ò", "o", "ô", "o", "õ", "o", "ö", "o",
	"ú", "u", "ù", "u", "û", "u", "ü", "u",
	"ç", "c", "ñ", "n",
)

// normalizeResponsavelKey aplica lowercase + trim + remoção de acentos + colapso de espaços.
func normalizeResponsavelKey(value string) string {
	lowered := strings.ToLower(strings.TrimSpace(value))
	folded := responsavelAccentReplacer.Replace(lowered)
	return strings.Join(strings.Fields(folded), " ")
}

// responsavelAliases é o mapa manual de aliases de atendentes: a chave é a variação
// normalizada (ver normalizeResponsavelKey) observada no Chatwoot e o valor é o nome/usuário
// canônico do Kanban (GET /api/responsaveis). Edite este mapa sempre que um novo caso real
// for identificado no log [AVISO RESPONSAVEL].
var responsavelAliases = map[string]string{
	"vinicius- desenvolvimento":  "vinicius (desenvolvimento)",
	"vinicius - desenvolvimento": "vinicius (desenvolvimento)",
	"lucas ciacci":               "lucas ciaci",
	"Welinton":                   "Tone",
}

// applyResponsavelAlias converte variações conhecidas de nome/usuário do Chatwoot para o
// nome/usuário canônico do Kanban. Sem alias registrado devolve o nome original intacto.
func applyResponsavelAlias(agentName string) string {
	if canonical, ok := responsavelAliases[normalizeResponsavelKey(agentName)]; ok {
		return canonical
	}
	return agentName
}

// responsavelPlaceholderKeys são chaves normalizadas que representam ausência de
// atendente humano (conversas sem atendente ou com o rótulo padrão de departamento).
// Elas nunca devem ser tratadas como nome de pessoa no mapeamento de responsável.
var responsavelPlaceholderKeys = map[string]struct{}{
	"":                 {},
	"sem departamento": {},
	"sem atendente":    {},
	"sem atendimento":  {},
	"nao aplicavel":    {},
	"nao se aplica":    {},
	"n/a":              {},
	"none":             {},
	"null":             {},
	"-":                {},
	"--":               {},
}

// isPlaceholderResponsavelKey indica que a chave já normalizada representa ausência de
// atendente humano.
func isPlaceholderResponsavelKey(key string) bool {
	_, ok := responsavelPlaceholderKeys[key]
	return ok
}

// isPlaceholderResponsavelName indica ausência de atendente humano no nome vindo do
// Chatwoot/SLA (vazio, só espaços ou rótulos como "Sem departamento").
func isPlaceholderResponsavelName(agentName string) bool {
	return isPlaceholderResponsavelKey(normalizeResponsavelKey(applyResponsavelAlias(agentName)))
}

// ResolveResponsavelID mapeia o nome do atendente (vindo do Chatwoot) para o ID numérico
// do responsável no Kanban, seguindo a ordem estrita:
//  1. match exato normalizado contra Nome;
//  2. match exato normalizado contra Usuario;
//  3. se o nome tiver um único token, candidato único por primeiro nome ou Usuario;
//     havendo mais de um candidato, não adivinha (loga ambiguidade);
//  4. sem resolução segura, retorna nil (fallback fica a cargo do chamador).
//
// Antes dos matches, o alias manual de responsavelAliases é aplicado para que variações
// conhecidas do nome/usuário do Chatwoot apontem para o canônico do Kanban.
func ResolveResponsavelID(agentName string, responsaveis []Responsavel) *int {
	key := normalizeResponsavelKey(applyResponsavelAlias(agentName))
	if isPlaceholderResponsavelKey(key) {
		log.Printf("[AVISO RESPONSAVEL] Nome do atendente vazio ou sem atendente (%q); atendenteResponsavel não definido.", strings.TrimSpace(agentName))
		return nil
	}

	// 1. Match exato contra o nome completo.
	for _, r := range responsaveis {
		if normalizeResponsavelKey(r.Nome) == key {
			return intPtr(r.ID)
		}
	}
	// 2. Match exato contra o usuário.
	for _, r := range responsaveis {
		if normalizeResponsavelKey(r.Usuario) == key {
			return intPtr(r.ID)
		}
	}
	// 3. Nome de um único token: candidato único por primeiro nome ou usuário.
	if tokens := strings.Fields(key); len(tokens) == 1 {
		candidates := make(map[int]struct{})
		for _, r := range responsaveis {
			if r.ID <= 0 {
				continue
			}
			nomeKey := normalizeResponsavelKey(r.Nome)
			usuarioKey := normalizeResponsavelKey(r.Usuario)
			firstToken := ""
			if fields := strings.Fields(nomeKey); len(fields) > 0 {
				firstToken = fields[0]
			}
			if firstToken == key || usuarioKey == key {
				candidates[r.ID] = struct{}{}
			}
		}
		switch len(candidates) {
		case 1:
			for id := range candidates {
				return intPtr(id)
			}
		case 0:
			// segue para o fallback com log explícito
		default:
			log.Printf("[AVISO RESPONSAVEL] Ambiguidade ao resolver %q: %d candidatos por primeiro nome/usuario; atendenteResponsavel não definido.", agentName, len(candidates))
			return nil
		}
	}

	log.Printf("[AVISO RESPONSAVEL] Não foi possível resolver o atendente %q com segurança; atendenteResponsavel não definido.", agentName)
	return nil
}

// ResolveResponsavelIDWithFallback tenta ResolveResponsavelID e, sem resolução segura,
// aplica o fallback configurado (quando positivo).
//
// Quando o nome está vazio/placeholder (ex.: conversa sem atendente ou apenas com o
// departamento padrão "Sem departamento"), o fallback configurado é aplicado diretamente
// com auditoria explícita em [AVISO RESPONSAVEL], evitando atendenteResponsavel=null
// quando existe default_responsavel_id. Sem fallback configurado, mantém null e registra
// o motivo. O aviso dos demais casos continua sendo registrado em ResolveResponsavelID.
func ResolveResponsavelIDWithFallback(agentName string, responsaveis []Responsavel, fallback int) *int {
	trimmed := strings.TrimSpace(agentName)
	if isPlaceholderResponsavelName(agentName) {
		if fallback > 0 {
			log.Printf("[AVISO RESPONSAVEL] Atendente vazio ou sem atendente (%q): aplicando default_responsavel_id=%d.", trimmed, fallback)
			return intPtr(fallback)
		}
		log.Printf("[AVISO RESPONSAVEL] Atendente vazio ou sem atendente (%q) e default_responsavel_id não configurado; atendenteResponsavel ficará null.", trimmed)
		return nil
	}
	if id := ResolveResponsavelID(agentName, responsaveis); id != nil {
		return id
	}
	if fallback > 0 {
		log.Printf("[AVISO RESPONSAVEL] Aplicando fallback configurado (%d) para o atendente %q.", fallback, trimmed)
		return intPtr(fallback)
	}
	return nil
}

// ResponsavelMatchTier classifica a confiança do mapeamento agente -> responsável Kanban.
type ResponsavelMatchTier string

const (
	// ResponsavelMatchExact é match exato normalizado (nome, usuário ou e-mail).
	ResponsavelMatchExact ResponsavelMatchTier = "exact"
	// ResponsavelMatchApprox é aproximação alta e não ambígua (variação de grafia).
	ResponsavelMatchApprox ResponsavelMatchTier = "approx"
	// ResponsavelMatchAmbiguous indica mais de um candidato possível; não adivinha.
	ResponsavelMatchAmbiguous ResponsavelMatchTier = "ambiguous"
	// ResponsavelMatchNone indica ausência de candidato.
	ResponsavelMatchNone ResponsavelMatchTier = "none"
)

// ResponsavelMatch é o resultado detalhado da resolução de atendente.
type ResponsavelMatch struct {
	ID   *int
	Tier ResponsavelMatchTier
}

// Matching aproximado: só aceita grafias com a mesma quantidade de tokens, tokens
// longos o bastante e similaridade média acima do limiar, com folga sobre o segundo
// candidato. Qualquer ambiguidade ou dúvida devolve ResponsavelMatchNone/Ambiguous.
const (
	approxTokenMinLen   = 3
	approxTokenMinSim   = 0.80
	approxAverageMinSim = 0.88
	approxBestMargin    = 0.05
)

// MatchResponsavel resolve o atendente seguindo os tiers:
//  1. match exato normalizado (nome, usuário, e-mail/login);
//  2. aproximação de alta confiança e sem ambiguidade;
//  3. ambiguidade/sem candidato -> Tier Ambiguous/None (chamador decide o fallback).
func MatchResponsavel(agentName string, responsaveis []Responsavel) ResponsavelMatch {
	key := ResponsavelCacheKey(agentName)
	if isPlaceholderResponsavelKey(key) {
		return ResponsavelMatch{Tier: ResponsavelMatchNone}
	}
	if id := ResolveResponsavelID(agentName, responsaveis); id != nil {
		return ResponsavelMatch{ID: id, Tier: ResponsavelMatchExact}
	}
	if len(strings.Fields(key)) == 1 && countFirstTokenCandidates(key, responsaveis) > 1 {
		return ResponsavelMatch{Tier: ResponsavelMatchAmbiguous}
	}
	return approximateResponsavelMatch(key, responsaveis)
}

// countFirstTokenCandidates conta responsáveis cujo primeiro nome ou usuário coincide
// com um nome de token único (para distinguir ambiguidade real de ausência).
func countFirstTokenCandidates(key string, responsaveis []Responsavel) int {
	candidates := make(map[int]struct{})
	for _, r := range responsaveis {
		if r.ID <= 0 {
			continue
		}
		firstToken := ""
		if fields := strings.Fields(normalizeResponsavelKey(r.Nome)); len(fields) > 0 {
			firstToken = fields[0]
		}
		if firstToken == key || normalizeResponsavelKey(r.Usuario) == key {
			candidates[r.ID] = struct{}{}
		}
	}
	return len(candidates)
}

// approximateResponsavelMatch procura grafias equivalentes com mesmo número de tokens.
func approximateResponsavelMatch(key string, responsaveis []Responsavel) ResponsavelMatch {
	keyTokens := strings.Fields(key)
	if len(keyTokens) < 2 {
		return ResponsavelMatch{Tier: ResponsavelMatchNone}
	}
	for _, token := range keyTokens {
		if len(token) < approxTokenMinLen {
			return ResponsavelMatch{Tier: ResponsavelMatchNone}
		}
	}

	type scored struct {
		id    int
		score float64
	}
	scores := make([]scored, 0)
	for _, r := range responsaveis {
		if r.ID <= 0 {
			continue
		}
		best := 0.0
		for _, candidate := range []string{r.Nome, r.Usuario} {
			if score, ok := tokenListSimilarity(keyTokens, strings.Fields(normalizeResponsavelKey(candidate))); ok && score > best {
				best = score
			}
		}
		if best > 0 {
			scores = append(scores, scored{id: r.ID, score: best})
		}
	}

	bestIdx := -1
	for i, item := range scores {
		if item.score < approxAverageMinSim {
			continue
		}
		if bestIdx < 0 || item.score > scores[bestIdx].score {
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return ResponsavelMatch{Tier: ResponsavelMatchNone}
	}
	best := scores[bestIdx]
	for i, item := range scores {
		if i == bestIdx {
			continue
		}
		if item.score >= best.score-approxBestMargin {
			log.Printf("[AVISO RESPONSAVEL] Ambiguidade aproximada para %q: candidatos %d (%.2f) e %d (%.2f); atendenteResponsavel não definido.",
				key, best.id, best.score, item.id, item.score)
			return ResponsavelMatch{Tier: ResponsavelMatchAmbiguous}
		}
	}
	id := best.id
	return ResponsavelMatch{ID: &id, Tier: ResponsavelMatchApprox}
}

// tokenListSimilarity compara duas listas de tokens com o mesmo tamanho, casando cada
// token por melhor similaridade (Levenshtein). Listas de tamanhos diferentes não casam.
func tokenListSimilarity(a, b []string) (float64, bool) {
	if len(a) == 0 || len(a) != len(b) {
		return 0, false
	}
	total := 0.0
	for _, tokenA := range a {
		best := 0.0
		for _, tokenB := range b {
			if sim := tokenSimilarity(tokenA, tokenB); sim > best {
				best = sim
			}
		}
		if best < approxTokenMinSim {
			return 0, false
		}
		total += best
	}
	return total / float64(len(a)), true
}

// tokenSimilarity devolve 1 - distância/len para dois tokens normalizados.
func tokenSimilarity(a, b string) float64 {
	if a == b {
		return 1
	}
	ra, rb := []rune(a), []rune(b)
	maxLen := len(ra)
	if len(rb) > maxLen {
		maxLen = len(rb)
	}
	if maxLen == 0 {
		return 0
	}
	distance := levenshteinDistance(ra, rb)
	return 1 - float64(distance)/float64(maxLen)
}

// levenshteinDistance calcula a distância de edição entre duas sequências de runas.
func levenshteinDistance(a, b []rune) int {
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			curr[j] = minInt(prev[j]+1, curr[j-1]+1, prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}

func minInt(values ...int) int {
	best := values[0]
	for _, v := range values[1:] {
		if v < best {
			best = v
		}
	}
	return best
}

// ResponsavelCacheKey devolve a chave normalizada (com alias aplicado) usada no cache
// persistente de atendenteResponsavel.
func ResponsavelCacheKey(agentName string) string {
	return normalizeResponsavelKey(applyResponsavelAlias(agentName))
}

// ResponsavelExists informa se o ID ainda existe no catálogo atual de responsáveis.
func ResponsavelExists(id int, responsaveis []Responsavel) bool {
	if id <= 0 {
		return false
	}
	for _, r := range responsaveis {
		if r.ID == id {
			return true
		}
	}
	return false
}

// extractResponsavelIDFromRaw extrai o id numérico de atendenteResponsavel a partir do
// campo retornado pelo GET /api/atendimentos/{id}, que pode vir como número, objeto
// {"id": N}, string numérica ou null.
func extractResponsavelIDFromRaw(raw json.RawMessage) int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0
	}
	if trimmed[0] == '{' {
		var obj struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal(trimmed, &obj); err == nil {
			return obj.ID
		}
		return 0
	}
	var number int
	if err := json.Unmarshal(trimmed, &number); err == nil {
		return number
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err == nil {
		if parsed, convErr := strconv.Atoi(strings.TrimSpace(text)); convErr == nil {
			return parsed
		}
	}
	return 0
}

func intPtr(value int) *int {
	return &value
}
