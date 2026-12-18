package llm

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"autochamados/internal/chatwoot"
	"autochamados/internal/config"
)

const (
	maxTranscriptChars     = 14000
	maxMessageContentChars = 700

	stampLayout         = "2006-01-02 15:04"
	messageTypeIncoming = 0
	messageTypeOutgoing = 1
	messageTypeSystem   = 2
)

var (
	cnpjCandidatePattern = regexp.MustCompile(`\d{2}[.\s]?\d{3}[.\s]?\d{3}[\/\s]?\d{4}[-\s]?\d{2}`)
	nonDigitPattern      = regexp.MustCompile(`\D`)
	spacePattern         = regexp.MustCompile(`\s+`)
)

// SanitizedConversation é o resultado do saneamento determinístico da conversa.
type SanitizedConversation struct {
	CNPJ          string
	FormattedCNPJ string
	// CNPJSource indica de onde o CNPJ veio (conversa atual ou histórico do contato).
	CNPJSource string
	// ContactID é o contact_id do Chatwoot usado na busca de histórico.
	ContactID     int
	CompactPrompt string
	ContentHash   string
}

const (
	// CNPJSourceNone indica que nenhum CNPJ válido foi encontrado (nem no histórico do contato).
	CNPJSourceNone = ""
	// CNPJSourceCurrent indica CNPJ encontrado na conversa atual ou nos atributos do remetente.
	CNPJSourceCurrent = "conversa_atual"
	// CNPJSourceHistory indica CNPJ recuperado do histórico do contato (fallback).
	CNPJSourceHistory = "historico_contato"
	// CNPJSourcePersistentCache indica CNPJ recuperado do cache persistente (BadgerDB)
	// previamente validado para o mesmo contact_id.
	CNPJSourcePersistentCache = "cache_persistente"

	// historyConversationDefault delega ao cliente do Chatwoot o limite padrão de conversas históricas.
	historyConversationDefault = 0
)

// CNPJResolution consolida a resolução do CNPJ de uma conversa, incluindo o histórico
// consultado no fallback e os avisos de indisponibilidade parciais das consultas.
type CNPJResolution struct {
	CNPJ          string
	FormattedCNPJ string
	Source        string
	ContactID     int
	History       *chatwoot.ContactHistory
	Warnings      []string
}

// Found informa se um CNPJ válido foi resolvido.
func (r CNPJResolution) Found() bool {
	return strings.TrimSpace(r.CNPJ) != ""
}

// ShouldDiscard informa se o chamado deve ser descartado por falta de CNPJ.
// Só faz sentido depois de esgotar a conversa atual E o histórico do contato
// (ver ResolveCNPJWithFallback), conforme a regra estrita de descarte.
func (r CNPJResolution) ShouldDiscard() bool {
	return !r.Found()
}

// HistoryLookup resolve o histórico de um contato (atributos cadastrais, conversas anteriores
// e mensagens) devolvendo também o primeiro valor aceito por extract.
//
// A assinatura corresponde a chatwoot.Client.FindInContactHistory, permitindo que o chamador
// injete o cliente do Chatwoot (ou um leitor do BadgerDB) sem criar dependência circular.
type HistoryLookup func(contactID, excludeConversationID, maxConversations int, extract func(string) (string, bool)) (*chatwoot.ContactHistory, string, error)

// ExtractCNPJInText devolve o primeiro CNPJ válido (14 dígitos) presente no texto.
func ExtractCNPJInText(text string) (string, bool) {
	for _, candidate := range cnpjCandidatePattern.FindAllString(text, -1) {
		clean := stripNonDigits(candidate)
		if ValidateCNPJ(clean) {
			return clean, true
		}
	}
	return "", false
}

// ExtractCNPJInTexts varre os textos na ordem informada e devolve o primeiro CNPJ válido.
func ExtractCNPJInTexts(texts []string) (string, bool) {
	for _, text := range texts {
		if clean, ok := ExtractCNPJInText(text); ok {
			return clean, true
		}
	}
	return "", false
}

// ExtractAndValidateCNPJ varre as mensagens e os atributos do contato em busca de um CNPJ válido.
func ExtractAndValidateCNPJ(conv chatwoot.Conversation, messages []chatwoot.Message) (string, bool) {
	for _, msg := range messages {
		if msg.MessageType == messageTypeSystem {
			continue
		}
		if clean, ok := ExtractCNPJInText(msg.Content); ok {
			return clean, true
		}
	}

	if desc := conv.Meta.Sender.AdditionalAttributes.Description; desc != "" {
		if clean, ok := ExtractCNPJInText(desc); ok {
			return clean, true
		}
	}

	return "", false
}

