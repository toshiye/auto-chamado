package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const windowTolerance = 2 * time.Second

func validTestConfig() *Config {
	return &Config{
		ChatwootURL:          "https://chat.exemplo.com",
		ChatwootToken:        "token",
		ChatwootAccountID:    1,
		InternalBaseURL:      "http://localhost:5000",
		InternalUsername:     "admin",
		InternalPassword:     "senha",
		LLMAPIURL:            "https://api.openai.com/v1/chat/completions",
		LLMAPIKey:            "chave",
		LLMModel:             "gpt-4o-mini",
		LLMWorkers:           4,
		LLMRequestsPerMinute: 120,
		CronSchedule:         defaultCron,
		DBPath:               defaultDBPath,
		APIPort:              defaultAPIPort,
		DefaultStartDate:     "2026-01-01",
		SafetyOverlapMinutes: defaultOverlapMinutes,
		HTTPTimeoutSeconds:   defaultHTTPTimeoutSeconds,
	}
}

// TestValidate cobre os campos obrigatórios de runtime e formatos inválidos.
func TestValidate(t *testing.T) {
	if err := validTestConfig().Validate(); err != nil {
		t.Fatalf("configuração completa deveria ser válida: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"token ausente", func(c *Config) { c.ChatwootToken = "   " }, "chatwoot_token é obrigatório"},
		{"senha erp ausente", func(c *Config) { c.InternalPassword = "" }, "internal_password é obrigatório"},
		{"api key llm ausente", func(c *Config) { c.LLMAPIKey = "" }, "llm_api_key é obrigatório"},
		{"url sem esquema", func(c *Config) { c.ChatwootURL = "chat.exemplo.com" }, "use http:// ou https://"},
		{"url sem host", func(c *Config) { c.InternalBaseURL = "http://" }, "host ausente"},
		{"porta inválida", func(c *Config) { c.APIPort = 70000 }, "api_port inválida"},
		{"overlap inválido", func(c *Config) { c.SafetyOverlapMinutes = maxOverlapMinutes + 1 }, "safety_overlap_minutes inválido"},
		{"data inválida", func(c *Config) { c.DefaultStartDate = "01/01/2026" }, "default_start_date inválida"},
		{"percentual de threads inválido", func(c *Config) { c.WorkerThreadPercent = 101 }, "worker_thread_percent inválido"},
		{"percentual de threads negativo", func(c *Config) { c.WorkerThreadPercent = -1 }, "worker_thread_percent inválido"},
		{"percentual de threads legado inválido", func(c *Config) { c.WorkerCPUPercent = 101 }, "worker_cpu_percent inválido"},
		{"teto de workers inválido", func(c *Config) { c.MaxWorkers = -1 }, "max_workers inválido"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validTestConfig()
			tc.mutate(cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("esperava erro de validação para %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("erro = %q, esperado conter %q", err.Error(), tc.want)
			}
		})
	}
}

// TestLoad aplica defaults, normaliza valores e falha de forma limpa com campos faltantes.
func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	completo := `{
	  "chatwoot_url": "https://chat.exemplo.com/",
	  "chatwoot_token": "  token  ",
	  "internal_base_url": "http://localhost:5000/",
	  "internal_username": "admin",
	  "internal_password": "senha",
	  "llm_api_url": "https://api.openai.com/v1/chat/completions",
	  "llm_api_key": "chave",
	  "llm_model": "gpt-4o-mini"
	}`
	if err := os.WriteFile(path, []byte(completo), 0o600); err != nil {
		t.Fatalf("falha ao preparar config temporário: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load inesperado erro: %v", err)
	}
	if cfg.ChatwootURL != "https://chat.exemplo.com" {
		t.Errorf("chatwoot_url = %q, esperado sem barra final", cfg.ChatwootURL)
	}
	if cfg.ChatwootToken != "token" {
		t.Errorf("chatwoot_token = %q, esperado valor normalizado", cfg.ChatwootToken)
	}
	if cfg.InternalBaseURL != "http://localhost:5000" {
		t.Errorf("internal_base_url = %q, esperado sem barra final", cfg.InternalBaseURL)
	}
	if cfg.ChatwootAccountID != 1 || cfg.ChatwootTeamID != 0 {
		t.Errorf("ids chatwoot = (%d,%d), esperado (1,0)", cfg.ChatwootAccountID, cfg.ChatwootTeamID)
	}
	if cfg.LLMWorkers != defaultWorkers || cfg.LLMRequestsPerMinute != defaultRPM {
		t.Errorf("llm workers/rpm = (%d,%d), esperado (%d,%d)",
			cfg.LLMWorkers, cfg.LLMRequestsPerMinute, defaultWorkers, defaultRPM)
	}
	if cfg.CronSchedule != defaultCron || cfg.DBPath != defaultDBPath || cfg.APIPort != defaultAPIPort {
		t.Errorf("defaults operacionais não aplicados: cron=%q db=%q porta=%d",
			cfg.CronSchedule, cfg.DBPath, cfg.APIPort)
	}
	if cfg.SafetyOverlapMinutes != defaultOverlapMinutes {
		t.Errorf("safety_overlap_minutes = %d, esperado %d", cfg.SafetyOverlapMinutes, defaultOverlapMinutes)
	}
	if cfg.HTTPTimeoutSeconds != defaultHTTPTimeoutSeconds {
		t.Errorf("http_timeout_seconds = %d, esperado %d", cfg.HTTPTimeoutSeconds, defaultHTTPTimeoutSeconds)
	}
	if cfg.InsecureSkipVerify {
		t.Error("insecure_skip_verify deveria ser false por padrão")
	}

	incompleto := `{"chatwoot_url": "https://chat.exemplo.com"}`
	if err := os.WriteFile(path, []byte(incompleto), 0o600); err != nil {
		t.Fatalf("falha ao preparar config temporário: %v", err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("esperava erro para configuração com campos obrigatórios ausentes")
	} else if !strings.Contains(err.Error(), "chatwoot_token é obrigatório") {
		t.Fatalf("erro = %q, esperado listar campos obrigatórios ausentes", err.Error())
	}
}

// TestResolveWindowIncremental garante last_run - safety_overlap no fuso brasileiro.
func TestResolveWindowIncremental(t *testing.T) {
	cfg := validTestConfig()
	last := time.Now().In(BrLocation).Add(-2 * time.Hour)

	window, err := cfg.ResolveWindow(CLIOptions{}, &last)
	if err != nil {
		t.Fatalf("ResolveWindow inesperado erro: %v", err)
	}
	if window.Source != "incremental" {
		t.Errorf("Source = %q, esperado \"incremental\"", window.Source)
	}

	esperadoInicio := last.Add(-cfg.SafetyOverlap())
	if delta := window.Start.Sub(esperadoInicio); delta > windowTolerance || delta < -windowTolerance {
		t.Errorf("Start = %s, esperado %s (last_run - safety_overlap)", window.Start, esperadoInicio)
	}
	if delta := time.Since(window.End); delta > windowTolerance || delta < -windowTolerance {
		t.Errorf("End = %s, esperado próximo de agora", window.End)
	}
}

// TestResolveWindowDryRunMantemJanelaAgendada evita que dry_run force a janela do dia corrente.
func TestResolveWindowDryRunMantemJanelaAgendada(t *testing.T) {
	cfg := validTestConfig()
	last := time.Now().In(BrLocation).Add(-90 * time.Minute)

	window, err := cfg.ResolveWindow(CLIOptions{DryRun: true}, &last)
	if err != nil {
		t.Fatalf("ResolveWindow inesperado erro: %v", err)
	}
	if window.Source != "incremental" {
		t.Fatalf("Source = %q, esperado \"incremental\" (dry-run não altera a janela)", window.Source)
	}
	if janela := window.End.Sub(window.Start); janela > 90*time.Minute+cfg.SafetyOverlap()+windowTolerance {
		t.Errorf("janela = %v, esperado janela incremental curta", janela)
	}
}

// TestResolveWindowPrimeiraExecucaoNaoVarreHistorico garante bootstrap limitado a 24h.
func TestResolveWindowPrimeiraExecucaoNaoVarreHistorico(t *testing.T) {
	cfg := validTestConfig()
	cfg.DefaultStartDate = "2020-01-01"

	window, err := cfg.ResolveWindow(CLIOptions{}, nil)
	if err != nil {
		t.Fatalf("ResolveWindow inesperado erro: %v", err)
	}
	if window.Source != "bootstrap-24h" {
		t.Errorf("Source = %q, esperado \"bootstrap-24h\"", window.Source)
	}
	if lookback := window.End.Sub(window.Start); lookback > bootstrapLookback+windowTolerance {
		t.Errorf("lookback = %v, esperado no máximo %v", lookback, bootstrapLookback)
	}
}

// TestResolveWindowEstadoMuitoAntigoELimitado garante teto de lookback em ciclos agendados.
func TestResolveWindowEstadoMuitoAntigoELimitado(t *testing.T) {
	cfg := validTestConfig()
	last := time.Now().In(BrLocation).AddDate(0, 0, -120)

	window, err := cfg.ResolveWindow(CLIOptions{}, &last)
	if err != nil {
		t.Fatalf("ResolveWindow inesperado erro: %v", err)
	}
	if window.Source != "incremental-capped" {
		t.Errorf("Source = %q, esperado \"incremental-capped\"", window.Source)
	}
	if lookback := window.End.Sub(window.Start); lookback > maxScheduledLookback+windowTolerance {
		t.Errorf("lookback = %v, esperado no máximo %v", lookback, maxScheduledLookback)
	}
}

// TestResolveWindowManual cobre --manual sem datas (dia corrente) e datas inválidas.
func TestResolveWindowManual(t *testing.T) {
	cfg := validTestConfig()

	window, err := cfg.ResolveWindow(CLIOptions{Manual: true}, nil)
	if err != nil {
		t.Fatalf("ResolveWindow inesperado erro: %v", err)
	}
	if window.Source != "manual" {
		t.Errorf("Source = %q, esperado \"manual\"", window.Source)
	}
	if got := window.Start.In(BrLocation).Format("15:04:05"); got != "00:00:00" {
		t.Errorf("Start = %s, esperado início do dia corrente", got)
	}
	if got := window.End.In(BrLocation).Format("15:04:05"); got != "23:59:59" {
		t.Errorf("End = %s, esperado fim do dia corrente", got)
	}

	if _, err := cfg.ResolveWindow(CLIOptions{StartDate: "2026-02-02", EndDate: "2026-02-01"}, nil); err == nil {
		t.Fatal("esperava erro para intervalo invertido")
	}
	if _, err := cfg.ResolveWindow(CLIOptions{StartDate: "02/02/2026"}, nil); err == nil {
		t.Fatal("esperava erro para data fora do padrão YYYY-MM-DD")
	}
}

// TestWorkersFromCPUPercent cobre o dimensionamento percentual em cenários de poucas e
// muitas threads (4 vs 20), incluindo arredondamento, mínimo de 1 worker e teto max_workers.
func TestWorkersFromCPUPercent(t *testing.T) {
	cases := []struct {
		name       string
		cpu        int
		percent    int
		maxWorkers int
		want       int
	}{
		{"4 threads 30%", 4, 30, 0, 1},
		{"4 threads 40%", 4, 40, 0, 2},
		{"20 threads 30%", 20, 30, 0, 6},
		{"20 threads 40%", 20, 40, 0, 8},
		{"20 threads 40% com teto 3", 20, 40, 3, 3},
		{"20 threads 40% com teto acima do calculado", 20, 40, 10, 8},
		{"poucas threads respeita mínimo 1", 1, 1, 0, 1},
		{"cpu inválida normaliza para 1", 0, 40, 0, 1},
		{"percentual acima de 100 satura em 100", 4, 250, 0, 4},
		{"percentual zero vira mínimo 1", 20, 0, 0, 1},
		{"teto zero significa sem teto", 20, 50, 0, 10},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := WorkersFromCPUPercent(tc.cpu, tc.percent, tc.maxWorkers); got != tc.want {
				t.Fatalf("WorkersFromCPUPercent(%d, %d, %d) = %d, esperado %d",
					tc.cpu, tc.percent, tc.maxWorkers, got, tc.want)
			}
		})
	}
}

