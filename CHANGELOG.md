# Changelog

Formato por fase do roadmap (`codex-pool-roadmap.md`, local). Datas em UTC.

## 2026-12-18 — Antigravity: o CLI passa a listar o catálogo do pool (gateway mode) e par 1.6.0

O `agy` configurado pelo pool mostrava modelos que as contas não têm e não
via os novos. O setup o colocava em Gemini API key mode, em que o CLI lista
os próprios modelos embutidos e nunca pergunta ao pool. Agora o setup o coloca
em gateway mode, e o pool responde a esse cliente com o seu catálogo
Antigravity.
[docs/antigravity-client-parity.md](docs/antigravity-client-parity.md)
descreve os dois modos.

### Cliente (`agy`)
- O setup exporta `AGY_LLM_GATEWAY_URL`, `AGY_LLM_GATEWAY_API_KEY` e
  `AGY_LLM_GATEWAY_HEADERS` (`X-Pool-Client: antigravity`) em todos os caminhos:
  `agy-pool`, o comando do Windows e os scripts bash e PowerShell. A chave do
  pool vai como Bearer token.
- Com `modelProvider` em `settings.json` e sem `GEMINI_API_KEY`, o `agy` 1.6.0
  recusa iniciar mesmo em gateway mode, e `--settings` faz merge sobre o
  `settings.json` em vez de substituí-lo. Os setups gravam `modelProvider: null`
  no `settings.json` (o setup antigo gravava `"gemini"`), e o `agy-pool` passa o
  mesmo valor por `--settings`.
- Quem já usava o setup antigo roda o comando da página Setup de novo para
  migrar. Até lá o `agy-pool` fica em API key mode, que o pool continua
  aceitando.

### Pool
- `/v1beta/models` com `X-Pool-Client: antigravity` devolve só o catálogo
  Antigravity: os `recommended` primeiro, depois os modelos Gemini, depois os
  Claude. O `agy` usa o primeiro da lista como default. Sem o header a resposta
  não muda.
- Um modelo desse catálogo, em pedido com o header, vai para as contas
  Antigravity mesmo quando o nome pertence a outro provider (`claude-opus-5-5`
  iria para o provider Claude pelo nome).
- `Authorization: Bearer <chave gemini do pool>` agora autentica como
  `gemini_api_key`, além de `x-goog-api-key` e `?key=`.

### Identidade
- O par fixado de versão e changelist do CLI passa a ser `1.6.0` / `1046865824`,
  lidos do binário da publicação do manifest. A comparação de tráfego com o CLI
  1.6.0 (passo 3 do procedimento de troca de versão) ainda não foi refeita.

## 2026-12-08 — Antigravity: paridade com o CLI 1.5.26 e estado de sessão persistente

Uma captura do CLI oficial (`agy` 1.5.26) mostrou onde o tráfego do pool para
o Cloud Code Assist ainda era diferente do tráfego do CLI.
[docs/antigravity-client-parity.md](docs/antigravity-client-parity.md)
descreve o resultado e o procedimento para trocar de versão.

### Identidade e conexão
- O par fixado de versão e changelist do CLI passa a ser `1.5.26` /
  `1038183979`. O changelist sai do próprio binário
  (`changelist N with baseline N`).
- Cada conta usa a própria conexão em **HTTP/1.1**. O CLI só oferece
  `http/1.1` no ALPN para os hosts da API; o pool negociava HTTP/2. O clone do
  transporte agora fixa `Transport.Protocols`, que antes deixava o HTTP/2
  passar mesmo com o ALPN restrito.
- O build passa para o Go **1.27.4**. Com ele, o ClientHello TLS do pool fica
  igual ao do CLI (o 1.26 não oferece as assinaturas ML-DSA). A 1.27.4, e não
  a 1.27.1, por causa dos alertas do govulncheck na biblioteca padrão.

### Requisições
- `requestId` e os labels `last_step_index` / `request_id` seguem a contagem de
  passos da trajetória do CLI: um passo por item de `contents`, um por
  `functionResponse` nas respostas de ferramenta, e mais um a cada nova
  tentativa do mesmo turno.
