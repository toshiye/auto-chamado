package config

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"
)

const (
	defaultConfigPath     = "config.json"
	defaultDBPath         = "./data/badger"
	defaultCron           = "0 10 * * *"
	defaultAPIPort        = 8080
	defaultWorkers        = 4
	defaultRPM            = 120
	defaultOverlapMinutes = 60
	maxOverlapMinutes     = 24 * 60
	dateLayout            = "2006-01-02"

	// scheduledHour é a hora de referência do cron diário (10:00), usada como
	// âncora do ciclo de bootstrap quando ainda não existe estado incremental.
	scheduledHour = 10
	// bootstrapLookback delimita a primeira execução sem estado (24h): impede que
	// um default_start_date antigo dispare varredura de histórico completo.
	bootstrapLookback = 24 * time.Hour
	// maxScheduledLookback limita qualquer ciclo agendado: um last_run corrompido,
	// muito antigo ou ausente nunca reprocessa meses de conversas de uma só vez.
	maxScheduledLookback = 30 * 24 * time.Hour

	// defaultHTTPTimeoutSeconds é o timeout padrão das chamadas HTTP externas
	// (Chatwoot/ERP/LLM) quando http_timeout_seconds não é informado.
	defaultHTTPTimeoutSeconds = 45
	maxHTTPTimeoutSeconds     = 600

	// Diretórios de runtime separados: checkpoint incremental, locks, logs e o artefato
	// de pendências de cadastro de cliente (conversas cujo cliente não existe no ERP).
	defaultStateDir               = "./data/state"
	defaultLockDir                = "./data/locks"
	defaultLogsDir                = "./logs"
	defaultPendingRegistrationDir = "./data/pendencias_cadastro"
)

// DefaultPendingRegistrationDir expõe o diretório padrão do artefato de pendências de
// cadastro para consumidores que precisam resolver o caminho fora do Load (ex.: Runner).
func DefaultPendingRegistrationDir() string {
	return defaultPendingRegistrationDir
}

// BrLocation representa o fuso oficial America/Sao_Paulo.
var BrLocation = loadSaoPauloLocation()

func loadSaoPauloLocation() *time.Location {
	loc, err := time.LoadLocation("America/Sao_Paulo")
	if err != nil {
		return time.FixedZone("America/Sao_Paulo", -3*3600)
	}
	return loc
}

// Config armazena todas as configurações operacionais da aplicação.
type Config struct {
	ChatwootURL          string `json:"chatwoot_url"`
	ChatwootToken        string `json:"chatwoot_token"`
	ChatwootAccountID    int    `json:"chatwoot_account_id"`
	ChatwootTeamID       int    `json:"chatwoot_team_id"`
	InternalBaseURL      string `json:"internal_base_url"`
	InternalUsername     string `json:"internal_username"`
	InternalPassword     string `json:"internal_password"`
	LLMAPIURL            string `json:"llm_api_url"`
	LLMAPIKey            string `json:"llm_api_key"`
	LLMModel             string `json:"llm_model"`
	LLMWorkers           int    `json:"llm_workers"`
	LLMRequestsPerMinute int    `json:"llm_requests_per_minute"`
	CronSchedule         string `json:"cron_schedule"`
	DBPath               string `json:"db_path"`
	APIPort              int    `json:"api_port"`
	DefaultStartDate     string `json:"default_start_date"`
	SafetyOverlapMinutes int    `json:"safety_overlap_minutes"`
	DryRun               bool   `json:"dry_run"`
	// DryRunSkipLLM (opt-in, apenas em dry-run) impede chamadas à LLM: conversas que
	// cairiam no estágio 3 são registradas no relatório com decisão DRY_RUN_SEM_LLM e
	// 0 tokens consumidos. Sem a flag o dry-run mantém o comportamento padrão (LLM).
	DryRunSkipLLM bool `json:"dry_run_skip_llm"`

	// InsecureSkipVerify desabilita a validação TLS das chamadas externas. O padrão
	// seguro é false; habilite apenas para certificados autoassinados conhecidos.
	InsecureSkipVerify bool `json:"insecure_skip_verify"`
	// APIBindHost restringe o bind da API interna (ex.: "127.0.0.1"). Vazio mantém
	// o comportamento legado (todas as interfaces).
	APIBindHost string `json:"api_bind_host"`
	// APIToken exige autenticação Bearer no endpoint de disparo manual. Vazio
	// preserva o comportamento legado (sem autenticação).
	APIToken string `json:"api_token"`
	// HTTPTimeoutSeconds controla o timeout das requisições HTTP externas (1..600).
	HTTPTimeoutSeconds int `json:"http_timeout_seconds"`
	// BotAgentIDs lista IDs de agentes de integração que nunca devem ser tratados
	// como atendentes humanos (além dos detectados por nome/env).
	BotAgentIDs []int `json:"bot_agent_ids"`
	// DefaultResponsavelID é o ID de responsável usado como fallback quando o atendente
	// do Chatwoot não é resolvido com segurança. 0 desabilita o fallback.
	DefaultResponsavelID int `json:"default_responsavel_id"`
	// Diretórios de runtime separados: checkpoint incremental, locks e logs.
	StateDir string `json:"state_dir"`
	LockDir  string `json:"lock_dir"`
	LogsDir  string `json:"logs_dir"`
	// PendingRegistrationDir guarda o artefato JSON/CSV das conversas cujo cliente não
	// existe no ERP (POST adiado). Opcional: usa defaultPendingRegistrationDir se vazio.
	PendingRegistrationDir string `json:"pending_registration_dir"`
	// WorkerThreadPercent dimensiona os pools de workers como percentual das threads
	// disponíveis (runtime.NumCPU()). 0 mantém os valores fixos legados
	// (llm_workers, concorrência de mensagens/histórico e gate do Chatwoot).
	WorkerThreadPercent int `json:"worker_thread_percent"`
	// WorkerCPUPercent é o alias legado de worker_thread_percent, mantido para não
	// quebrar config.json existentes. Quando worker_thread_percent > 0 ele prevalece.
	WorkerCPUPercent int `json:"worker_cpu_percent"`
	// MaxWorkers é o teto opcional de workers quando o percentual de threads > 0
	// (útil em pools de I/O externo, como mensagens e histórico de contato).
	// 0 significa sem teto.
	MaxWorkers int `json:"max_workers"`
}

