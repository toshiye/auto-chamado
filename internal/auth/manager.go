package auth

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"

	"autochamados/internal/config"
)

type deviseSession struct {
	AccessToken string `json:"access-token"`
	Client      string `json:"client"`
	UID         string `json:"uid"`
	Expiry      string `json:"expiry"`
}

// Manager centraliza os clientes HTTP autenticados e a renovação automática de sessão.
type Manager struct {
	cfg            *config.Config
	ChatwootClient *http.Client
	ERPClient      *http.Client

	mu      sync.RWMutex
	session *deviseSession
}

// NewManager inicializa os clientes HTTP do Chatwoot e do ERP com suporte a renovação automática.
func NewManager(cfg *config.Config) (*Manager, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("falha ao criar cookiejar: %w", err)
	}

	m := &Manager{
		cfg: cfg,
	}

	// Tenta decodificar o token caso seja o formato Base64 do Devise Token Auth;
	// se falhar, trata diretamente como api_access_token permanente do perfil.
	if decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cfg.ChatwootToken)); err == nil {
		var s deviseSession
		if err := json.Unmarshal(decoded, &s); err == nil && s.AccessToken != "" && s.Client != "" {
			m.session = &s
		}
	}

	if cfg.InsecureSkipVerify {
		log.Println("[AVISO] insecure_skip_verify=true: a validação TLS está DESABILITADA para Chatwoot/ERP.")
	}

	baseTransport := &http.Transport{
		// A validação TLS fica habilitada por padrão; InsecureSkipVerify só é
		// ligado quando o operador opta explicitamente em config.json.
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: cfg.InsecureSkipVerify},
		ForceAttemptHTTP2: true,
	}

	timeout := cfg.HTTPTimeout()

	m.ChatwootClient = &http.Client{
		Timeout:   timeout,
		Transport: &chatwootTransport{manager: m, base: baseTransport},
	}

	// A renovação de sessão do ERP é centralizada em erp.Client.executeWithSessionRetry
	// (que enxerga o corpo para detectar redirect de login). O transport é pass-through
	// para evitar duplo login.
	m.ERPClient = &http.Client{
		Timeout:   timeout,
		Jar:       jar,
		Transport: baseTransport,
	}

	return m, nil
}

// LoginERP autentica no sistema interno e armazena o cookie de sessão no CookieJar.
func (m *Manager) LoginERP() error {
	payload := map[string]string{
		"usuario": m.cfg.InternalUsername,
		"senha":   m.cfg.InternalPassword,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("%s/api/auth/login", strings.TrimRight(m.cfg.InternalBaseURL, "/"))
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewBuffer(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.ERPClient.Do(req)
	if err != nil {
		return fmt.Errorf("erro de conexão no login do ERP: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("falha no login ERP (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(out)))
	}

	// Valida que a sessão foi realmente estabelecida: sem cookie no CookieJar,
	// as próximas chamadas seriam redirecionadas ao login silenciosamente.
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("URL de login ERP inválida (%q): %w", endpoint, err)
	}
	if m.ERPClient.Jar == nil || len(m.ERPClient.Jar.Cookies(parsed)) == 0 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("login ERP (HTTP %d) não estabeleceu sessão (nenhum cookie recebido): %s",
			resp.StatusCode, strings.TrimSpace(string(snippet)))
	}

	return nil
}

// chatwootTransport injeta o api_access_token (ou headers Devise) e captura renovações nos headers de resposta.
type chatwootTransport struct {
	manager *Manager
	base    http.RoundTripper
}

func (t *chatwootTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	token := strings.TrimSpace(t.manager.cfg.ChatwootToken)

	t.manager.mu.RLock()
	sess := t.manager.session
	t.manager.mu.RUnlock()

	if sess != nil {
		cloned.Header.Set("access-token", sess.AccessToken)
		cloned.Header.Set("client", sess.Client)
		cloned.Header.Set("uid", sess.UID)
		cloned.Header.Set("token-type", "Bearer")
	} else if token != "" {
		cloned.Header.Set("api_access_token", token)
		cloned.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := t.base.RoundTrip(cloned)
	if err != nil {
		return nil, err
	}

	// Se o servidor emitir um novo access-token nos cabeçalhos (rotação de sessão), atualiza em memória.
	if newToken := resp.Header.Get("access-token"); newToken != "" {
		t.manager.mu.Lock()
		if t.manager.session != nil {
			t.manager.session.AccessToken = newToken
			if c := resp.Header.Get("client"); c != "" {
				t.manager.session.Client = c
			}
			if exp := resp.Header.Get("expiry"); exp != "" {
				t.manager.session.Expiry = exp
			}
		}
		t.manager.mu.Unlock()
	}

	return resp, nil
}

// A renovação de sessão do ERP deixou de ser feita no transport para evitar login
// duplicado: agora é centralizada em erp.Client.executeWithSessionRetry, que detecta
// 401/HTML-redirect e renova a autenticação em um único ponto.