// TestWorkerPoolSize garante compatibilidade: sem worker_cpu_percent os valores fixos
// legados são mantidos; com percentual, o pool segue o cálculo por threads e o teto.
func TestWorkerPoolSize(t *testing.T) {
	legacy := validTestConfig()
	if got := legacy.WorkerPoolSize(8); got != 8 {
		t.Fatalf("sem worker_cpu_percent: pool = %d, esperado 8 (valor fixo)", got)
	}
	if got := legacy.WorkerPoolSize(0); got != 1 {
		t.Fatalf("fallback inválido deveria normalizar para 1, obtido %d", got)
	}

	var nilCfg *Config
	if got := nilCfg.WorkerPoolSize(4); got != 4 {
		t.Fatalf("config nil deveria manter o valor fixo 4, obtido %d", got)
	}

	percentual := validTestConfig()
	percentual.WorkerCPUPercent = 30
	want := WorkersFromCPUPercent(runtime.NumCPU(), 30, 0)
	if got := percentual.WorkerPoolSize(8); got != want {
		t.Fatalf("pool com 30%% das threads = %d, esperado %d (NumCPU=%d)", got, want, runtime.NumCPU())
	}
	if got := percentual.WorkerPoolSize(8); got < 1 {
		t.Fatalf("pool com percentual deve ser no mínimo 1, obtido %d", got)
	}

	percentual.MaxWorkers = 2
	if got := percentual.WorkerPoolSize(8); got < 1 || got > 2 {
		t.Fatalf("pool com teto 2 = %d, esperado entre 1 e 2", got)
	}
}