- Respostas de ferramenta vão para o upstream como `role: "model"`, como o CLI
  envia. O histórico guardado para o replay de assinaturas não muda.
- Quando uma conta começa uma sessão, o pool repete as chamadas que o CLI faz
  ao abrir (`userinfo`, `loadCodeAssist`, `fetchUserInfo`,
  `fetchAdminControls`, `listExperiments`, `fetchConfig` e as de cota e
  modelos), na mesma ordem. A sessão começa no primeiro uso da conta, depois de
  30 min parada ou a cada 6 h de uso contínuo. Falha nessas chamadas não
  bloqueia a geração. `ANTIGRAVITY_SESSION_BOOT=false` desliga.
- Novas variáveis: `ANTIGRAVITY_CLIENT_CL` (junto com
  `ANTIGRAVITY_CLIENT_VERSION`), `ANTIGRAVITY_SESSION_BOOT`,
  `UPSTREAM_ANTIGRAVITY_AICODE_BASE` e `UPSTREAM_GOOGLE_USERINFO_URL`.

### Estado entre reinícios
- Pins de conversa, o último uso de cada conta e o cache de
  `writeTrajectoryAcls` ficam em `<PROXY_DB_PATH>.session-state.json`. O
  arquivo é gravado a cada 30 s quando algo muda e uma última vez no
  desligamento. Um reinício não troca mais a conta de uma conversa em
  andamento.
- No carregamento, saem as entradas vencidas, com data no futuro ou de contas
  removidas, mortas ou desativadas. Os pins passam pelos mesmos limites de cota
  de um pin novo.

### Limite de pins por principal
- Com o limite de 128 pins cheio, a conversa nova não é mais recusada com
  `429 conversation_pin_quota_exceeded`. Sai o pin usado há mais tempo do
  **mesmo** principal. O `agy` abre uma conversa (dois pins) para cada título,
  monitor e subagente, e um principal ativo chegava ao limite em poucas horas;
  o CLI mostrava o 429 como "model unavailable". Pins de outros principais
  nunca saem, e os limites de tamanho e de capacidade total continuam
  recusando.

### Fora do escopo
- A telemetria do CLI (`play.googleapis.com/log`) não é reproduzida. Ela usa o
  token OAuth da conta e schemas internos, e telemetria falsa e incoerente
  seria pior do que nenhuma.

## 2026-12-05 — Z.ai: login OAuth com Project Access Token

O Z.ai removeu o "Copy Secret" das chaves de API (ZCode v4). O login OAuth do
codex-pool dependia dele para gravar a chave da conta e parou de funcionar.

### Mudança de credencial
- **Contas por login (`auth_type: "oauth_pat"`)**: o arquivo guarda só o token
  OAuth do Z.ai (`zai_access_token`) e onde fica a chave `codex-pool`
  (`organization_id`, `project_id`, `api_key_id`). O tráfego usa um
  **Project Access Token (PAT)** curto, emitido a partir do token OAuth
  (JWT de negócio → projeto pessoal → chave `codex-pool` → PAT). PAT e JWT de
  negócio ficam **só em memória** e nunca vão para o arquivo nem para a UI.
- O PAT é renovado 120 s antes de expirar; um 401 do modelo descarta o PAT,
  emite outro e repete a requisição uma vez. Token OAuth recusado marca a conta
  como "re-login necessário" e ela sai do roteamento sem ficar tentando.
- O fluxo de init aceita `server_time` (relógio do servidor) e não exige mais
  o eco de `poll_token`; fluxo expirado (código 3004) vira "Z.ai login expired;
  start a new login".

### Impacto em contas existentes
- **Contas OAuth antigas (`auth_type: "oauth"` com `api_key`)** continuam
  funcionando como antes, com a chave copiada. Fazer **Relogin** uma vez (botão
  na página de contas, mesma conta Z.ai) converte o arquivo para `oauth_pat`,
  apaga `api_key`, `business_token` e `zcode_jwt` e mantém rótulo e ajustes.
- Fazer login de novo com a mesma conta Z.ai atualiza o registro existente em
  vez de duplicar.
