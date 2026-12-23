# AutoChamados — Plano de Correções e Melhorias

> Fonte única da verdade do backlog técnico. Executar **uma etapa por vez**, na ordem
> abaixo, verificando sempre com `go build ./...` e `go test ./...` ao final de cada etapa.
> Atualize a coluna **Status** ao concluir cada item.
>
> Baseline inicial (12/09/2026): `go build ./...` OK · `go test ./...` OK.
> Pacotes sem testes: `internal/sla`, `internal/storage`, `internal/auth`.

---

## 1. Diagnóstico (falhas, pontos cegos, melhorias)

### 🔴 Alta — Segurança

| # | Local | Problema | Ação |
|---|-------|----------|------|
| S1 | `internal/auth/manager.go:57` | `tls.Config{InsecureSkipVerify: true}` desabilita validação TLS para Chatwoot e ERP (risco de MITM). | Tornar configurável via `insecure_skip_verify` (default `false`). |
| S2 | `internal/api/server.go` (bind `0.0.0.0`, CORS `*`, `/api/worker/run` sem auth) | API interna dispara ciclo completo (LLM + escrita ERP) sem autenticação e com CORS aberto. | `api_bind_host` configurável + `api_token` opcional; restringir CORS quando token presente. |
| S3 | `.gitignore` | `dry_run_atendimentos_*.json` (contém CNPJ/nome/descrição) e `context_output.txt`/`go_context_output.txt` não ignorados → risco de commit de PII. | Adicionar padrões ao `.gitignore`. |

### 🟠 Média — Integridade / idempotência

| # | Local | Problema | Ação |
|---|-------|----------|------|
| I1 | `internal/erp/client.go` (`createTicket` → `return 0, nil`) | `POST /api/atendimentos` sem ID resolvido + `findTicketIDByLink` falho ⇒ registro com `ERPTicketID=0` ⇒ possível duplicata no próximo ciclo. | Deduplicar por `linkWhatsapp` antes do POST; persistir marcador "em criação". |
| I2 | `cmd/autochamados/main.go` (funil, pós-LLM) | Falhas permanentes (inclassificável / ERP / LLM) não são persistidas ⇒ reprocessa e gasta LLM todo ciclo. | Cache negativo (`Attempts`/`LastError`) no `TicketRecord` + backoff. |
| I3 | `cmd/autochamados/main.go:747` | `resolveCustomerNameFinal` devolve `"Cliente"` literal, poluindo `nomePessoaAtendida`. | Retornar string vazia (⇒ `null`/ausente). |
| I4 | `cmd/autochamados/main.go:861` | `interactionStartFallback` usa `time.Now()` quando timestamps são zero ⇒ `dataChamado` futuro/errado. | Não inventar timestamp; sinalizar ausência. |
| I5 | `internal/auth/manager.go:176` × `internal/erp/client.go:812` | Re-autenticação ERP em dois lugares (transport e `executeWithSessionRetry`) ⇒ login duplicado. | Consolidar em um único ponto. |

### 🟡 Baixa — Robustez / performance / manutenção

| # | Local | Problema | Ação |
|---|-------|----------|------|
| R1 | `cmd/autochamados/main.go:522` | `context.Background()` no lote LLM: sem timeout/cancelamento via SIGTERM. | Contexto com deadline + cancelamento por sinal. |
| R2 | `internal/erp/client.go`, `internal/chatwoot/client.go` | Sem retry para erros de rede transitórios (só reauth em 401). | Retry com backoff exponencial limitado. |
| R3 | `internal/auth/manager.go` (`LoginERP`) | Aceita `200` sem validar cookie/body de sessão. | Validar estabelecimento da sessão. |
| R4 | `internal/sla`, `internal/storage`, `internal/auth` | Sem testes — lógica crítica (SLA) não coberta. | Criar testes. |
| R5 | `internal/chatwoot/client.go` (fallback de CNPJ / org map) | N+1: `FetchMessages` por conversa histórica; members por time; sem filtro server-side na listagem global. | Limitar/otimizar; avaliar filtro de data server-side. |
| R6 | `.clinerules`/`config.go` | Timeouts, TLS, bind e IDs de bot só via env/constantes. | Expor em `Config` + `config.example.json`. |
| R7 | `cmd/autochamados/main.go` (dry-run) | Dry-run chama LLM para toda conversa (consome tokens reais). | Documentar e permitir `dry-run` sem LLM (cache). |

---

## 2. Backlog em etapas (executar uma a uma)