// CLIOptions representa os argumentos de linha de comando.
type CLIOptions struct {
	ConfigPath   string
	Manual       bool
	Pontual      bool
	Retroativo   bool
	CorrigirDono bool
	DryRun       bool
	// DryRunSkipLLM é o opt-in de dry-run sem LLM (flag --dry-run-sem-llm).
	DryRunSkipLLM bool
	StartDate     string
	EndDate       string
}

// ExecutionWindow define a janela temporal exata de captura no fuso America/Sao_Paulo.
type ExecutionWindow struct {
	Start  time.Time
	End    time.Time
	Source string
}

// ParseCLI lê as flags de linha de comando sem acionar a execução imediata.
func ParseCLI() CLIOptions {
	var opts CLIOptions
	flag.StringVar(&opts.ConfigPath, "config", defaultConfigPath, "Caminho para o arquivo config.json")
	flag.BoolVar(&opts.Manual, "manual", false, "Executa um único ciclo sob demanda e encerra")
	flag.BoolVar(&opts.Pontual, "pontual", false, "Executa um único ciclo e encerra (equivalente a --manual)")
	flag.BoolVar(&opts.Retroativo, "retroativo", false, "Reprocessa a janela informada ignorando o checkpoint incremental")
	flag.BoolVar(&opts.CorrigirDono, "corrigir-dono", false, "Corrige apenas o atendenteResponsavel dos chamados existentes (sem LLM)")
	flag.BoolVar(&opts.DryRun, "dry-run", false, "Simula o ciclo sem enviar POST/PATCH ao ERP, salvando um arquivo JSON local")
	flag.BoolVar(&opts.DryRunSkipLLM, "dry-run-sem-llm", false, "Em dry-run, não chama a LLM (0 tokens); conversas do estágio 3 entram no relatório como DRY_RUN_SEM_LLM")
	flag.StringVar(&opts.StartDate, "inicio", "", "Data inicial da janela manual no formato YYYY-MM-DD")
	flag.StringVar(&opts.EndDate, "fim", "", "Data final da janela manual no formato YYYY-MM-DD")
	flag.Parse()
	return opts
}