// TestWorkersFromThreadPercent cobre worker_thread_percent em cenários de poucas e muitas
// threads (4 vs 20), com e sem teto max_workers, além do arredondamento e do mínimo 1.
func TestWorkersFromThreadPercent(t *testing.T) {
	cases := []struct {
		name       string
		cpu        int
		percent    int
		maxWorkers int
		want       int
	}{
		{"4 threads 10% arredonda para baixo e respeita mínimo 1", 4, 10, 0, 1},
		{"4 threads 50%", 4, 50, 0, 2},
		{"4 threads 100%", 4, 100, 0, 4},
		{"4 threads 30% arredonda 1.2 para 1", 4, 30, 0, 1},
		{"20 threads 50%", 20, 50, 0, 10},
		{"20 threads 25%", 20, 25, 0, 5},
		{"4 threads 40% com teto 1", 4, 40, 1, 1},
		{"20 threads 50% com teto 8 (I/O externo)", 20, 50, 8, 8},
		{"20 threads 50% com teto acima do calculado", 20, 50, 20, 10},
		{"percentual zero mantém mínimo 1", 20, 0, 0, 1},
		{"cpu inválida normaliza para 1", 0, 100, 0, 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := WorkersFromThreadPercent(tc.cpu, tc.percent, tc.maxWorkers); got != tc.want {
				t.Fatalf("WorkersFromThreadPercent(%d, %d, %d) = %d, esperado %d",
					tc.cpu, tc.percent, tc.maxWorkers, got, tc.want)
			}
		})
	}

	if got, want := WorkersFromCPUPercent(20, 50, 8), WorkersFromThreadPercent(20, 50, 8); got != want {
		t.Fatalf("alias legado WorkersFromCPUPercent = %d, esperado %d", got, want)
	}
}