| Etapa | Arquivo alvo | Ação | Aceite | Status |
|-------|--------------|------|--------|--------|
| E0 | `PLANO_DE_CORRECOES.md`, `.clinerules` | Criar este plano e referenciá-lo nas regras. | Plano versionado e citado. | ✅ concluído |
| E1 | `.gitignore` | Ignorar dry-run e contextos (S3). | Sem PII versionável. | ✅ concluído |
| E2 | `internal/config/config.go` + `config.example.json` | `insecure_skip_verify`, `api_bind_host`, `api_token`, `http_timeout_seconds`, `bot_agent_ids` (S1, S2, R6). | `go test ./internal/config`. | ✅ concluído |
| E3 | `internal/auth/manager.go` | TLS condicionado à config; validar login; consolidar reauth (S1, I5, R3). | `go build` + teste novo. | ✅ concluído |
| E4 | `internal/api/server.go` | Bind configurável; token opcional em `/api/worker/run`; CORS restrito (S2). | `go test ./internal/api`. | ✅ concluído |
| E5 | `internal/erp/client.go` | Idempotência de criação + retry de rede (I1, R2). | `go test ./internal/erp`. | ✅ concluído |
| E6 | `internal/storage/badger.go` | `Attempts`/`LastError` no `TicketRecord` (I2). | `go build` + teste novo. | ✅ concluído |
| E7 | `cmd/autochamados/main.go` | Cache negativo; nome vazio; timestamp correto; ctx com timeout (I2, I3, I4, R1). | `go test ./cmd/...`. | ✅ concluído |
| E8 | `internal/llm/worker.go` | Propagar `ctx`/timeout e marcar falha persistente (R1, I2). | `go test ./internal/llm`. | ✅ concluído |
| E9 | `internal/sla/engine.go` | Ajustes finos de timestamps/finalização + `engine_test.go` (R4). | `go test ./internal/sla`. | ✅ concluído |
| E10 | `internal/chatwoot/client.go` | Retry de rede + reduzir N+1 (R2, R5). | `go test ./internal/chatwoot`. | ✅ concluído |
| E11 | `internal/auth/manager_test.go`, `internal/storage/badger_test.go` | Cobrir o que falta (R4). | `go test ./...` verde. | ✅ concluído |
| E12 | `internal/erp/client.go`, `internal/erp/responsavel.go` | `atendenteResponsavel` no payload + `GET /api/responsaveis` + resolução segura com fallback + PATCH retryável. | `go test ./internal/erp`. | ✅ concluído |
| E13 | `internal/erp/client.go` | PATCH como verbo primário de atualização com fallback PUT/POST. | `go test ./internal/erp`. | ✅ concluído |
| E14 | `cmd/autochamados/main.go`, `internal/config/config.go`, `internal/storage/badger.go` | Funil de cenários (POST_NOVO/PATCH_*), dry-run com `decisao`, `dataAtendimento`, `AtendenteResponsavelID` e `default_responsavel_id`. | `go test ./cmd/...`. | ✅ concluído |
| E15 | `internal/sla/engine.go` | Marcos de conversa outbound (`ChamadoAt`/`InicioEfetivoAt`). | `go test ./internal/sla`. | ✅ concluído |
| E16 | `internal/lock/lock.go`, `internal/statefile/state.go`, `cmd/autochamados/main.go` | Lock entre processos, checkpoint incremental separado, alerta não-bloqueante e modos `--corrigir-dono`/`--pontual`/`--retroativo`. | `go test ./...`. | ✅ concluído |
| E17 | `internal/config/config.go`, `config.example.json`, `.gitignore`, `PLANO_DE_CORRECOES.md`, `.clinerules` | `default_responsavel_id`, `state_dir`/`lock_dir`/`logs_dir`, docs e ignores. | `go build` + `go test ./...`. | ✅ concluído |
| E18 | `internal/sla/resolution.go`, `internal/sla/engine.go`, `internal/erp/responsavel.go`, `internal/storage/cache.go`, `cmd/autochamados/main.go` | Precisão temporal por resolução, governança de dono, cache persistente de CNPJ/responsável e limpeza de finalização em reabertura. | `go build ./...` + `go test ./...`. | ✅ concluído |
| E19 | `internal/chatwoot/client.go` | Teto da janela na listagem de conversas (`last_activity_at` em `[Start, End]`; atividade após `End` ignorada sem parar a paginação). | `go test ./internal/chatwoot`. | ✅ concluído |
| E20 | `internal/erp/client.go` | Teto da janela na varredura paginada (`isWithinWindow` antes de indexar/excluir; item após `endDate` vai para `OutsideWindow`). | `go test ./internal/erp`. | ✅ concluído |