- **Chaves manuais** são classificadas pela cota do Coding Plan
  (`/api/monitor/usage/quota/limit`): chave de plano grava o nível
  (`plan_level`); chave pay-as-you-go é **recusada**. Se a cota não responder,
  vale a checagem antiga com uma chamada de modelo.

### Uso e modelos
- O uso das contas Z.ai passa a vir da cota real: janela de 5 h
  (`TOKENS_LIMIT`/`CREDIT_LIMIT`, unit=3) na primária e semanal (unit=6) na
  secundária, quando o Z.ai informa. A cota mensal de ferramentas
  (`TIME_LIMIT`) não afeta o roteamento. Falha da cota não aposenta a conta.
- `glm-5.3(<esforço>)` envia `thinking: {type: enabled}` +
  `output_config.effort` (`low`/`high`/`max`) em vez de `budget_tokens`.

### Validação com conta real
- Login OAuth global e chave manual do Coding Plan testados com uma conta real:
  o Z.ai emite o PAT com `clientType: "codex-pool"` e aceita o PAT em
  `/v1/messages`.
- Ainda não medidos: quanto duram o PAT e o token OAuth (contas por login
  podem pedir relogin quando o token OAuth expirar) e a recusa de uma chave
  pay-as-you-go real.

## 2026-09-27 (revisão)

Correções sobre a entrega de CP-00/CP-01/CP-02/CP-03.

### CP-01 — Redaction de secrets em logs, de global para sistemático
A auditoria encontrou que o funil `safeText` cobria só ~30 de ~353 call sites
de `log`, e o risco real era itemizável em ~20 linhas:

- **Vazamentos incondicionais no retry loop do proxy** (`main.go`): o corpo do
  upstream ia cru para o log quando a conta era marcada DEAD (branch de
  pagamento/workspace desativado) e quando o auth falhava após refresh. Pior:
  o branch de auth falho despejava **todo** `resp.Header` sem allowlist,
  incluindo `Set-Cookie` e headers de token de provider. Agora o corpo passa
  por `safeText` e os headers por `debugHeaderSummary`. Os mesmos corpos
  entravam em `lastErr`, que chega a `h.recent` e ao erro visto pelo cliente —
  redigido também.
- **Assimetria entre providers**: Claude era o único provider cujo refresh/exchange
  de OAuth não usava `safeText` (codex, gemini, grok e antigravity usavam).
  Os construtores de erro de `claude_auth.go` (exchange, refresh, profile,
  bootstrap) agora redigem — o que fecha **log e resposta HTTP** de uma vez,
  já que o mesmo `err` era devolvido ao admin em `/admin/claude/`.
- `codexExchangeCode` lia o corpo do endpoint de token **sem `LimitReader`** e
  sem redigir. Agora limitado a 64 KiB e redigido, com seam
  `codexExchangeCodeWithClient` para teste.
- `isSensitiveHeader` era uma lista exata, que nunca fica completa porque
  providers inventam nomes próprios. Agora cobre, além da lista, qualquer nome
  que anuncie credencial (contém token/secret/password/session/api-key ou
  termina em `-key`).
- **Rede global**: `redactWriter` envolve o stream do logger padrão em `main()`,
  já que a lib padrão não tem hook por chamada e o pool tem centenas de call
  sites. Também escapa newlines embutidos pelo caller, para que valores
  controlados pelo cliente não forjem linhas de log.
- `redactSecrets` ganhou cobertura para lacunas reais: chaves Google
  (`AIza…`, `ya29.…`, `1//…`), tokens de refresh do pool (`poolrt_…`), tokens
  Claude (`sk-ant-…`), cookies de sessão/Cloudflare e credenciais embutidas em
  URL.

Regressão: `logredact_coverage_test.go`, com
`TestInvariantNoCredentialsReachTheLog` e testes que exercitam o
`proxyRequest` real contra upstream falso (401 e 402), o refresh Claude e o
exchange Codex. Mutation-checked: reverter o dump de `resp.Header`, a
redação de Claude, a do Codex ou o heuristic de header faz os testes falhar.
**Limite honesto:** a redação do log é baseada em padrão, então as camadas
(call site + writer) são equivalentes e os sites `main.go` redundantes não são
discrimináveis por teste individual — foram verificados por inspeção.

