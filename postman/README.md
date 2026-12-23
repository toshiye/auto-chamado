# Postman — ERP Atendimentos (AutoChamados)

Arquivos desta pasta:

- `autochamados_erp.postman_collection.json`: collection v2.1 com os endpoints do ERP usados pelo
  AutoChamados (`POST /api/auth/login`, `POST /api/atendimentos`, `GET/PATCH/PUT /api/atendimentos/{id}`,
  `GET /api/atendimentos/pagina`). O body do POST é um **exemplo sanitizado** (sem dados de cliente).
- `payload_local_158754_post.json`: payload real adaptado a partir do dry-run da conversa
  `chatwootId=158754` (formato de `POST /api/atendimentos`). **Contém PII** (CNPJ, nome, descrição,
  link do Chatwoot) e por isso é ignorado pelo git (`postman/payload_local_*.json`).

## Como usar

1. Importe `autochamados_erp.postman_collection.json` no Postman.
2. Preencha as variáveis da collection:
   - `erpBaseUrl` (ex.: `https://erp.suaempresa.com.br`)
   - `erpUsuario` / `erpSenha` (credenciais do ERP)
   - `erpTicketId` (preenchido automaticamente pelo script de teste do POST quando o ERP devolve `id`)
3. Rode `POST /api/auth/login` primeiro: o cliente Go autentica por cookie de sessão
   (`internal/auth/manager.go: LoginERP` → `POST /api/auth/login` com `{"usuario","senha"}`) e valida
   que o cookie foi gravado.
4. Para o teste real, abra `POST /api/atendimentos`, troque o body pelo conteúdo de
   `payload_local_158754_post.json` e envie. Não use o exemplo sanitizado contra produção: o
   `codigoCliente`/`cnpj` de exemplo não existem no ERP.

## Contrato do payload (POST)

Definido em `internal/erp/client.go` (`TicketPayload`) e normalizado por `buildCreatePayload`:

- Campos canônicos sempre presentes; `assuntos` nunca é `null` (`{}` quando vazio).
- `clienteSemCadastro` é derivado de `codigoCliente` vazio (nunca envie `codigoCliente: ""` com
  `clienteSemCadastro: false`).
- `dataAtendimento` herda `dataChamado` quando ausente; `dataInicioEfetivo` herda `dataChamado` quando
  `horaInicioEfetivo` está preenchido; `status` default `ABERTO`.
- Toda chave de `assuntos` precisa existir em `motivos` e todo motivo selecionado precisa de uma
  entrada em `assuntos` (o ERP devolve 400/422 quando divergem).
- `atendenteResponsavel` é o ID numérico do responsável no Kanban (`GET /api/responsaveis`), enviado
  no POST e no diff do PATCH.
- `slaTimeline` usa `usuarioId`, `usuarioNome`, `inicioEm`, `fimEm` (formato `2006-01-02T15:04:05`,
  sem offset) e `horas` (float).

Diferença em relação ao payload de exemplo do dry-run: o dry-run da conversa `158754` está
`RESOLVIDO`, então `dataFinalizacao`/`horaFinalizacao` vêm preenchidos
(`2026-12-10`/`15:11`) e não `null`. Para simular um chamado em andamento, use
`"status": "EM_ANDAMENTO"` com `dataFinalizacao`/`horaFinalizacao` em `null`.

## Atualização (PATCH)

O código envia somente o diff (`buildUpdatePayload`): campos iguais são omitidos, datas/horas iguais
não são reenviadas, reabertura (sair de `RESOLVIDO` com finalização já gravada) manda
`dataFinalizacao`/`horaFinalizacao` como `null` explícito. O verbo primário é `PATCH`; em 404/405 o
cliente cai para `PUT` e, se o atendimento não existir mais, recria via `POST`.