// ResolveCNPJ resolve o CNPJ priorizando a conversa atual e, quando ela não informa o
// documento, cai para o histórico do contato já carregado (atributos cadastrais e mensagens
// de conversas anteriores, das mais recentes para as mais antigas).
func ResolveCNPJ(conv chatwoot.Conversation, messages []chatwoot.Message, history *chatwoot.ContactHistory) CNPJResolution {
	res := CNPJResolution{
		Source:    CNPJSourceNone,
		ContactID: chatwoot.ContactIDOf(conv),
		History:   history,
	}

	if clean, ok := ExtractAndValidateCNPJ(conv, messages); ok {
		res.CNPJ = clean
		res.FormattedCNPJ = FormatCNPJ(clean)
		res.Source = CNPJSourceCurrent
		return res
	}

	if history != nil {
		res.Warnings = append(res.Warnings, history.Warnings...)
	}

	if clean, ok := ExtractCNPJInTexts(historyTextSources(history)); ok {
		res.CNPJ = clean
		res.FormattedCNPJ = FormatCNPJ(clean)
		res.Source = CNPJSourceHistory
		return res
	}

	return res
}

// ResolveCNPJWithFallback resolve o CNPJ e, quando a conversa atual não o traz, varre o
// histórico do contato através do lookup informado (Chatwoot ou BadgerDB).
//
// O descarte do chamado por falta de CNPJ só é legítimo quando o resultado continua vazio
// depois de esgotado o histórico do contato (ShouldDiscard).
func ResolveCNPJWithFallback(conv chatwoot.Conversation, messages []chatwoot.Message, lookup HistoryLookup) CNPJResolution {
	res := ResolveCNPJ(conv, messages, nil)
	if res.Found() || lookup == nil || res.ContactID <= 0 {
		return res
	}

	history, found, err := lookup(res.ContactID, conv.ID, historyConversationDefault, ExtractCNPJInText)
	res.History = history
	if err != nil {
		res.Warnings = append(res.Warnings,
			fmt.Sprintf("histórico do contato %d indisponível: %v", res.ContactID, err))
	}
	if history != nil {
		res.Warnings = append(res.Warnings, history.Warnings...)
	}

	clean := stripNonDigits(strings.TrimSpace(found))
	if _, ok := ExtractCNPJInText(found); !ok || !ValidateCNPJ(clean) {
		clean, _ = ExtractCNPJInTexts(historyTextSources(history))
	}

	if ValidateCNPJ(clean) {
		res.CNPJ = clean
		res.FormattedCNPJ = FormatCNPJ(clean)
		res.Source = CNPJSourceHistory
	}

	return res
}

// historyTextSources devolve os textos do histórico sem exigir histórico carregado.
func historyTextSources(history *chatwoot.ContactHistory) []string {
	if history == nil {
		return nil
	}
	return history.TextSources()
}

// ValidateCNPJ confere os dois dígitos verificadores do CNPJ já sem máscara.
func ValidateCNPJ(cleanCNPJ string) bool {
	if len(cleanCNPJ) != 14 {
		return false
	}

	repeated := true
	for i := 1; i < len(cleanCNPJ); i++ {
		if cleanCNPJ[i] != cleanCNPJ[0] {
			repeated = false
			break
		}
	}
	if repeated {
		return false
	}

	digits := make([]int, 14)
	for i := 0; i < 14; i++ {
		digit := cleanCNPJ[i]
		if digit < '0' || digit > '9' {
			return false
		}
		digits[i] = int(digit - '0')
	}

	return checkDigit(digits[:12]) == digits[12] && checkDigit(digits[:13]) == digits[13]
}

func checkDigit(base []int) int {
	weights := []int{6, 5, 4, 3, 2, 9, 8, 7, 6, 5, 4, 3, 2}
	offset := len(weights) - len(base)

	sum := 0
	for i, value := range base {
		sum += value * weights[offset+i]
	}

	remainder := sum % 11
	if remainder < 2 {
		return 0
	}
	return 11 - remainder
}

// FormatCNPJ aplica a máscara 00.000.000/0000-00 exigida pelo cadastro do ERP.
func FormatCNPJ(cleanCNPJ string) string {
	if len(cleanCNPJ) != 14 {
		return cleanCNPJ
	}

	return fmt.Sprintf("%s.%s.%s/%s-%s",
		cleanCNPJ[0:2], cleanCNPJ[2:5], cleanCNPJ[5:8], cleanCNPJ[8:12], cleanCNPJ[12:14])
}

// BuildCompactTranscript monta a transcrição compactada e o hash SHA-256 apenas do diálogo
// (sem incluir o status da conversa, garantindo 0 tokens quando apenas o status muda).
func BuildCompactTranscript(conv chatwoot.Conversation, messages []chatwoot.Message) SanitizedConversation {
	return BuildCompactTranscriptWithHistory(conv, messages, nil)
}

// BuildCompactTranscriptWithHistory monta a transcrição usando também um histórico já carregado
// do contato como fallback determinístico de CNPJ.
func BuildCompactTranscriptWithHistory(conv chatwoot.Conversation, messages []chatwoot.Message, history *chatwoot.ContactHistory) SanitizedConversation {
	return buildSanitizedConversation(conv, messages, ResolveCNPJ(conv, messages, history))
}