### CP-02 — Vault não era contornado em dois caminhos
- `replaceCodexAccountCredentials` (re-login do Codex) e `saveZAIOAuthAccount`
  (OAuth Z.ai) gravavam JSON **em texto claro** com `os.WriteFile`/`os.OpenFile`
  mesmo com `POOL_CREDENTIAL_KEY` configurado. Ambos agora passam por
  `writeAccountFile`.
- Novo helper `writeAccountFile`/`writeFileAtomic` em `credential_vault.go`;
  `atomicWriteJSON`, os writes admin de codex/grok/kimi e a migração/rollback
  do vault foram unificados nele. A migração passou a escrever de forma
  atômica (antes usava `os.WriteFile`, que pode truncar o arquivo de
  credencial num crash).
- Regressão: `credential_vault_coverage_test.go`
  (`TestInvariantNoCredentialFileBypassesTheVault`,
  `TestCredentialWritersGoThroughTheVault`) — falha se qualquer escritor
  voltar a gravar sem `Encode`.

### CP-01 —defaults e fail-closed
- `ip_privacy` passou a ser `*bool`: ausente no TOML ou no ambiente significa
  **ON**, e só `ip_privacy = false` / `PROXY_IP_PRIVACY=false` desliga. Antes o
  zero-value do bool deixava o controle OFF por padrão, contrariando o
  requisito de não persistir IP cru por padrão.
- `verifySensitiveFilePermissions` deixou de ser warn-only: arquivo de
  credencial group/world acessível agora **aborta o startup** com a lista dos
  caminhos e o comando de correção. O diretório do pool, que em bind mount
  host costuma chegar 0755, é corrigido para 0700 em vez de derrubar o
  processo. Criação de diretório de pool passou a 0700 nos três handlers.
- Cobertura POSIX: `TestVerifySensitiveFilePermissionsRemediatesDirectory`.

### CP-00 — baseline e gate de benchmark
- `TestBenchmarkRunnerAndBaselineComparison` era tautológico: salvava o report
  freshly em `t.TempDir()` como baseline e comparava o report com ele mesmo,
  então `HasRegression` nunca podia ser verdadeiro. Substituído por
  `TestCommittedBaselineIsLoadableAndComplete`,
  `TestCompareAgainstBaselineDetectsRegression` e
  `TestComparisonWithoutUsableBaselineIsNotReportedAsSuccess`.
- `MetricDelta.NoBaseline` marca métrica sem baseline utilizável. O baseline
  commitado foi gravado em modo mock (`total_duration_ms`/`ttft_ms`/
  `tokens_per_second` zerados) e, com o short-circuit em `base == 0`, ele
  reportava "OK" para qualquer latência. Agora a saída mostra `NO BASELINE` e
  um aviso explícito, em vez de sucesso silencioso.
- `internal/accountstate`: corrigida a indentação do comentário perdida e
  commitado o fix de paridade que estava pendente no working tree
  (`expired` é routável; `CredentialsExpired` fica abaixo de
  `HealthError`/`RateLimited` na precedência).

### CI
- `npm test` (vitest, 33 testes em 4 arquivos) nunca era executado; incluído.
- Step de bench renomeado e documentado: valida a integridade do harness e do
  baseline versionado, **não** é gate de performance enquanto o baseline não
  for re-gravado contra um alvo real.
- Verificado nesta revisão: `go vet`, `go test -race ./...` (44s) e
  `npm test` verdes em Linux `golang:1.26-bookworm` + gcc, e
  `go test -race ./...` verde no host Windows.

### Documentação
- `README.md` ganhou a seção "Security hardening" (atribuição de IP, política
  de acesso, privacidade, headers, redaction, permissões, vault e rotação).
- `config.toml.example` documenta `trusted_proxies`, `ip_access_allow`,
  `ip_access_deny`, `ip_privacy`, `origin_hash_window_hours`,
  `origin_retention_days` e o vault.