// Load carrega e valida o config.json aplicando valores padrão seguros.
func Load(path string) (*Config, error) {
	if strings.TrimSpace(path) == "" {
		path = defaultConfigPath
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("falha ao ler %s: %w", path, err)
	}

	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("falha ao interpretar %s: %w", path, err)
	}

	cfg.ChatwootURL = strings.TrimRight(strings.TrimSpace(cfg.ChatwootURL), "/")
	cfg.ChatwootToken = strings.TrimSpace(cfg.ChatwootToken)
	cfg.InternalBaseURL = strings.TrimRight(strings.TrimSpace(cfg.InternalBaseURL), "/")
	cfg.LLMAPIURL = strings.TrimSpace(cfg.LLMAPIURL)
	cfg.LLMAPIKey = strings.TrimSpace(cfg.LLMAPIKey)
	cfg.LLMModel = strings.TrimSpace(cfg.LLMModel)
	cfg.DefaultStartDate = strings.TrimSpace(cfg.DefaultStartDate)
	cfg.APIBindHost = strings.TrimSpace(cfg.APIBindHost)
	cfg.APIToken = strings.TrimSpace(cfg.APIToken)
	cfg.StateDir = strings.TrimSpace(cfg.StateDir)
	cfg.LockDir = strings.TrimSpace(cfg.LockDir)
	cfg.LogsDir = strings.TrimSpace(cfg.LogsDir)
	cfg.PendingRegistrationDir = strings.TrimSpace(cfg.PendingRegistrationDir)

	if cfg.ChatwootAccountID <= 0 {
		cfg.ChatwootAccountID = 1
	}
	if cfg.ChatwootTeamID < 0 {
		cfg.ChatwootTeamID = 0
	}
	if cfg.LLMWorkers <= 0 {
		cfg.LLMWorkers = defaultWorkers
	}
	if cfg.LLMRequestsPerMinute <= 0 {
		cfg.LLMRequestsPerMinute = defaultRPM
	}
	if strings.TrimSpace(cfg.CronSchedule) == "" {
		cfg.CronSchedule = defaultCron
	}
	if strings.TrimSpace(cfg.DBPath) == "" {
		cfg.DBPath = defaultDBPath
	}
	if cfg.StateDir == "" {
		cfg.StateDir = defaultStateDir
	}
	if cfg.LockDir == "" {
		cfg.LockDir = defaultLockDir
	}
	if cfg.LogsDir == "" {
		cfg.LogsDir = defaultLogsDir
	}
	if cfg.PendingRegistrationDir == "" {
		cfg.PendingRegistrationDir = defaultPendingRegistrationDir
	}
	if cfg.APIPort <= 0 {
		cfg.APIPort = defaultAPIPort
	}
	if cfg.SafetyOverlapMinutes <= 0 {
		cfg.SafetyOverlapMinutes = defaultOverlapMinutes
	}
	if cfg.SafetyOverlapMinutes > maxOverlapMinutes {
		cfg.SafetyOverlapMinutes = maxOverlapMinutes
	}
	if cfg.HTTPTimeoutSeconds <= 0 {
		cfg.HTTPTimeoutSeconds = defaultHTTPTimeoutSeconds
	}
	if cfg.HTTPTimeoutSeconds > maxHTTPTimeoutSeconds {
		cfg.HTTPTimeoutSeconds = maxHTTPTimeoutSeconds
	}
	if cfg.DefaultResponsavelID < 0 {
		cfg.DefaultResponsavelID = 0
	}
	if cfg.WorkerThreadPercent < 0 {
		cfg.WorkerThreadPercent = 0
	}
	if cfg.WorkerCPUPercent < 0 {
		cfg.WorkerCPUPercent = 0
	}
	if cfg.MaxWorkers < 0 {
		cfg.MaxWorkers = 0
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	return &cfg, nil
}