// BuildCompactTranscriptWithFallback resolve o CNPJ com fallback histórico (via lookup do
// Chatwoot ou BadgerDB) antes de montar a transcrição compactada.
//
// O chamado só deve ser descartado por falta de CNPJ quando resolution.ShouldDiscard() for
// verdadeiro, ou seja, depois de esgotado o histórico do contato.
func BuildCompactTranscriptWithFallback(conv chatwoot.Conversation, messages []chatwoot.Message, lookup HistoryLookup) (SanitizedConversation, CNPJResolution) {
	resolution := ResolveCNPJWithFallback(conv, messages, lookup)
	return buildSanitizedConversation(conv, messages, resolution), resolution
}

// BuildSanitizedConversationWithCNPJ reconstrói a transcrição compactada usando um CNPJ
// já resolvido fora da conversa (ex.: cache persistente por contact_id). O CNPJ é
// revalidado; se inválido, a transcrição é montada sem CNPJ.
func BuildSanitizedConversationWithCNPJ(conv chatwoot.Conversation, messages []chatwoot.Message, cleanCNPJ, source string) SanitizedConversation {
	resolution := CNPJResolution{
		Source:    CNPJSourceNone,
		ContactID: chatwoot.ContactIDOf(conv),
	}
	clean := stripNonDigits(strings.TrimSpace(cleanCNPJ))
	if ValidateCNPJ(clean) {
		resolution.CNPJ = clean
		resolution.FormattedCNPJ = FormatCNPJ(clean)
		resolution.Source = source
		if strings.TrimSpace(resolution.Source) == "" {
			resolution.Source = CNPJSourcePersistentCache
		}
	}
	return buildSanitizedConversation(conv, messages, resolution)
}

// buildSanitizedConversation materializa a transcrição compactada a partir da resolução de CNPJ.
func buildSanitizedConversation(conv chatwoot.Conversation, messages []chatwoot.Message, resolution CNPJResolution) SanitizedConversation {
	sanitized := SanitizedConversation{
		CNPJ:          resolution.CNPJ,
		FormattedCNPJ: resolution.FormattedCNPJ,
		CNPJSource:    resolution.Source,
		ContactID:     resolution.ContactID,
	}

	dialogue := buildDialogueLines(messages)
	sanitized.ContentHash = hashTranscript(dialogue)
	sanitized.CompactPrompt = buildPrompt(conv, dialogue, sanitized.FormattedCNPJ)

	return sanitized
}

func buildDialogueLines(messages []chatwoot.Message) string {
	lines := make([]string, 0, len(messages))
	for _, msg := range messages {
		if line, ok := formatMessage(msg); ok {
			lines = append(lines, line)
		}
	}
	return truncateLines(lines, maxTranscriptChars)
}

func buildPrompt(conv chatwoot.Conversation, dialogue, formattedCNPJ string) string {
	header := fmt.Sprintf("Conversa #%d | Status: %s", conv.ID, strings.TrimSpace(conv.Status))
	if formattedCNPJ != "" {
		header += " | CNPJ: " + formattedCNPJ
	}
	if team := strings.TrimSpace(conv.Meta.Team.Name); team != "" {
		header += " | Departamento inicial: " + team
	}
	if agent := strings.TrimSpace(conv.Meta.Assignee.Name); agent != "" {
		header += " | Atendente inicial: " + agent
	}

	return header + "\nHistorico:\n" + dialogue
}

func formatMessage(msg chatwoot.Message) (string, bool) {
	content := collapseSpaces(msg.Content)
	if content == "" {
		return "", false
	}

	stamp := "sem-data"
	if msg.CreatedAt > 0 {
		stamp = time.Unix(msg.CreatedAt, 0).In(config.BrLocation).Format(stampLayout)
	}

	runes := []rune(content)
	if len(runes) > maxMessageContentChars {
		content = string(runes[:maxMessageContentChars]) + "..."
	}

	return fmt.Sprintf("[%s] %s: %s", stamp, speakerLabel(msg), content), true
}

func speakerLabel(msg chatwoot.Message) string {
	name := strings.TrimSpace(msg.Sender.Name)

	switch msg.MessageType {
	case messageTypeIncoming:
		if name == "" {
			return "Cliente"
		}
		return "Cliente (" + name + ")"
	case messageTypeOutgoing:
		if name == "" {
			return "Atendente"
		}
		return "Atendente (" + name + ")"
	case messageTypeSystem:
		return "Sistema"
	default:
		return "Sistema"
	}
}

func truncateLines(lines []string, maxChars int) string {
	joined := strings.Join(lines, "\n")
	if len(joined) <= maxChars {
		return joined
	}

	budget := maxChars / 2

	head := make([]string, 0, len(lines))
	used := 0
	index := 0
	for ; index < len(lines); index++ {
		if used+len(lines[index])+1 > budget {
			break
		}
		head = append(head, lines[index])
		used += len(lines[index]) + 1
	}

	tail := make([]string, 0, len(lines))
	used = 0
	for i := len(lines) - 1; i >= index; i-- {
		if used+len(lines[i])+1 > budget {
			break
		}
		tail = append([]string{lines[i]}, tail...)
		used += len(lines[i]) + 1
	}

	if omitted := len(lines) - len(head) - len(tail); omitted > 0 {
		head = append(head, fmt.Sprintf("... (%d mensagens omitidas) ...", omitted))
	}

	return strings.Join(append(head, tail...), "\n")
}

