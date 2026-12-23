package llm

import (
	"encoding/json"
	"errors"
	"strings"
)

// invalidLLMJSONError marca a resposta da LLM que não pôde ser interpretada como o JSON do
// schema de análise (markdown, texto solto, vírgula final, delimitador trocado etc.).
//
// É uma falha TRANSITÓRIA do conteúdo (não é PermanentError): o callLLM faz no máximo um
// retry corretivo com instrução estrita e temperatura baixa e, se ainda falhar, o funil
// registra a falha em dead-letter (logs_dir/llm_dead_letter.jsonl) e aplica o backoff
// normal em vez de gravar payload inconsistente no ERP.
type invalidLLMJSONError struct {
	Err     error
	Snippet string
	Length  int
}

func (e *invalidLLMJSONError) Error() string {
	if e == nil || e.Err == nil {
		return "JSON da LLM inválido"
	}
	return "erro ao interpretar o JSON da LLM: " + e.Err.Error()
}

func (e *invalidLLMJSONError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// maxJSONSnippetChars limita o trecho da resposta levado ao log/erro: o suficiente para
// diagnóstico sem inundar o log de falhas com o payload inteiro.
const maxJSONSnippetChars = 160

// parseLLMAnalysisContent interpreta o conteúdo devolvido pela LLM aplicando, em ordem, as
// correções determinísticas de JSON (fence de markdown, texto antes/depois do objeto, texto
// solto, caracteres de controle dentro de strings, vírgula final, delimitador trocado e
// aspas simples). Cada passo é cumulativo e só é tentado se o anterior falhar.
// Devolve *invalidLLMJSONError quando nenhum candidato é interpretável.
func parseLLMAnalysisContent(content string) (*llmAnalysis, error) {
	candidates := llmJSONCandidates(content)
	var lastErr error
	for _, candidate := range candidates {
		var analysis llmAnalysis
		err := json.Unmarshal([]byte(candidate), &analysis)
		if err == nil {
			return &analysis, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("conteúdo vazio retornado pela LLM")
	}
	return nil, &invalidLLMJSONError{
		Err:     lastErr,
		Snippet: truncateJSONSnippet(content, maxJSONSnippetChars),
		Length:  len(content),
	}
}

// llmJSONCandidates devolve, sem duplicatas, as variações determinísticas do conteúdo da
// LLM a serem testadas na interpretação.
func llmJSONCandidates(content string) []string {
	base := sanitizeLLMResponse(content)
	if base == "" {
		// Resposta vazia não tem JSON algum: nada a candidatar (o chamador devolve
		// invalidLLMJSONError para que o retry corretivo tenha chance de recuperar).
		return nil
	}

	stages := []string{base}
	current := base

	current = escapeControlCharsInStrings(current)
	stages = append(stages, current)

	current = removeTrailingCommas(current)
	stages = append(stages, current)

	current = repairMismatchedDelimiters(current)
	stages = append(stages, current)

	current = convertSingleQuotedStrings(current)
	stages = append(stages, current)

	// Combina delimitador corrigido + vírgula final: o reparo de delimitador pode reabrir
	// uma vírgula final que só aparece depois do fechamento correto.
	stages = append(stages, removeTrailingCommas(repairMismatchedDelimiters(removeTrailingCommas(base))))

	seen := make(map[string]bool, len(stages))
	unique := make([]string, 0, len(stages))
	for _, stage := range stages {
		if stage == "" || seen[stage] {
			continue
		}
		seen[stage] = true
		unique = append(unique, stage)
	}
	return unique
}

// sanitizeLLMResponse extrai o objeto JSON mais provável da resposta bruta: remove BOM,
// blocos ```json ... ```, o rótulo de linguagem e texto antes/depois do objeto (inclusive
// quando a cerca de markdown aparece no meio de texto livre).
func sanitizeLLMResponse(raw string) string {
	clean := extractBalancedJSONObject(stripMarkdownFence(raw))
	if clean != "" {
		return strings.TrimSpace(clean)
	}
	// Fallback para o comportamento legado (primeiro "{" até o último "}").
	return strings.TrimSpace(cleanJSONPayload(raw))
}

// stripMarkdownFence remove BOM e cercas ``` com rótulo de linguagem (json/JSON).
func stripMarkdownFence(raw string) string {
	clean := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "\ufeff"))
	clean = strings.ReplaceAll(clean, "```json", "")
	clean = strings.ReplaceAll(clean, "```JSON", "")
	clean = strings.ReplaceAll(clean, "```", "")
	return strings.TrimSpace(clean)
}

