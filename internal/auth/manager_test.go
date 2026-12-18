package auth

import (
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"autochamados/internal/config"
)

// newTestManager inicializa o Manager com clientes HTTP reais (sem rede externa).
func newTestManager(t *testing.T, cfg *config.Config) *Manager {
	t.Helper()

	manager, err := NewManager(cfg)
	if err != nil {
		t.Fatalf("NewManager retornou erro inesperado: %v", err)
	}

	return manager
}

// deviseToken empacota uma sessão Devise em Base64, formato aceito em chatwoot_token.
func deviseToken(t *testing.T, session deviseSession) string {
	t.Helper()

	raw, err := json.Marshal(session)
	if err != nil {
		t.Fatalf("falha ao serializar a sessão de teste: %v", err)
	}

	return base64.StdEncoding.EncodeToString(raw)
}

func TestNewManagerWithAPIToken(t *testing.T) {
	manager := newTestManager(t, &config.Config{
		ChatwootToken:      "token-permanente",
		HTTPTimeoutSeconds: 7,
	})

	if manager.ChatwootClient == nil || manager.ERPClient == nil {
		t.Fatal("NewManager deveria inicializar os clientes HTTP")
	}
	if got, want := manager.ChatwootClient.Timeout, 7*time.Second; got != want {
		t.Fatalf("timeout do Chatwoot = %v, esperado %v", got, want)
	}
	if got, want := manager.ERPClient.Timeout, 7*time.Second; got != want {
		t.Fatalf("timeout do ERP = %v, esperado %v", got, want)
	}
	if manager.ERPClient.Jar == nil {
		t.Fatal("ERPClient deveria manter cookiejar para a sessão do ERP")
	}

	manager.mu.RLock()
	defer manager.mu.RUnlock()
	if manager.session != nil {
		t.Fatalf("token simples não deveria virar sessão Devise: %+v", manager.session)
	}
}

func TestNewManagerWithDeviseSessionToken(t *testing.T) {
	token := deviseToken(t, deviseSession{
		AccessToken: "access-1",
		Client:      "client-1",
		UID:         "bot@example.com",
		Expiry:      "1893456000",
	})

	manager := newTestManager(t, &config.Config{ChatwootToken: token})

	manager.mu.RLock()
	session := manager.session
	manager.mu.RUnlock()

	if session == nil {
		t.Fatal("token Base64 com sessão Devise deveria popular manager.session")
	}
	if session.AccessToken != "access-1" || session.Client != "client-1" || session.UID != "bot@example.com" {
		t.Fatalf("sessão decodificada = %+v", *session)
	}
}

func TestChatwootTransportInjectsAPIToken(t *testing.T) {
	var apiToken, authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiToken = r.Header.Get("api_access_token")
		authorization = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	manager := newTestManager(t, &config.Config{ChatwootToken: "token-permanente"})

	resp, err := manager.ChatwootClient.Get(server.URL + "/api/v1/profile")
	if err != nil {
		t.Fatalf("requisição autenticada falhou: %v", err)
	}
	defer resp.Body.Close()

	if apiToken != "token-permanente" {
		t.Fatalf("api_access_token = %q, esperado %q", apiToken, "token-permanente")
	}
	if authorization != "Bearer token-permanente" {
		t.Fatalf("Authorization = %q, esperado %q", authorization, "Bearer token-permanente")
	}
}

func TestChatwootTransportInjectsDeviseHeaders(t *testing.T) {
	var accessToken, client, uid, tokenType string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accessToken = r.Header.Get("access-token")
		client = r.Header.Get("client")
		uid = r.Header.Get("uid")
		tokenType = r.Header.Get("token-type")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	token := deviseToken(t, deviseSession{AccessToken: "access-1", Client: "client-1", UID: "bot@example.com"})
	manager := newTestManager(t, &config.Config{ChatwootToken: token})

	resp, err := manager.ChatwootClient.Get(server.URL + "/api/v1/profile")
	if err != nil {
		t.Fatalf("requisição autenticada falhou: %v", err)
	}
	defer resp.Body.Close()

	if accessToken != "access-1" || client != "client-1" || uid != "bot@example.com" || tokenType != "Bearer" {
		t.Fatalf("headers Devise = access-token=%q client=%q uid=%q token-type=%q",
			accessToken, client, uid, tokenType)
	}
}

func TestChatwootTransportRotatesSession(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("access-token", "access-2")
		w.Header().Set("client", "client-2")
		w.Header().Set("expiry", "1899999999")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	token := deviseToken(t, deviseSession{AccessToken: "access-1", Client: "client-1", UID: "bot@example.com"})
	manager := newTestManager(t, &config.Config{ChatwootToken: token})

	resp, err := manager.ChatwootClient.Get(server.URL + "/api/v1/profile")
	if err != nil {
		t.Fatalf("requisição autenticada falhou: %v", err)
	}
	defer resp.Body.Close()

	manager.mu.RLock()
	session := manager.session
	manager.mu.RUnlock()

	if session == nil {
		t.Fatal("sessão deveria permanecer em memória")
	}
	if session.AccessToken != "access-2" || session.Client != "client-2" || session.Expiry != "1899999999" {
		t.Fatalf("sessão não foi rotacionada: %+v", *session)
	}
}