func hashTranscript(dialogue string) string {
	sum := sha256.Sum256([]byte(dialogue))
	return hex.EncodeToString(sum[:])
}

func stripNonDigits(value string) string {
	return nonDigitPattern.ReplaceAllString(value, "")
}

func collapseSpaces(value string) string {
	return strings.TrimSpace(spacePattern.ReplaceAllString(strings.TrimSpace(value), " "))
}

// ---------------------------------------------------------------------------
// Higienização determinística de dados sensíveis e de demanda não técnica
// ---------------------------------------------------------------------------

const (
	// inactivityNote é a frase padronizada de encerramento por inatividade exigida pelo ERP.
	inactivityNote = "Cliente inativo por mais de 30 minutos, conversa encerrada."
	// semDemandaTecnicaDescricao evita descrição vazia em atendimentos sem demanda técnica.
	semDemandaTecnicaDescricao = "Atendimento sem demanda técnica identificável na transcrição."
)

var (
	accentFolding = map[rune]rune{
		'á': 'a', 'à': 'a', 'â': 'a', 'ã': 'a', 'ä': 'a',
		'é': 'e', 'è': 'e', 'ê': 'e', 'ë': 'e',
		'í': 'i', 'ì': 'i', 'î': 'i', 'ï': 'i',
		'ó': 'o', 'ò': 'o', 'ô': 'o', 'õ': 'o', 'ö': 'o',
		'ú': 'u', 'ù': 'u', 'û': 'u', 'ü': 'u',
		'ç': 'c', 'ñ': 'n', 'ý': 'y',
	}

	cnpjLookupPattern = regexp.MustCompile(`\d{2}\.?\d{3}\.?\d{3}\/?\d{4}-?\d{2}`)
	phoneLabelPattern = regexp.MustCompile(`(?i)\b(telefone|tel|fone|celular|whatsapp|whats|contato)\b\s*[:=\-]?\s*(?:\+?55[\s\-.]*)?\(?\d{2}\)?[\s\-.]?9?\d{4}[\s\-.]?\d{4}\b`)
	phonePattern      = regexp.MustCompile(`(?:\+?55[\s\-.]*)?\(?\d{2}\)?[\s\-.]?9?\d{4}[\s\-.]?\d{4}\b`)

	remoteCredentialPattern   = regexp.MustCompile(`(?i)\b(senha|password|passwd|pin|token)\b\s*(?:do\s+|da\s+|de\s+)?(?:anydesk|teamviewer|rustdesk|ultraviewer|supremo|acesso\s+remoto)?\s*[:=\-]\s*\S{3,}`)
	remoteToolPasswordPattern = regexp.MustCompile(`(?i)\b(?:senha|password|pin)\b\s*(?:do\s+|da\s+|de\s+)?(anydesk|teamviewer|rustdesk|ultraviewer|supremo)\b\s*(?:e|eh|=|:)?\s*[A-Za-z0-9@#$%!*._\-]{4,}`)
	remoteAccessCodePattern   = regexp.MustCompile(`(?i)\b(?:c[oó]digo\s+de\s+acesso|id\s+do\s+anydesk|id\s+do\s+teamviewer|id\s+de\s+acesso)\b\s*[:=\-]?\s*[A-Za-z0-9@#$%!*._\-]{4,}`)
	remoteToolIDPattern       = regexp.MustCompile(`(?i)\b(anydesk|teamviewer|rustdesk|ultraviewer|supremo|logmein|dwservice)\b([^.\n;]{0,40}?)(\b\d[\d\s]{4,}\b)`)
	// remotePasswordLoosePattern cobre senhas informadas sem rótulo explícito de ferramenta
	// (ex.: "senha 1234", "senha é Abc@123", "PIN 4321").
	remotePasswordLoosePattern = regexp.MustCompile(`(?i)\b(?:senha|password|passwd|pin)\b\s*(?:é|e|eh)?\s*[:=\-]?\s*([A-Za-z0-9@#$%!*._\-]{4,})`)

	transcriptLinePattern = regexp.MustCompile(`^\[[^\]]*\]\s*([^:]{1,80}):\s*(.*)$`)
	closurePattern        = regexp.MustCompile(`(?:(conversa|atendimento|chamado|ticket|protocolo)\s+(foi\s+|fora\s+)?(encerrad|finalizad|fechad|resolvid)|encerrad[oa]\s+por\s+inatividade|encerramento\s+(automatico|por\s+inatividade)|inatividade|inativ[oa]\s+por\s+mais\s+de|conversation\s+(was\s+)?(resolved|closed)|chat\s+closed|ticket\s+closed|pesquisa\s+de\s+satisfa|avalie\s+(o\s+)?(nosso\s+)?atendimento|nota\s+de\s+0\s+a\s+10|encerrando\s+o\s+atendimento|vou\s+encerrar|sem\s+resposta)`)
	inactivityPattern     = regexp.MustCompile(`(inatividade|inativ[oa]\s+por\s+mais|sem\s+resposta|nao\s+respondeu|falta\s+de\s+resposta|encerramento\s+automatico|timeout\s+de\s+atendimento|expirad[oa]\s+por)`)

	nonLetterPattern      = regexp.MustCompile(`[^a-z]+`)
	nameDigitPattern      = regexp.MustCompile(`\d`)
	nameCodePattern       = regexp.MustCompile(`\b(cod|codigo|matricula|cnpj|cpf|protocolo)\b`)
	nameLetterPattern     = regexp.MustCompile(`[a-z]`)
	nameCompanySubstrings = []string{"ltda", "grupofarma", "farma", "grupo", "drogaria", "drogasil", "eireli", "farmaceutica"}

	technicalKeywordHints = []string{
		"sistema", "erro", "falha", "bug", "trav", "lentidao", "lento",
		"nao abre", "nao carrega", "nao funciona", "nao esta funcionando", "carregand",
		"relatorio", "curva abc", "estoque", "pdv", "caixa", "impressora", "cupom",
		"fiscal", "nfe", "nf-e", "dfe", "danfe", "sped", "sintegra", "tribut", "imposto",
		"balanca", "etiqueta", "leitor", "codigo de barras", "integracao", "sincroniza",
		"login", "senha", "usuario", "permissao", "atualiza", "backup", "servidor",
		"banco de dados", "sql", "api", "xml", "planilha", "exporta", "importa",
		"cadastr", "comportamento", "pedido de compra", "cotacao", "campo", "botao",
		"tela", "aplicativo", "app", "inventario", "movimenta",
	}

	financialKeywordHints = []string{
		"boleto", "pagamento", "pagar", "nota fiscal", "fatura", "cobranca",
		"mensalidade", "contrato", "financeiro", "deposito", "pix", "comprovante",
		"reembolso", "orcamento", "credenciamento", "renovacao", "segunda via",
		"vencimento", "desconto", "valor", "preco", "produto", "plano", "assinatura",
		"documentacao", "documentos",
	}

	companyNameTokens = map[string]struct{}{
		"ltda": {}, "me": {}, "epp": {}, "eireli": {}, "sa": {}, "adm": {},
		"farma": {}, "farmacia": {}, "grupo": {}, "grupo farma": {}, "drogaria": {},
		"drogarias": {}, "droga": {}, "drogas": {}, "drogasil": {}, "rede": {},
		"redes": {}, "filial": {}, "matriz": {}, "empresa": {}, "comercio": {},
		"comercial": {}, "distribuidora": {}, "farmaceutica": {}, "holding": {},
	}

	nameNoiseTokens = map[string]struct{}{
		"bom": {}, "boa": {}, "dia": {}, "tarde": {}, "noite": {}, "oi": {},
		"ola": {}, "alo": {}, "atendimento": {}, "atendente": {}, "cliente": {},
		"suporte": {}, "loja": {}, "senhor": {}, "senhora": {}, "sr": {}, "sra": {},
		"dr": {}, "dra": {},
	}

	noiseTokens = map[string]struct{}{
		"bom": {}, "boa": {}, "dia": {}, "tarde": {}, "noite": {}, "oi": {}, "ola": {},
		"alo": {}, "tudo": {}, "bem": {}, "sim": {}, "nao": {}, "ok": {}, "okay": {},
		"blz": {}, "beleza": {}, "certo": {}, "ciente": {}, "obrigado": {}, "obrigada": {},
		"grato": {}, "grata": {}, "agradeco": {}, "por": {}, "favor": {}, "segue": {},
		"envio": {}, "enviado": {}, "mandei": {}, "aqui": {}, "aguardo": {},
		"aguardando": {}, "retorno": {}, "teste": {}, "testando": {}, "mensagem": {},
		"recebido": {}, "recebi": {}, "pode": {}, "poderia": {}, "consegue": {},
		"queria": {}, "quero": {}, "gostaria": {}, "preciso": {}, "saber": {},
		"sobre": {}, "ajuda": {}, "informacao": {}, "informacoes": {}, "duvida": {},
		"pergunta": {}, "resposta": {}, "atendimento": {}, "atendente": {},
		"cliente": {}, "loja": {}, "farmacia": {}, "drogaria": {}, "setor": {},
		"financeiro": {}, "administrativo": {}, "departamento": {}, "pessoa": {},
		"falar": {}, "falo": {}, "fala": {}, "sou": {}, "meu": {}, "minha": {},
		"nome": {}, "equipe": {}, "numero": {}, "telefone": {}, "celular": {},
		"whatsapp": {}, "contato": {}, "cnpj": {}, "cpf": {}, "cod": {}, "codigo": {},
		"otimo": {}, "perfeito": {}, "entendi": {}, "entendido": {},
	}
)