// extractBalancedJSONObject devolve o primeiro objeto JSON balanceado encontrado no texto,
// respeitando strings e escapes (assim chaves dentro de descrições não quebram o recorte).
// Devolve "" quando não há um objeto balanceado.
func extractBalancedJSONObject(text string) string {
	start := strings.IndexByte(text, '{')
	if start < 0 {
		return ""
	}

	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(text); i++ {
		ch := text[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case ch == '\\':
				escaped = true
			case ch == '"':
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return text[start : i+1]
			}
		}
	}
	return ""
}

// escapeControlCharsInStrings escapa \n, \r e \t literais dentro de strings JSON, que são
// a causa comum de "invalid character '\n' in string literal" nas respostas da LLM.
func escapeControlCharsInStrings(s string) string {
	var sb strings.Builder
	sb.Grow(len(s) + 16)
	inString := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !inString {
			if ch == '"' {
				inString = true
			}
			sb.WriteByte(ch)
			continue
		}
		if escaped {
			escaped = false
			sb.WriteByte(ch)
			continue
		}
		switch ch {
		case '\\':
			escaped = true
			sb.WriteByte(ch)
		case '"':
			inString = false
			sb.WriteByte(ch)
		case '\n':
			sb.WriteString(`\n`)
		case '\r':
			sb.WriteString(`\r`)
		case '\t':
			sb.WriteString(`\t`)
		default:
			sb.WriteByte(ch)
		}
	}
	return sb.String()
}

// removeTrailingCommas apaga vírgulas imediatamente antes de } ou ] (fora de strings).
func removeTrailingCommas(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	inString := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case ch == '\\':
				escaped = true
			case ch == '"':
				inString = false
			}
			sb.WriteByte(ch)
			continue
		}
		if ch == '"' {
			inString = true
			sb.WriteByte(ch)
			continue
		}
		if ch == ',' {
			if next := nextNonSpaceByte(s, i+1); next == '}' || next == ']' {
				continue
			}
		}
		sb.WriteByte(ch)
	}
	return sb.String()
}

// nextNonSpaceByte devolve o próximo byte não branco a partir de start (ou 0).
func nextNonSpaceByte(s string, start int) byte {
	for i := start; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
			continue
		default:
			return s[i]
		}
	}
	return 0
}

// repairMismatchedDelimiters troca fechamentos errados pelo esperado na pilha (ex.:
// ["a", "b") → ["a", "b"]), que geram "invalid character ')' after array element".
// Strings são preservadas intactas.
func repairMismatchedDelimiters(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	stack := make([]byte, 0, 8)
	inString := false
	escaped := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case ch == '\\':
				escaped = true
			case ch == '"':
				inString = false
			}
			sb.WriteByte(ch)
			continue
		}
		switch ch {
		case '"':
			inString = true
			sb.WriteByte(ch)
		case '{':
			stack = append(stack, '}')
			sb.WriteByte(ch)
		case '[':
			stack = append(stack, ']')
			sb.WriteByte(ch)
		case '}', ']', ')':
			if len(stack) == 0 {
				sb.WriteByte(ch)
				continue
			}
			expected := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			sb.WriteByte(expected)
		default:
			sb.WriteByte(ch)
		}
	}
	return sb.String()
}

// convertSingleQuotedStrings troca strings delimitadas por aspas simples por aspas duplas
// (escapando aspas duplas internas). Só é aplicada como reparo quando o JSON original falha.
func convertSingleQuotedStrings(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	inDouble := false
	inSingle := false
	escaped := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case escaped:
			escaped = false
			sb.WriteByte(ch)
		case ch == '\\':
			escaped = true
			sb.WriteByte(ch)
		case inDouble:
			if ch == '"' {
				inDouble = false
			}
			sb.WriteByte(ch)
		case inSingle:
			switch ch {
			case '\'':
				inSingle = false
				sb.WriteByte('"')
			case '"':
				sb.WriteString(`\"`)
			case '\n':
				sb.WriteString(`\n`)
			default:
				sb.WriteByte(ch)
			}
		default:
			switch ch {
			case '"':
				inDouble = true
				sb.WriteByte(ch)
			case '\'':
				inSingle = true
				sb.WriteByte('"')
			default:
				sb.WriteByte(ch)
			}
		}
	}
	return sb.String()
}

// truncateJSONSnippet recorta o conteúdo para log/erro em no máximo limit caracteres.
func truncateJSONSnippet(content string, limit int) string {
	trimmed := strings.Join(strings.Fields(content), " ")
	if limit <= 0 || len(trimmed) <= limit {
		return trimmed
	}
	return trimmed[:limit] + "..."
}