### 2.1 Detalhes do E10
- `getJSON` agora separa falha transitória de definitiva (`httpStatusError`, `permanentGetError`, `json.SyntaxError`/`UnmarshalTypeError`, `context.Canceled`): repete até 3 vezes com backoff exponencial (250ms/500ms) apenas em `429/500/502/503/504` e erros de rede/corpo truncado. `4xx`, JSON inválido e URL inválida falham na primeira tentativa.
- `doGetJSON` lê o corpo com `io.LimitReader` (8 MiB) e só decodifica em respostas 2xx, evitando `target` parcialmente preenchido antes de um retry.
- `FetchOrganizationMap`: `team_members` é buscado com concorrência limitada (`teamMembersConcurrency = 4`) e montado em ordem determinística — elimina o N+1 serial de times.
- `FetchContactHistory`: mensagens por conversa são buscadas em lotes de `historyFetchConcurrency = 4`, preservando o corte antecipado por `maxHistoryMessages` e a ordem "mais recente primeiro".
- Testes novos em `client_test.go`: retry/backoff, não-retry em 4xx, esgotamento de tentativas, tabela de `isRetryableGetError`, membros de times em paralelo e histórico em lotes ordenados.

### 2.2 Detalhes do E11
- `internal/auth/manager_test.go` (10 testes): token permanente vs. sessão Devise em Base64, injeção de `api_access_token`/`Authorization` e dos headers Devise, rotação de sessão via headers de resposta, `insecure_skip_verify` aplicado (ou não) aos transports de Chatwoot/ERP com `MinVersion` TLS 1.2, e `LoginERP` nos cenários sucesso (POST `/api/auth/login` + cookie), 200 sem cookie, HTTP 401 e ERP inacessível.
- `internal/storage/badger_test.go` (5 testes): round-trip de `SyncState` e de `TicketRecord` (incluindo `Attempts`/`LastError`/`Assuntos`/`SLATimeline`/`SyncedAt`), manutenção do índice reverso ERP (troca de ID remove o índice antigo), `DeleteTicketMapping` idempotente e `ListTicketsByPeriod` filtrando por timeline vs. `SyncedAt`.
- Banco de teste sempre em `t.TempDir()` com `Close()` garantido em `t.Cleanup`.

---

## 3. Decisões de projeto

- **Dry-run consome LLM por design** (gera relatório completo de classificação); será
  mantido, mas documentado e com opção futura de pular a LLM usando cache.
- **Não regredir** os contratos já garantidos na seção 3 do `.clinerules` (CNPJ com
  fallback histórico, diff-based PUT, funil de 3 camadas, higiene de payload/link).
- **Regra de escopo:** cada etapa altera um único arquivo-fonte (exceção: E2 sincroniza
  `config.example.json` com `Config`). Verificar com `go build ./...` + `go test ./...`.

---

## 4. Notas de reconciliação (execução)

- **Detecção de encerramento/inatividade (item do `.clinerules`, ex-bloqueio da E8):** já vive
  em dois pontos, não em `cmd/autochamados/main.go`:
  1. `internal/llm/sanitizer.go` — `closurePattern`/`inactivityPattern` em `AnalyzeDemand`
     (cobre "conversa encerrada", "resolvido/fechado", `conversation was resolved`,
     pesquisa de satisfação, inatividade, sem resposta etc.).
  2. `internal/sla/engine.go` — `isClosedStatus` (status `resolved`/`closed`, case-insensitive)
     define `ClosedAt`/`FinalizadoAt`.
  Nenhuma alteração pendente; coberto por `internal/sla/engine_test.go` e
  `internal/llm/worker_test.go`.
- **E7/I4:** a ausência de marcos temporais agora vira string vazia no payload
  (`formatDayOrEmpty`/`formatClockOrEmpty`), nunca `time.Now()`.

### 2.3 Detalhes do E12..E17
- **E12:** `TicketPayload.AtendenteResponsavel *int` (`atendenteResponsavel`) e
  `Responsavel{ID,Nome,Usuario}`; `FetchResponsaveis` (`GET /api/responsaveis`, tolerante a
  envelopes e a 404/405) e `ResolveResponsavelID` (match exato normalizado por Nome → Usuario
  → token único por primeiro nome/Usuario; ambiguidade não adivinha; fallback via
  `default_responsavel_id`). `PATCH` passou a ser retryável em erro de rede transitório.
- **E13:** `updateTicket` delega a `patchOrPutTicket`: PATCH primeiro; 404/405 → PUT; 404 no PUT
  → `POST` (recria). Diff seletivo (`buildUpdatePayload`) envia `atendenteResponsavel` apenas
  quando muda.