// foldText normaliza o texto para comparação (minúsculas e sem acentos).
func foldText(value string) string {
	return strings.Map(func(r rune) rune {
		if folded, ok := accentFolding[r]; ok {
			return folded
		}
		return r
	}, strings.ToLower(value))
}

// DemandSignals resume os sinais objetivos extraídos da transcrição compactada,
// permitindo bloquear classificações técnicas inventadas pela LLM.
type DemandSignals struct {
	TechnicalMention    bool
	FinancialAdmin      bool
	CustomerSubstantive bool
	CustomerMessages    int
	Closed              bool
	ClosedByInactivity  bool
}

// AnalyzeDemand classifica de forma determinística a transcrição compactada.
func AnalyzeDemand(compactPrompt string) DemandSignals {
	var sig DemandSignals
	var customerTexts, otherTexts []string

	for _, line := range strings.Split(compactPrompt, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "Conversa #") || strings.EqualFold(trimmed, "Historico:") {
			continue
		}

		match := transcriptLinePattern.FindStringSubmatch(trimmed)
		if match == nil {
			otherTexts = append(otherTexts, trimmed)
			continue
		}

		speaker := foldText(match[1])
		content := match[2]
		if strings.Contains(speaker, "cliente") {
			customerTexts = append(customerTexts, content)
			sig.CustomerMessages++
			continue
		}
		otherTexts = append(otherTexts, content)
	}

	dialogue := foldText(strings.Join(append(append([]string{}, customerTexts...), otherTexts...), "\n"))
	sig.Closed = closurePattern.MatchString(dialogue)
	sig.ClosedByInactivity = inactivityPattern.MatchString(dialogue)
	sig.TechnicalMention = containsAnyKeyword(dialogue, technicalKeywordHints)
	sig.FinancialAdmin = containsAnyKeyword(dialogue, financialKeywordHints)

	for _, text := range customerTexts {
		if isSubstantiveCustomerText(text) {
			sig.CustomerSubstantive = true
			break
		}
	}

	return sig
}