// Validate confere os campos obrigatórios de runtime após a aplicação dos defaults.
// Erros são agregados em uma única mensagem para que a falha de inicialização
// liste tudo o que precisa ser corrigido no config.json de uma vez.
func (c *Config) Validate() error {
	if c == nil {
		return fmt.Errorf("configuração ausente")
	}

	var problems []string

	required := []struct {
		field string
		value string
	}{
		{"chatwoot_url", c.ChatwootURL},
		{"chatwoot_token", c.ChatwootToken},
		{"internal_base_url", c.InternalBaseURL},
		{"internal_username", c.InternalUsername},
		{"internal_password", c.InternalPassword},
		{"llm_api_url", c.LLMAPIURL},
		{"llm_api_key", c.LLMAPIKey},
		{"llm_model", c.LLMModel},
	}
	for _, item := range required {
		if strings.TrimSpace(item.value) == "" {
			problems = append(problems, fmt.Sprintf("%s é obrigatório", item.field))
		}
	}

	urls := []struct {
		field string
		value string
	}{
		{"chatwoot_url", c.ChatwootURL},
		{"internal_base_url", c.InternalBaseURL},
		{"llm_api_url", c.LLMAPIURL},
	}
	for _, item := range urls {
		if err := validateHTTPURL(item.field, item.value); err != nil {
			problems = append(problems, err.Error())
		}
	}

	if c.APIPort < 1 || c.APIPort > 65535 {
		problems = append(problems, fmt.Sprintf("api_port inválida (%d): use 1..65535", c.APIPort))
	}
	if c.LLMWorkers < 1 {
		problems = append(problems, fmt.Sprintf("llm_workers inválido (%d): deve ser maior que zero", c.LLMWorkers))
	}
	if c.LLMRequestsPerMinute < 1 {
		problems = append(problems, fmt.Sprintf("llm_requests_per_minute inválido (%d): deve ser maior que zero", c.LLMRequestsPerMinute))
	}
	if c.ChatwootAccountID < 1 {
		problems = append(problems, fmt.Sprintf("chatwoot_account_id inválido (%d): deve ser maior que zero", c.ChatwootAccountID))
	}
	if c.ChatwootTeamID < 0 {
		problems = append(problems, fmt.Sprintf("chatwoot_team_id inválido (%d): use 0 para desabilitar", c.ChatwootTeamID))
	}
	if c.SafetyOverlapMinutes < 1 || c.SafetyOverlapMinutes > maxOverlapMinutes {
		problems = append(problems, fmt.Sprintf("safety_overlap_minutes inválido (%d): use 1..%d", c.SafetyOverlapMinutes, maxOverlapMinutes))
	}
	if c.HTTPTimeoutSeconds < 1 || c.HTTPTimeoutSeconds > maxHTTPTimeoutSeconds {
		problems = append(problems, fmt.Sprintf("http_timeout_seconds inválido (%d): use 1..%d", c.HTTPTimeoutSeconds, maxHTTPTimeoutSeconds))
	}
	for _, id := range c.BotAgentIDs {
		if id <= 0 {
			problems = append(problems, fmt.Sprintf("bot_agent_ids contém valor inválido (%d): use inteiros positivos", id))
			break
		}
	}
	if c.DefaultResponsavelID < 0 {
		problems = append(problems, fmt.Sprintf("default_responsavel_id inválido (%d): use 0 para desabilitar", c.DefaultResponsavelID))
	}
	if c.WorkerThreadPercent < 0 || c.WorkerThreadPercent > 100 {
		problems = append(problems, fmt.Sprintf("worker_thread_percent inválido (%d): use 0 (valores fixos) ou 1..100", c.WorkerThreadPercent))
	}
	if c.WorkerCPUPercent < 0 || c.WorkerCPUPercent > 100 {
		problems = append(problems, fmt.Sprintf("worker_cpu_percent inválido (%d): use 0 (valores fixos) ou 1..100", c.WorkerCPUPercent))
	}
	if c.MaxWorkers < 0 {
		problems = append(problems, fmt.Sprintf("max_workers inválido (%d): use 0 (sem teto) ou inteiro positivo", c.MaxWorkers))
	}
	if raw := strings.TrimSpace(c.DefaultStartDate); raw != "" {
		if _, err := time.ParseInLocation(dateLayout, raw, BrLocation); err != nil {
			problems = append(problems, fmt.Sprintf("default_start_date inválida (%q): use YYYY-MM-DD", raw))
		}
	}

	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("configuração inválida: %s", strings.Join(problems, "; "))
}

// WorkersFromThreadPercent dimensiona um pool de workers a partir de um percentual das
// threads disponíveis (runtime.NumCPU()). Regras: cpuCount inválido normaliza para 1,
// percentual fora de 1..100 satura no limite, arredondamento para o inteiro mais próximo,
// mínimo de 1 worker e teto opcional quando maxWorkers > 0 (pools de I/O externo).
func WorkersFromThreadPercent(cpuCount, percent, maxWorkers int) int {
	if cpuCount < 1 {
		cpuCount = 1
	}
	if percent < 1 {
		percent = 1
	}
	if percent > 100 {
		percent = 100
	}

	workers := int(math.Round(float64(cpuCount) * float64(percent) / 100.0))
	if workers < 1 {
		workers = 1
	}
	if maxWorkers > 0 && workers > maxWorkers {
		workers = maxWorkers
	}
	if workers < 1 {
		workers = 1
	}
	return workers
}