- **E14:** cenários `POST_NOVO`, `PATCH_SOMENTE_TIMELINE`, `PATCH_EM_ANDAMENTO`
  (`PATCH_CORRECAO_DONO`) contabilizados em `cycleStats` e expostos em `dryRunEntry.Decisao`.
  Dry-run passou a ler o BadgerDB (somente leitura) para refletir o cenário real.
  `dataAtendimento` usa o marco de abertura da interação (`chamadoAt`), com fallback para
  criação/primeira resposta — cobrindo conversas outbound.
  `TicketRecord.AtendenteResponsavelID` guarda o último responsável enviado.
- **E15:** conversas outbound (primeira mensagem não-sistema é do atendente) ancoram
  `ChamadoAt` na primeira resposta (`openingFallback` deixa de usar a criação do Chatwoot
  quando não há gatilho do cliente); `resolveInteractionWindow` prefere `ChamadoAt` do motor
  de SLA.
- **E16:** `internal/lock` (lockfile `O_CREATE|O_EXCL` com remoção de lock abandonado > 6h);
  `internal/statefile` (checkpoint incremental atômico em `state_dir/auto_checkpoint.json`,
  separado do BadgerDB e não movido por execuções manuais); falha de ciclo gera
  `[ALERTA FALHA]` e registro não-bloqueante em `logs_dir/falhas.log`; flags `--corrigir-dono`,
  `--pontual` e `--retroativo`.
- **E17:** `config.example.json`, `.gitignore` (`data/state/`, `data/locks/`, `logs/`) e
  `.clinerules` sincronizados.
- **E18:**
  - `internal/sla/resolution.go`: `ExtractResolutionInfo` identifica eventos de resolução/reabertura
    (texto do sistema ou status), escolhe como verdade a última resolução e marca `EndsReopened`
    quando ela é seguida de reabertura.
  - `internal/sla/engine.go`: corte temporal em `ts.ClosedAt` (`lateCutoff`) descarta mensagens
    posteriores à resolução; `EndsReopened` retorna sem finalização efetiva; precedência do
    resolvedor em `FinalAgentID/Name`.
  - `internal/erp/responsavel.go`: `MatchResponsavel` por tiers (`exact` → `approx` → `ambiguous`
    → `none`) sem adivinhar em empate; `ResponsavelCacheKey` normalizada.
  - `internal/storage/cache.go`: helpers `cache:cnpj:<contact_id>` e `cache:resp:<chave>` com
    validação de CNPJ 14 dígitos e `UpdatedAt`.
  - `cmd/autochamados/main.go`: `effectiveERPStatus` (reabertura derruba `RESOLVIDO`),
    `dataFinalizacao` preferindo `FinalizadoAt`/`ClosedAt` e ignorando `LastActivityAt` em
    reabertura, cache de CNPJ (memória → BadgerDB → histórico, sem persistir em dry-run),
    `decoratedDescricao` idempotente com `stripGeneratedBlocks`, flags de governança de dono e
    `ignoreFlagInRecord` apenas para registros já presentes no ERP.
  - `internal/erp/client.go`: `nullableString` emite `null` explícito para limpar
    `dataFinalizacao`/`horaFinalizacao` no PATCH/PUT quando a conversa reabre.
  - Testes: `internal/sla/resolution_test.go`, `internal/erp/responsavel_match_test.go`,
    `internal/erp/finalizacao_test.go`, `internal/storage/cache_test.go`,
    `cmd/autochamados/governance_test.go`.

### 2.4 Detalhes do E19..E20
- **E19 (Chatwoot — teto da janela):** `FetchConversationsContextWithStats` filtra a
  conversa apenas por `last_activity_at` (fallback `updated_at` → `created_at`) em
  `[window.Start, window.End]`. Atividade posterior a `window.End` (ex.: conversa reaberta
  em dezembro numa janela de outubro) é ignorada sem interromper a paginação, que segue
  descendo até o piso `window.Start`. O filtro anterior usava `created_at <= End`, deixando
  passar conversas criadas no período e reabertas depois. Testes:
  `TestFetchConversationsIgnoresActivityAfterWindowEnd` e
  `TestFetchConversationsExcludesReopenedConversationAfterWindowEnd` (`client_test.go`).
- **E20 (ERP — teto da janela):** `SyncAndCleanRange` aplica `isWithinWindow(item.DataChamado,
  startDate, endDate)` antes de qualquer indexação/limpeza. Itens mais recentes que `endDate`
  (topo da listagem decrescente) ou com data ausente são contados em `OutsideWindow` e
  ignorados — sem `indexExistingTicket` e sem exclusão —, enquanto a paginação continua até
  `dataChamado < startDate`. A checagem interna do ramo `linkWhatsapp == ""` ficou redundante
  e foi removida. Teste: `TestSyncAndCleanRangeRespectsWindowCeiling` (`sync_window_test.go`).