// isSubstantiveCustomerText ignora saudações, CNPJ, telefones e mensagens de triagem.
func isSubstantiveCustomerText(text string) bool {
	folded := cnpjLookupPattern.ReplaceAllString(foldText(text), " ")
	folded = phonePattern.ReplaceAllString(folded, " ")
	folded = remoteToolIDPattern.ReplaceAllString(folded, " ")

	for _, token := range nonLetterPattern.Split(folded, -1) {
		if len(token) < 3 {
			continue
		}
		if _, noise := noiseTokens[token]; noise {
			continue
		}
		return true
	}

	return false
}

func containsAnyKeyword(foldedText string, keywords []string) bool {
	for _, keyword := range keywords {
		if strings.Contains(foldedText, keyword) {
			return true
		}
	}
	return false
}

// scrubSensitiveText remove credenciais de acesso remoto e telefones pessoais da descrição.
func scrubSensitiveText(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}

	protected := make([]string, 0, 4)
	masked := cnpjLookupPattern.ReplaceAllStringFunc(text, func(found string) string {
		protected = append(protected, found)
		return fmt.Sprintf("\x00cnpj%d\x00", len(protected)-1)
	})

	masked = phoneLabelPattern.ReplaceAllString(masked, "telefone: [removido]")
	masked = remoteCredentialPattern.ReplaceAllString(masked, "[credencial removida]")
	masked = remoteToolPasswordPattern.ReplaceAllString(masked, "$1: [credencial removida]")
	masked = remoteAccessCodePattern.ReplaceAllString(masked, "[acesso remoto removido]")
	masked = remoteToolIDPattern.ReplaceAllString(masked, "$1$2[id removido] ")
	masked = maskLooseRemotePasswords(masked)
	masked = phonePattern.ReplaceAllString(masked, "[telefone removido]")

	for idx, original := range protected {
		masked = strings.ReplaceAll(masked, fmt.Sprintf("\x00cnpj%d\x00", idx), original)
	}

	return strings.TrimSpace(masked)
}

// maskLooseRemotePasswords remove senhas informadas sem rótulo explícito da ferramenta
// (ex.: "senha 1234", "senha é Abc@123"), preservando o restante da frase.
func maskLooseRemotePasswords(text string) string {
	return remotePasswordLoosePattern.ReplaceAllStringFunc(text, func(found string) string {
		loc := remotePasswordLoosePattern.FindStringSubmatchIndex(found)
		if len(loc) < 4 || loc[2] < 0 || loc[3] < 0 {
			return found
		}
		if !looksLikeSecret(found[loc[2]:loc[3]]) {
			return found
		}
		return found[:loc[2]] + "[credencial removida]"
	})
}

// looksLikeSecret diferencia valores de credencial (com dígitos, símbolos ou caixa alta)
// de palavras comuns que apenas seguem o termo "senha".
func looksLikeSecret(token string) bool {
	if len(token) < 4 {
		return false
	}

	hasDigit := false
	hasSymbol := false
	hasLower := false
	for _, r := range token {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= 'A' && r <= 'Z':
		default:
			hasSymbol = true
		}
	}

	return hasDigit || hasSymbol || !hasLower
}