// WorkersFromCPUPercent é o alias legado de WorkersFromThreadPercent, mantido por
// compatibilidade com chamadas e testes anteriores.
func WorkersFromCPUPercent(cpuCount, percent, maxWorkers int) int {
	return WorkersFromThreadPercent(cpuCount, percent, maxWorkers)
}

// EffectiveWorkerThreadPercent devolve o percentual efetivo de threads: worker_thread_percent
// tem precedência e worker_cpu_percent permanece como alias legado. 0 mantém os valores fixos.
func (c *Config) EffectiveWorkerThreadPercent() int {
	if c == nil {
		return 0
	}
	if c.WorkerThreadPercent > 0 {
		return c.WorkerThreadPercent
	}
	if c.WorkerCPUPercent > 0 {
		return c.WorkerCPUPercent
	}
	return 0
}

// WorkerPoolSize devolve o tamanho de um pool de workers: quando o percentual de threads
// está configurado (> 0) usa WorkersFromThreadPercent (respeitando max_workers como teto
// para pools de I/O externo), senão mantém o valor fixo legado informado em fixedFallback.
func (c *Config) WorkerPoolSize(fixedFallback int) int {
	if fixedFallback < 1 {
		fixedFallback = 1
	}
	percent := c.EffectiveWorkerThreadPercent()
	if percent <= 0 {
		return fixedFallback
	}
	return WorkersFromThreadPercent(runtime.NumCPU(), percent, c.MaxWorkers)
}

// validateHTTPURL aceita apenas URLs absolutas http/https com host (vazio é tratado em Validate).
func validateHTTPURL(field, raw string) error {
	value := strings.TrimSpace(raw)
	if value == "" {
		return nil
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return fmt.Errorf("%s inválida (%q): %v", field, value, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("%s inválida (%q): use http:// ou https://", field, value)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return fmt.Errorf("%s inválida (%q): host ausente", field, value)
	}
	return nil
}

// SafetyOverlap devolve a sobreposição de segurança normalizada (1min..24h).
func (c *Config) SafetyOverlap() time.Duration {
	if c == nil {
		return defaultOverlapMinutes * time.Minute
	}
	minutes := c.SafetyOverlapMinutes
	if minutes <= 0 {
		minutes = defaultOverlapMinutes
	}
	if minutes > maxOverlapMinutes {
		minutes = maxOverlapMinutes
	}
	return time.Duration(minutes) * time.Minute
}

// HTTPTimeout devolve o timeout das chamadas HTTP externas normalizado (1s..10min).
func (c *Config) HTTPTimeout() time.Duration {
	seconds := defaultHTTPTimeoutSeconds
	if c != nil && c.HTTPTimeoutSeconds > 0 {
		seconds = c.HTTPTimeoutSeconds
	}
	if seconds > maxHTTPTimeoutSeconds {
		seconds = maxHTTPTimeoutSeconds
	}
	if seconds < 1 {
		seconds = 1
	}
	return time.Duration(seconds) * time.Second
}

// defaultStartFloor devolve o piso opcional configurado em default_start_date.
func (c *Config) defaultStartFloor(now time.Time) (time.Time, bool) {
	if c == nil {
		return time.Time{}, false
	}
	raw := strings.TrimSpace(c.DefaultStartDate)
	if raw == "" {
		return time.Time{}, false
	}
	parsed, err := time.ParseInLocation(dateLayout, raw, BrLocation)
	if err != nil {
		return time.Time{}, false
	}
	floor := time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 0, 0, 0, 0, BrLocation)
	if floor.After(now) {
		return time.Time{}, false
	}
	return floor, true
}