## 2026-09-27

### Fase 0 (CP-00-real) — Portões verdes e decomposição
- Suite de testes verde no host Windows: auditorias de dados pulam quando o
  banco não existe (`antigravity_token_audit_test.go`), testes que executam
  scripts bash pulam no Windows, asserção de permissão POSIX-only.
- CI GitHub Actions (`.github/workflows/ci.yml`): build do frontend embutido,
  `go vet`, `go test -race ./...`, bench smoke. Nota: ainda não executado no
  GitHub (exige push); comandos equivalentes validados em container Linux
  `golang:1.26-bookworm`.
- Baseline de benchmark regenerada em modo mock (`bench/baselines/baseline.json`).
- Regra de decomposição: código de domínio novo em `internal/`.

### CP-01 — Security Hardening 2.0
- Headers de segurança baseline em todo response (`security_headers.go`):
  nosniff, Referrer-Policy, Permissions-Policy, CSP `frame-ancestors 'none'`,
  `Cache-Control: no-store` em superfícies autenticadas/credenciais.
- Política de acesso por IP/CIDR (`ip_access.go`): `PROXY_IP_ALLOW` /
  `PROXY_IP_DENY` (deny vence, loopback sempre permitido, testado contra
  spoof de X-Forwarded-For).
- Modo de privacidade de IP (`ip_privacy.go`, `PROXY_IP_PRIVACY` default on):
  sem persistência de raw IP (wipe no startup), traces com hash salted,
  `PROXY_ORIGIN_HASH_WINDOW_HOURS` (rotação por janela),
  `PROXY_ORIGIN_RETENTION_DAYS` (poda diária de metadados de origin).
- Redaction centralizada (`logredact.go`): `redactSecrets` aplicado via
  `safeText`, funil de logs/traces/erros (bearer/basic, sk-, JWT, pares
  key:value de segredo).
- Verificação de permissões de arquivos sensíveis no startup
  (`file_permissions.go`, POSIX).

### CP-02 — Credential Vault local
- `internal/credstore`: envelopes AES-256-GCM versionados por chave
  (`{"cpvault":1,"kv":N,...}`), nonce por registro, AAD de formato.
- Integração (`credential_vault.go`): leituras por `readAccountFile`,
  `atomicWriteJSON` e writes admin codificam antes de gravar; migração
  automática no startup; falha fechada sem chave; rollback via
  `-decrypt-credentials`; rotação com `POOL_CREDENTIAL_KEY_PREVIOUS`.
- Verificado por regressão que nenhuma superfície admin devolve tokens
  upstream ao browser (`admin_no_token_leak_test.go`).

### CP-03 — Modelo de estado unificado (v1, projeção)
- `internal/accountstate`: 12 estados, derivação por `Facts`, tabela de
  transições com ressurreição e re-enable, razões.
- Projeção (`account_state.go`): observação no poll de usage + seed inicial,
  histórico por conta (cap 20), `/admin/accounts` expõe
  `state`/`state_reason`/`state_routable`/`state_transitions`.
- Invariant de paridade estado↔gate de roteamento
  (`TestUnifiedStateMatchesRoutingAvailability`). Descoberta: credenciais
  expiradas seguem roteáveis (refresh on-demand).
- Débitos v2: DRAINING/MAINTENANCE autoritativos (depende do CP-04),
  persistência do histórico, ator administrativo nas transições.

### Fixes de operação (fora do roadmap)
- Hold de requisições sob exaustão de uso (`exhaustion_wait.go`,
  `PROXY_EXHAUSTION_WAIT_SECONDS` / `PROXY_EXHAUSTION_PREFER_WAIT`):
  espera pelo reset da janela 5h/semanal em vez de 503 imediato; fallback
  recusado não estranda a requisição; preferência por esperar o provider
  original quando o reset cabe no orçamento.
- `dev-start.ps1` corrigido (typo `POXY_DB_PATH`→`PROXY_DB_PATH`, caminho
  relativo, auto-build); build caches desrastreados do git.