// sanitizePersonName bloqueia saudações, sufixos societários e códigos no nome do cliente.
// Saudações e ruídos isolados são removidos do início/fim do nome; quando há indício de
// empresa (LTDA, ME, EPP, FARMA, GRUPOFARMA, ADM, EIRELI, redes/drogarias) ou de código
// ("COD ...", matrícula, CNPJ/CPF) o campo vira nil em vez de poluir o ERP.
func sanitizePersonName(field *string) *string {
	if field == nil {
		return nil
	}

	cleaned := collapseSpaces(*field)
	if cleaned == "" {
		return nil
	}

	folded := foldText(cleaned)
	if nameDigitPattern.MatchString(cleaned) || nameCodePattern.MatchString(folded) {
		return nil
	}

	words := strings.Fields(cleaned)
	kept := make([]string, 0, len(words))
	for _, word := range words {
		token := strings.TrimSpace(nonLetterPattern.ReplaceAllString(foldText(word), " "))

		// Qualquer token societário invalida o nome inteiro: melhor nil do que empresa.
		if _, company := companyNameTokens[token]; company {
			return nil
		}
		compactToken := strings.ReplaceAll(token, " ", "")
		for _, blocked := range nameCompanySubstrings {
			if compactToken != "" && strings.Contains(compactToken, blocked) {
				return nil
			}
		}
		if _, noise := nameNoiseTokens[token]; noise {
			continue
		}
		kept = append(kept, word)
	}

	if len(kept) == 0 || len(kept) > 6 {
		return nil
	}

	result := collapseSpaces(strings.Join(kept, " "))
	if len([]rune(result)) < 3 || len([]rune(result)) > 60 {
		return nil
	}
	if !nameLetterPattern.MatchString(foldText(result)) {
		return nil
	}

	return &result
}

// appendInactivityNote garante a frase padronizada sem duplicá-la.
func appendInactivityNote(descricao string) string {
	trimmed := strings.TrimSpace(descricao)
	if strings.Contains(foldText(trimmed), "inativo por mais de") {
		return trimmed
	}
	if trimmed == "" {
		return inactivityNote
	}
	return trimmed + " " + inactivityNote
}

// ---------------------------------------------------------------------------
// Consistência master-detail com o catálogo oficial do ERP (motivos x assuntos)
// ---------------------------------------------------------------------------

// CatalogRules é o snapshot do catálogo oficial do ERP usado na validação pós-LLM.
// Os mapas são substituídos por inteiro em SetCatalog (sempre sob catMu), portanto podem ser
// lidos com segurança após o snapshot.
type CatalogRules struct {
	ValidMotivos       map[string]string
	ValidAssuntos      map[string]map[string]string
	SubjectOrder       map[string][]string
	FallbackMotivo     string
	NaoAplicavelMotivo string
	InatividadeMotivo  string
	ValidRedes         map[string]string
}

// Loaded indica se o catálogo oficial já foi carregado.
func (r CatalogRules) Loaded() bool {
	return len(r.ValidMotivos) > 0
}

// OfficialMotivo devolve o rótulo exato do motivo no ERP.
func (r CatalogRules) OfficialMotivo(label string) (string, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(label))
	if trimmed == "" {
		return "", false
	}
	official, ok := r.ValidMotivos[trimmed]
	return official, ok
}

// OfficialAssunto devolve o rótulo exato do assunto permitido para o motivo informado.
func (r CatalogRules) OfficialAssunto(motivo, assunto string) (string, bool) {
	allowed, ok := r.ValidAssuntos[motivo]
	if !ok {
		return "", false
	}
	official, ok := allowed[strings.ToLower(strings.TrimSpace(assunto))]
	return official, ok
}

// FirstAssunto devolve o primeiro assunto oficial do motivo, preservando a ordem do catálogo.
func (r CatalogRules) FirstAssunto(motivo string) []string {
	if subs := r.SubjectOrder[motivo]; len(subs) > 0 {
		return []string{subs[0]}
	}
	return nil
}

// NonTechnicalLabel resolve o rótulo oficial de uma categoria não técnica
// ("Não Aplicável" ou "Inatividade"), com fallbacks não técnicos do catálogo.
func (r CatalogRules) NonTechnicalLabel(preferred string) string {
	switch {
	case strings.EqualFold(strings.TrimSpace(preferred), motivoInatividade):
		if r.InatividadeMotivo != "" {
			return r.InatividadeMotivo
		}
		return r.NaoAplicavelMotivo
	case strings.EqualFold(strings.TrimSpace(preferred), motivoNaoAplicavel):
		if r.NaoAplicavelMotivo != "" {
			return r.NaoAplicavelMotivo
		}
		return r.FallbackMotivo
	}
	return ""
}