// ResolveWindow calcula a janela temporal respeitando CLI manual ou estado incremental.
func (c *Config) ResolveWindow(opts CLIOptions, lastSuccess *time.Time) (ExecutionWindow, error) {
	now := time.Now().In(BrLocation)

	// Janela manual explícita: --manual ou datas informadas. O modo dry-run não
	// altera a janela (é apenas um modo de execução), garantindo que o cron diário
	// continue usando last_run - safety_overlap mesmo quando dry_run=true.
	if opts.Manual || opts.Pontual || opts.Retroativo || opts.CorrigirDono || opts.StartDate != "" || opts.EndDate != "" {
		if opts.StartDate == "" && opts.EndDate == "" {
			if opts.Retroativo {
				start := now.AddDate(0, 0, -7)
				start = time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, BrLocation)
				if floor, ok := c.defaultStartFloor(now); ok && floor.Before(start) {
					start = floor
				}
				return ExecutionWindow{Start: start, End: now, Source: "retroativo"}, nil
			}
			startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, BrLocation)
			endOfDay := time.Date(now.Year(), now.Month(), now.Day(), 23, 59, 59, int(time.Second-time.Nanosecond), BrLocation)
			source := "manual"
			if opts.CorrigirDono {
				source = "corrigir-dono"
			}
			return ExecutionWindow{Start: startOfDay, End: endOfDay, Source: source}, nil
		}

		startStr := opts.StartDate
		endStr := opts.EndDate
		if startStr == "" {
			startStr = endStr
		}
		if endStr == "" {
			endStr = startStr
		}

		parsedStart, err := time.ParseInLocation(dateLayout, startStr, BrLocation)
		if err != nil {
			return ExecutionWindow{}, fmt.Errorf("data inicial inválida (%q): use YYYY-MM-DD", startStr)
		}
		parsedEnd, err := time.ParseInLocation(dateLayout, endStr, BrLocation)
		if err != nil {
			return ExecutionWindow{}, fmt.Errorf("data final inválida (%q): use YYYY-MM-DD", endStr)
		}
		if parsedEnd.Before(parsedStart) {
			return ExecutionWindow{}, fmt.Errorf("data final (%s) anterior à data inicial (%s)", endStr, startStr)
		}

		start := time.Date(parsedStart.Year(), parsedStart.Month(), parsedStart.Day(), 0, 0, 0, 0, BrLocation)
		end := time.Date(parsedEnd.Year(), parsedEnd.Month(), parsedEnd.Day(), 23, 59, 59, int(time.Second-time.Nanosecond), BrLocation)
		return ExecutionWindow{Start: start, End: end, Source: "manual"}, nil
	}

	overlap := c.SafetyOverlap()

	if lastSuccess != nil && !lastSuccess.IsZero() {
		reference := lastSuccess.In(BrLocation)
		if reference.After(now) {
			// Relógio adiantado/estado corrompido: ancora em now para não abrir janela futura.
			reference = now
		}

		// Base incremental previsível: last_run - safety_overlap no fuso brasileiro.
		start := reference.Add(-overlap)
		source := "incremental"

		// Piso opcional de default_start_date: evita varredura de histórico anterior à base configurada.
		if floor, ok := c.defaultStartFloor(now); ok && start.Before(floor) {
			start = floor
		}

		// Teto de lookback: estado ausente/corrompido ou last_run muito antigo não
		// pode disparar varredura de histórico completo em um único ciclo.
		if limit := now.Add(-maxScheduledLookback); start.Before(limit) {
			start = limit
			source = "incremental-capped"
		}

		if start.After(now) {
			start = now
		}

		return ExecutionWindow{
			Start:  start,
			End:    now,
			Source: source,
		}, nil
	}

	// Primeira execução sem estado: bootstrap curto (máx. 24h) ancorado nas 10:00 do
	// dia anterior — mesma referência do cron diário, sem histórico completo.
	start := bootstrapStart(now)
	source := "bootstrap-24h"

	// default_start_date nunca abre histórico completo: apenas encurta o bootstrap
	// quando aponta para uma data mais recente que a janela de segurança.
	if floor, ok := c.defaultStartFloor(now); ok && floor.After(start) {
		start = floor
		source = "default-start-date"
	}
	if start.After(now) {
		start = now
	}

	return ExecutionWindow{
		Start:  start,
		End:    now,
		Source: source,
	}, nil
}

// bootstrapStart devolve o início do ciclo sem estado: 10:00 do dia anterior,
// limitado a no máximo 24h atrás para nunca abrir uma janela maior que um dia.
func bootstrapStart(now time.Time) time.Time {
	previous := now.AddDate(0, 0, -1)
	anchor := time.Date(previous.Year(), previous.Month(), previous.Day(), scheduledHour, 0, 0, 0, BrLocation)
	if limit := now.Add(-bootstrapLookback); anchor.Before(limit) {
		anchor = limit
	}
	return anchor
}