func TestInsecureSkipVerifyAppliedToTransports(t *testing.T) {
	tests := []struct {
		name     string
		insecure bool
	}{
		{name: "padrão valida TLS", insecure: false},
		{name: "opt-in desabilita validação", insecure: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manager := newTestManager(t, &config.Config{
				ChatwootToken:      "token-permanente",
				InsecureSkipVerify: tc.insecure,
			})

			chatwootTransport, ok := manager.ChatwootClient.Transport.(*chatwootTransport)
			if !ok {
				t.Fatalf("transporte do Chatwoot = %T, esperado *chatwootTransport", manager.ChatwootClient.Transport)
			}
			base, ok := chatwootTransport.base.(*http.Transport)
			if !ok || base.TLSClientConfig == nil {
				t.Fatalf("transporte base do Chatwoot = %T, esperado *http.Transport com TLSClientConfig", chatwootTransport.base)
			}

			erpBase, ok := manager.ERPClient.Transport.(*http.Transport)
			if !ok || erpBase.TLSClientConfig == nil {
				t.Fatalf("transporte do ERP = %T, esperado *http.Transport com TLSClientConfig", manager.ERPClient.Transport)
			}

			for label, tlsCfg := range map[string]*tls.Config{"chatwoot": base.TLSClientConfig, "erp": erpBase.TLSClientConfig} {
				if tlsCfg.InsecureSkipVerify != tc.insecure {
					t.Fatalf("%s InsecureSkipVerify = %v, esperado %v", label, tlsCfg.InsecureSkipVerify, tc.insecure)
				}
				if tlsCfg.MinVersion != tls.VersionTLS12 {
					t.Fatalf("%s MinVersion = %d, esperado TLS 1.2", label, tlsCfg.MinVersion)
				}
			}
		})
	}
}

func TestLoginERPSuccess(t *testing.T) {
	var payload map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("método = %s, esperado POST", r.Method)
		}
		if r.URL.Path != "/api/auth/login" {
			t.Errorf("path = %s, esperado /api/auth/login", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("payload de login inválido: %v", err)
		}
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "abc", Path: "/"})
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	manager := newTestManager(t, &config.Config{
		InternalBaseURL:  server.URL + "/",
		InternalUsername: "bot",
		InternalPassword: "segredo",
	})

	if err := manager.LoginERP(); err != nil {
		t.Fatalf("LoginERP retornou erro inesperado: %v", err)
	}
	if payload["usuario"] != "bot" || payload["senha"] != "segredo" {
		t.Fatalf("payload de login = %v, esperado usuario/senha configurados", payload)
	}
}

func TestLoginERPWithoutSessionCookie(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("sem sessão")); err != nil {
			t.Errorf("falha ao escrever resposta: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	manager := newTestManager(t, &config.Config{
		InternalBaseURL:  server.URL,
		InternalUsername: "bot",
		InternalPassword: "segredo",
	})

	err := manager.LoginERP()
	if err == nil {
		t.Fatal("LoginERP deveria falhar quando nenhum cookie de sessão é recebido")
	}
	for _, fragment := range []string{"não estabeleceu sessão", "sem sessão"} {
		if !strings.Contains(err.Error(), fragment) {
			t.Fatalf("erro %q deveria conter %q", err.Error(), fragment)
		}
	}
}

func TestLoginERPHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "credenciais inválidas", http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)

	manager := newTestManager(t, &config.Config{
		InternalBaseURL:  server.URL,
		InternalUsername: "bot",
		InternalPassword: "errada",
	})

	err := manager.LoginERP()
	if err == nil {
		t.Fatal("LoginERP deveria falhar em HTTP 401")
	}
	for _, fragment := range []string{"falha no login ERP (HTTP 401)", "credenciais inválidas"} {
		if !strings.Contains(err.Error(), fragment) {
			t.Fatalf("erro %q deveria conter %q", err.Error(), fragment)
		}
	}
}

func TestLoginERPConnectionError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	serverURL := server.URL
	server.Close()

	manager := newTestManager(t, &config.Config{
		InternalBaseURL:  serverURL,
		InternalUsername: "bot",
		InternalPassword: "segredo",
	})

	err := manager.LoginERP()
	if err == nil {
		t.Fatal("LoginERP deveria falhar quando o ERP está inacessível")
	}
	if !strings.Contains(err.Error(), "erro de conexão no login do ERP") {
		t.Fatalf("erro %q deveria indicar falha de conexão", err.Error())
	}
}