// AlignAnalysisToCatalog garante que motivo, motivos, assuntos e rede existam exatamente no
// catálogo do ERP. A consistência master-detail é bidirecional:
//   - toda chave de assuntos é um motivo presente em motivos;
//   - todo motivo selecionado recebe o assunto oficial correspondente (quando o catálogo oferece).
//
// Isso evita 400/422 por divergência motivo x assunto no payload do ERP.
func AlignAnalysisToCatalog(out *AnalysisOutput, rules CatalogRules) {
	if out == nil {
		return
	}

	if out.Rede != nil {
		official, ok := rules.ValidRedes[strings.ToLower(strings.TrimSpace(*out.Rede))]
		if ok {
			out.Rede = &official
		} else {
			out.Rede = nil
		}
	}

	if !rules.Loaded() {
		out.Motivos = normalizeMotivos(out.Motivos)
		out.Motivo = resolveMotivo(out.Motivo, out.Motivos)
		// Sem catálogo não há como validar assuntos: mantém apenas chaves que espelham motivos.
		out.Assuntos = pruneOrphanAssuntos(normalizeAssuntos(out.Assuntos), out.Motivos)
		return
	}

	rawMotivos := make([]string, 0, len(out.Motivos)+1)
	if out.Motivo != "" {
		rawMotivos = append(rawMotivos, out.Motivo)
	}
	rawMotivos = append(rawMotivos, out.Motivos...)

	seen := make(map[string]bool, len(rawMotivos)+len(out.Assuntos))
	cleanMotivos := make([]string, 0, len(rawMotivos))
	addMotivo := func(official string) {
		if official == "" || seen[official] {
			return
		}
		seen[official] = true
		cleanMotivos = append(cleanMotivos, official)
	}

	for _, m := range rawMotivos {
		if official, ok := rules.OfficialMotivo(m); ok {
			addMotivo(official)
		}
	}

	// Chaves de assuntos em ordem determinística (mapas não preservam ordem de iteração).
	assuntoKeys := make([]string, 0, len(out.Assuntos))
	for rawMotivo := range out.Assuntos {
		assuntoKeys = append(assuntoKeys, rawMotivo)
	}
	sort.Strings(assuntoKeys)

	cleanAssuntos := make(map[string][]string, len(assuntoKeys))
	for _, rawMotivo := range assuntoKeys {
		officialMotivo, ok := rules.OfficialMotivo(rawMotivo)
		if !ok {
			continue
		}
		allowedSubs := rules.ValidAssuntos[officialMotivo]
		if len(allowedSubs) == 0 {
			continue
		}

		subSeen := make(map[string]bool, len(out.Assuntos[rawMotivo]))
		validList := make([]string, 0, len(out.Assuntos[rawMotivo]))
		for _, sub := range out.Assuntos[rawMotivo] {
			officialSub, exists := rules.OfficialAssunto(officialMotivo, sub)
			if !exists || subSeen[officialSub] {
				continue
			}
			subSeen[officialSub] = true
			validList = append(validList, officialSub)
		}
		if len(validList) == 0 {
			continue
		}

		cleanAssuntos[officialMotivo] = validList
		// Motivo citado apenas em assuntos também integra motivos (sem chave órfã).
		addMotivo(officialMotivo)
	}

	// Fallback sempre não técnico; nunca um motivo técnico arbitrário do catálogo.
	if len(cleanMotivos) == 0 {
		addMotivo(rules.FallbackMotivo)
	}

	if len(cleanMotivos) == 0 {
		out.Motivo = ""
		out.Motivos = nil
		out.Assuntos = nil
		return
	}

	finalAssuntos := make(map[string][]string, len(cleanMotivos))
	for _, motivo := range cleanMotivos {
		subs := cleanAssuntos[motivo]
		if len(subs) == 0 {
			subs = rules.FirstAssunto(motivo)
		}
		if len(subs) > 0 {
			finalAssuntos[motivo] = subs
		}
	}

	out.Motivos = cleanMotivos
	out.Motivo = cleanMotivos[0]
	out.Assuntos = finalAssuntos
}

// NonTechnicalSignals indica que a conversa é apenas saudação/triagem/CNPJ ou pauta
// administrativa-financeira, sem demanda real de sistema.
func NonTechnicalSignals(sig DemandSignals) bool {
	return !sig.TechnicalMention && (!sig.CustomerSubstantive || sig.FinancialAdmin)
}

// ApplyNonTechnicalClassification troca uma classificação técnica por uma categoria não técnica
// ("Não Aplicável"/"Inatividade"), mantendo motivos e assuntos consistentes com o catálogo.
func ApplyNonTechnicalClassification(out *AnalysisOutput, rules CatalogRules, preferred string, withInactivityNote bool) {
	if out == nil {
		return
	}

	label := rules.NonTechnicalLabel(preferred)
	if label == "" {
		// Catálogo sem categoria não técnica: nunca forçar um motivo técnico inventado.
		label = motivoNaoAplicavel
	}

	var assuntos map[string][]string
	if subs := rules.FirstAssunto(label); len(subs) > 0 {
		assuntos = map[string][]string{label: subs}
	}

	out.Motivo = label
	out.Motivos = []string{label}
	out.Assuntos = assuntos
	if strings.TrimSpace(out.Descricao) == "" {
		out.Descricao = semDemandaTecnicaDescricao
	}
	if withInactivityNote {
		out.Descricao = appendInactivityNote(out.Descricao)
	}
}

// ApplyDemandOverride impede motivos técnicos quando não existe demanda real de sistema
// (saudação, triagem, envio de CNPJ, encerramento por inatividade, financeiro/administrativo).
func ApplyDemandOverride(out *AnalysisOutput, rules CatalogRules, sig DemandSignals) {
	if out == nil || sig.TechnicalMention {
		return
	}

	if sig.ClosedByInactivity && !sig.CustomerSubstantive {
		ApplyNonTechnicalClassification(out, rules, motivoInatividade, true)
		return
	}

	if NonTechnicalSignals(sig) {
		ApplyNonTechnicalClassification(out, rules, motivoNaoAplicavel, false)
	}
}