// TestWorkerPoolSizeWorkerThreadPercent garante que worker_thread_percent prevalece sobre o
// alias legado, que o teto max_workers é aplicado e que 0 mantém os valores fixos.
func TestWorkerPoolSizeWorkerThreadPercent(t *testing.T) {
	threads := runtime.NumCPU()

	cfg := validTestConfig()
	cfg.WorkerThreadPercent = 50
	cfg.MaxWorkers = 3
	want := WorkersFromThreadPercent(threads, 50, 3)
	if got := cfg.WorkerPoolSize(8); got != want {
		t.Fatalf("pool com worker_thread_percent=50 e teto 3 = %d, esperado %d (NumCPU=%d)", got, want, threads)
	}

	cfg.WorkerCPUPercent = 10
	if got := cfg.WorkerPoolSize(8); got != want {
		t.Fatalf("worker_thread_percent deveria prevalecer sobre worker_cpu_percent: pool = %d, esperado %d", got, want)
	}

	legado := validTestConfig()
	legado.WorkerCPUPercent = 50
	if got, wantLegado := legado.WorkerPoolSize(8), WorkersFromThreadPercent(threads, 50, 0); got != wantLegado {
		t.Fatalf("alias legado worker_cpu_percent: pool = %d, esperado %d", got, wantLegado)
	}

	fixo := validTestConfig()
	if got := fixo.WorkerPoolSize(8); got != 8 {
		t.Fatalf("sem percentual (0) o valor fixo deve ser mantido: pool = %d, esperado 8", got)
	}
	if got := fixo.EffectiveWorkerThreadPercent(); got != 0 {
		t.Fatalf("percentual efetivo = %d, esperado 0", got)
	}
}

// TestLoadWorkerThreadPercent garante que worker_thread_percent e max_workers são lidos do
// config.json e que valores negativos são normalizados para 0.
func TestLoadWorkerThreadPercent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	base := `{
	  "chatwoot_url": "https://chat.exemplo.com",
	  "chatwoot_token": "token",
	  "internal_base_url": "http://localhost:5000",
	  "internal_username": "admin",
	  "internal_password": "senha",
	  "llm_api_url": "https://api.openai.com/v1/chat/completions",
	  "llm_api_key": "chave",
	  "llm_model": "gpt-4o-mini",
	  "worker_thread_percent": %d,
	  "max_workers": %d
	}`

	if err := os.WriteFile(path, []byte(strings.Replace(
		strings.Replace(base, "%d", "25", 1), "%d", "3", 1)), 0o600); err != nil {
		t.Fatalf("falha ao preparar config temporário: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load retornou erro inesperado: %v", err)
	}
	if cfg.WorkerThreadPercent != 25 || cfg.MaxWorkers != 3 {
		t.Fatalf("worker_thread_percent/max_workers = (%d,%d), esperado (25,3)",
			cfg.WorkerThreadPercent, cfg.MaxWorkers)
	}
	if got := cfg.EffectiveWorkerThreadPercent(); got != 25 {
		t.Fatalf("percentual efetivo = %d, esperado 25", got)
	}

	if err := os.WriteFile(path, []byte(strings.Replace(
		strings.Replace(base, "%d", "-5", 1), "%d", "-1", 1)), 0o600); err != nil {
		t.Fatalf("falha ao preparar config temporário: %v", err)
	}
	negativo, err := Load(path)
	if err != nil {
		t.Fatalf("Load com valores negativos deveria normalizar: %v", err)
	}
	if negativo.WorkerThreadPercent != 0 || negativo.MaxWorkers != 0 {
		t.Fatalf("valores negativos = (%d,%d), esperado (0,0)",
			negativo.WorkerThreadPercent, negativo.MaxWorkers)
	}
}
