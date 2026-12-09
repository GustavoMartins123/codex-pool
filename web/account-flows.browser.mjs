import assert from 'node:assert/strict';

import puppeteer from 'puppeteer-core';
assert.ok(process.env.CHROME_PATH, 'CHROME_PATH is required');
assert.ok(process.env.UI_TEST_ORIGIN, 'UI_TEST_ORIGIN is required');
const origin = process.env.UI_TEST_ORIGIN;
// CI Chrome can fail to start (small /dev/shm, slow spawn); retry the launch, not the tests.
async function launchBrowser(options) {
  for (let attempt = 1; ; attempt++) {
    try { return await puppeteer.launch(options); }
    catch (error) {
      if (attempt >= 3) throw error;
      console.error(`Chrome launch attempt ${attempt} failed: ${error.message}; retrying`);
    }
  }
}
const browser = await launchBrowser({ executablePath: process.env.CHROME_PATH, headless: true, timeout: 120000, args: ['--disable-dev-shm-usage', ...(process.env.BROWSER_NO_SANDBOX === '1' ? ['--no-sandbox'] : [])] });
const failures = [];
const principal = { id: 'fixture-member', kind: 'operator', status: 'active', display_name: 'Alex Morgan', email: 'alex@example.test', can_contribute: true };
const clients = [{ id: 'laptop', label: 'Work laptop', status: 'active' }, { id: 'server', label: 'Home server', status: 'active' }, { id: 'old', label: 'Old machine', status: 'revoked' }];
const pass = { id: 'guest', note: 'Sam', display_name: 'Sam', status: 'active', expires_at: '2026-10-12T18:30:00Z', clients: 1, link: '/join#fixture-pass' };
const stats = { accounts: [], active_accounts: 0, total_accounts: 0, last_24h_tokens: 0, generated_at: '2026-09-04T12:00:00Z', aggregate: { total_api_cost: 0, total_subscription_cost: 0, total_subscription_monthly: 0, overall_roi: 0 } };
const probeAccountStats = (id, type) => ({
  id: `public-${id}`, type, plan_type: 'pro', status: 'healthy', penalty: 0,
  reset_windows: { tier: 'unknown', primary: 'five_hour', secondary: 'weekly' },
  primary_window_used_pct: 12, secondary_window_used_pct: 30, primary_window_available: true, secondary_window_available: true,
  primary_reset_minutes: 60, secondary_reset_minutes: 600, primary_window_minutes: 300, secondary_window_minutes: 10080, primary_pace_ratio: 1, secondary_pace_ratio: 1,
  total_input_tokens: 0, total_cached_tokens: 0, total_output_tokens: 0, total_reasoning_tokens: 0, total_billable_tokens: 0, cache_hit_rate_pct: 0,
  score: 1, is_primary: false, subscription_cost_monthly: 20, subscription_spend: 20, subscription_billing_cycles: 1, subscription_label: 'Pro', api_cost_estimate: 0, api_cost_last_30d: 0, roi: 0,
});
const probeAdminAccount = (id, type, canVerify) => ({
  can_manage: true, can_verify: canVerify, id, public_id: `public-${id}`, type, plan_type: 'pro',
  disabled: false, dead: false, inflight: 0, penalty: 0, score: 1, is_primary: false, usage: {}, totals: {},
});
const open = async (path = '/?view=mine', mode = 'signed-in', viewport = { width: 1365, height: 1000 }, ready = 'h1') => {
  const page = await browser.newPage();
  await page.emulateTimezone('America/Los_Angeles');
  await page.setViewport(viewport);
  const errors = [];
  const ownMode = mode.startsWith('my-');
  let owned = ownMode ? [{ id: mode === 'my-qwen-link' ? 'private-qwen' : 'private-kimi', provider: mode === 'my-qwen-link' ? 'qwen' : 'kimi', status: 'active', state: 'ready', revision: 2 }] : [];
  let poolStats = stats;
  let adminRows = [];
  const ownedRows = () => owned.filter(account => account.status === 'active').map(account => ({ ...probeAdminAccount(account.id, account.provider, false), owned: true }));
  const ownedStats = () => {
    const active = owned.filter(account => account.status === 'active');
    return { ...stats, total_accounts: active.length, active_accounts: active.length, accounts: active.map(account => probeAccountStats(account.id, account.provider)) };
  };
  if (mode === 'antigravity-update') {
    poolStats = { ...stats, total_accounts: 1, active_accounts: 1, accounts: [probeAccountStats('pool-antigravity', 'antigravity')], antigravity_client: { pinned_version: '1.5.26', pinned_cl: '1038183979', latest_version: '1.5.27', update_available: true, checked_at: '2026-09-04T11:00:00Z' } };
  }
  if (mode === 'antigravity-family') {
    adminRows = [{ ...probeAdminAccount('pool-ag-family', 'antigravity', true), plan_type: 'g1-ultra-tier', plan_name: 'Google AI Ultra', plan_sharing: 'family' }];
    poolStats = { ...stats, total_accounts: 1, active_accounts: 1, accounts: [{ ...probeAccountStats('pool-ag-family', 'antigravity'), plan_type: 'g1-ultra-tier', plan_name: 'Google AI Ultra', plan_sharing: 'family' }] };
  }
  if (mode === 'verify-probe') {
    adminRows = [probeAdminAccount('pool-codex', 'codex', true), probeAdminAccount('pool-xiaomi', 'xiaomi', false)];
    poolStats = { ...stats, total_accounts: 2, active_accounts: 2, accounts: [probeAccountStats('pool-codex', 'codex'), probeAccountStats('pool-xiaomi', 'xiaomi')] };
  }
  const qwenRequests = [];
  const exportRequests = [];
  let qwenAuthorized = false;
  let qwenLinked = false;
  let qwenAccountID = '';
  const qwenCredits = () => ({ edition: 'personal', plan: 'essential', total: 45000, used: 11250, remaining: 33750, source: 'alibaba-console', cycle_start: new Date(Date.now() - 86400000).toISOString(), cycle_end: new Date(Date.now() + 28 * 86400000).toISOString(), updated_at: new Date().toISOString() });
  let createdClient;
  let registrationAllowed = false;
  let operatorAccount = { provider: 'kimi', id: 'private-kimi', owner_id: 'private-owner', revision: 2, enabled: false };
  let accountControls = { provider: 'kimi', id: 'private-kimi', revision: 2, inflight: 1, controls: { state: 'enabled', max_concurrent: 2 } };
  let sharing = { provider: 'kimi', id: 'private-kimi', revision: 2, owner: true, operator_may_delegate: false, grants: [] };
  const emptyPolicy = () => ({ models: {}, providers: {}, limits: {}, routing: {} });
  let policyView = { principal_id: principal.id, revision: 0, principal_policy: emptyPolicy(), clients: [{ id: 'laptop', label: 'Laptop', status: 'active', policy: emptyPolicy() }], sources: [{ source: 'global', policy: emptyPolicy() }], effective: emptyPolicy(), allowed: true, reasons: [], usage: [{ scope: `principal:${principal.id}`, limits: {}, minute: { requests: 0, tokens: 0 }, day: { requests: 1, tokens: 5, reserved_tokens: 2 }, month: { requests: 1, tokens: 5 }, inflight: 1 }] };
  if (mode === 'sharing-policy') {
    const previous = { ...emptyPolicy(), models: { allow: ['claude-opus-5-5', 'claude-sonnet-5-5'] }, limits: { daily_requests: 100 } };
    policyView = { ...policyView, principal_policy: previous, sources: [{ source: `principal:${principal.id}`, policy: previous }], effective: previous };
    sharing = { ...sharing, provider: 'claude', id: 'private-claude', grants: [{ id: 'saved-grant', recipient_id: principal.id, models: ['claude-opus-5-5', 'claude-sonnet-5-5', 'claude-haiku-5-5'], budget: { daily_requests: 100 }, expires_at: '2099-01-01T00:00:00Z', revision: 1, reason: 'Shared models' }] };
  }
  const runnerFixture = (id, name, online) => ({ id, name, online, agents: ['codex'], os: 'linux', arch: 'amd64', revoked: false, created_at: '2026-11-01T12:00:00Z' });
  let runnerItems = mode === 'my-runners' ? [runnerFixture('r1', 'desk', true), runnerFixture('r2', 'laptop', false)] : mode === 'my-conversations' ? [runnerFixture('r1', 'desk', true)] : [];
  let pairingItems = mode === 'my-runners' ? [{ id: 'p1', name: 'smoke-box', os: 'linux', arch: 'amd64', expires_at: new Date(Date.now() + 300000).toISOString() }] : [];
  const conversationFixture = (id, sessionID, title, state, extra = {}) => ({ id, principal_id: principal.id, session_id: sessionID, agent: 'codex', model: 'gpt-5.5', title, storage: 'active', session_state: state, created_at: '2026-11-17T12:00:00Z', last_interaction_at: '2026-11-17T12:00:00Z', order_at: '2026-11-17T12:00:00Z', archive_after: '2026-12-17T12:00:00Z', event_cursor: 1, generation: 1, history_complete: true, resume_available: false, archived_through: 0, deleting: false, ...extra });
  const sessionFixture = (id, conversationID, state, extra = {}) => ({ id, conversation_id: conversationID, principal_id: principal.id, client_id: 'laptop', agent: 'codex', model: 'gpt-5.5', reasoning_effort: 'medium', workspace: { mode: 'ephemeral' }, permission_mode: 'gated', state, runner_id: 'r1', lease_expires_at: '2026-11-17T13:00:00Z', created_at: '2026-11-17T12:00:00Z', updated_at: '2026-11-17T12:00:00Z', turns: 1, approvals: [], turn_summaries: [], resume_requested: false, ...extra });
  let conversationItems = mode === 'my-conversations' ? [conversationFixture('c1', 's1', 'Fix login', 'running'), conversationFixture('c2', 's2', 'Refactor pool', 'closed')] : mode === 'my-conversations-fallback' ? [conversationFixture('c3', 's3', 'Legacy import', 'closed', { history_complete: false, preview: [{ turn_id: 't9', role: 'user', text: 'saved question' }, { turn_id: 't9', role: 'assistant', text: 'saved answer' }] })] : [];
  const conversationPageTwo = mode === 'my-conversations' ? [conversationFixture('c5', 's5', 'Audit export', 'closed')] : [];
  const agentSessions = {
    s1: sessionFixture('s1', 'c1', 'running', { turn_id: 't1', approvals: [{ approval_id: 'a1', command: 'rm -rf build', context: 'cleanup', turn_id: 't1', expires_at: new Date(Date.now() + 300000).toISOString() }] }),
    s2: sessionFixture('s2', 'c2', 'closed', { closed_at: '2026-11-17T12:00:00Z', closed_reason: 'user' }),
    s3: sessionFixture('s3', 'c3', 'closed', { turn_summaries: [{ turn_id: 't9', tokens: 12, duration_ms: 100, exit_code: 0 }] }),
    s5: sessionFixture('s5', 'c5', 'closed'),
  };
  const agentHistory = { c1: [{ id: 1, type: 'turn.input', data: { turn_id: 't1', input: 'hello' } }], c2: [], c3: [], c5: [] };
  const deletedConversations = new Set();
  const eventsRequests = [];
  const historyRequests = [];
  const agentMutations = [];
  // Each stream ends with a named terminal error so the page must close it and
  // never reconnect; a plain completed stream would loop forever instead.
  const conversationEventStream = (id) => {
    if (id === 'c1' && agentSessions.s1.state !== 'closed') return 'event: state\ndata: {"state":"running"}\n\nid: 2\nevent: turn.delta\ndata: {"turn_id":"t1","kind":"text","content":"Hi"}\n\nid: 3\nevent: turn.delta\ndata: {"turn_id":"t1","kind":"text","content":" there"}\n\nid: 4\nevent: error\ndata: {"message":"authentication expired"}\n\n';
    if (id === 'c3') return 'event: state\ndata: {"state":"closed"}\n\nid: 1\nevent: turn.delta\ndata: {"turn_id":"t9","kind":"text","content":"live goes on"}\n\nid: 2\nevent: error\ndata: {"message":"authentication expired"}\n\n';
    return 'event: state\ndata: {"state":"closed"}\n\nid: 1\nevent: error\ndata: {"message":"authentication expired"}\n\n';
  };
  await page.browserContext().setCookie({ name: 'pool_csrf', value: 'browser-fixture', domain: '127.0.0.1', path: '/' });
  page.on('pageerror', e => errors.push(e.message));
  await page.setRequestInterception(true);
  page.on('request', async request => {
    const url = new URL(request.url());
    if (url.origin !== origin) { await request.abort(); return; }
    if (!url.pathname.startsWith('/api/') && !url.pathname.startsWith('/admin/accounts')) { await request.continue(); return; }
    let body = {};
    let status = 200;
    if (url.pathname.includes('/qwen/')) qwenRequests.push({ path: url.pathname, method: request.method(), body: request.postData() ? JSON.parse(request.postData()) : null });
    if (url.pathname === '/api/auth/me') { body = mode === 'guest' ? { ...principal, kind: 'guest' } : ownMode ? { ...principal, kind: 'member', can_contribute: mode !== 'my-disabled' } : principal; if (mode === 'signed-out') { status = 401; body = { error: 'Sign in required' }; } }
    else if (url.pathname === '/api/auth/join') body = { switch_required: true, current: principal };
    else if (url.pathname === '/api/auth/config') body = { operator_exists: true, legacy_signup: true };
    else if (url.pathname === '/api/auth/recover/status') body = { valid: true, expires_at: new Date(Date.now() + 600000).toISOString() };
    // The accounts view reads one caller-scoped table: members get the accounts they own.
    else if (url.pathname === '/api/account-table') {
      body = ownMode ? ownedRows() : adminRows;
      if (mode === 'my-unavailable') { status = 503; body = { error: 'Account authority unavailable' }; }
    }
    else if (url.pathname === '/api/account-table/stats') body = ownMode ? ownedStats() : poolStats;
    else if (url.pathname === '/api/account-table/verify') {
      assert.equal(request.method(), 'POST');
      assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
      body = { accounts: adminRows.filter(row => row.can_verify).map(row => ({ account_id: row.id, status: 'healthy', checked_at: '2026-11-16T12:00:00Z' })) };
    }
    else if (url.pathname.startsWith('/api/account-table/') && url.pathname.endsWith('/delete')) {
      assert.equal(request.method(), 'POST');
      assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
      const id = url.pathname.split('/')[3];
      assert.ok(owned.some(account => account.id === id));
      owned = owned.filter(account => account.id !== id);
      body = { id, status: 'deleted' };
    }
    else if (url.pathname.startsWith('/api/account-table/') && url.pathname.endsWith('/plan-sharing')) {
      assert.equal(request.method(), 'POST');
      assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
      const id = url.pathname.split('/')[3];
      const sharing = JSON.parse(request.postData()).sharing;
      assert.ok(sharing === 'family' || sharing === '');
      adminRows = adminRows.map(row => row.id === id ? { ...row, plan_sharing: sharing || undefined } : row);
      poolStats = { ...poolStats, accounts: poolStats.accounts.map(item => item.id === `public-${id}` ? { ...item, plan_sharing: sharing || undefined } : item) };
      body = { account_id: id, plan_sharing: sharing };
    }
    else if (url.pathname.startsWith('/api/account-table/') && url.pathname.endsWith('/verify')) {
      assert.equal(request.method(), 'POST');
      assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
      const id = url.pathname.split('/')[3];
      assert.equal(adminRows.find(row => row.id === id)?.can_verify, true);
      body = { account_id: id, status: 'healthy', detail: 'primary 12% used', checked_at: '2026-11-16T12:00:00Z' };
    }
    else if (url.pathname === '/api/me/clients') {
      body = createdClient ? [createdClient] : ['empty', 'create'].includes(mode) ? [] : clients;
      if (request.method() === 'POST') {
        if (mode === 'create') body = createdClient = { id: 'new-client', label: JSON.parse(request.postData()).label, status: 'active' };
        else { status = 503; body = { error: 'Unable to create client. Try again.' }; }
      }
    }
    else if (url.pathname.endsWith('/setup-link')) {
      const id = url.pathname.split('/')[4];
      // Hold the older response behind a newer selection.
      if (id === 'server') await new Promise(resolve => setTimeout(resolve, 250));
      body = { id, setup_urls: { codex: `${origin}/config/codex/fixture-${id}` }, nonce_expires_at: '2099-01-01T00:00:00Z' };
    }
    else if (url.pathname === '/api/me/usage' || url.pathname.endsWith('/usage')) body = { hourly: mode === 'chart-data' ? [0, 1, 2].map(i => ({ hour: `2026-09-30T${12+i}:00:00Z`, billable_tokens: (i+1)*100, api_equivalent_cost_usd: .01 })) : [] };
    else if (url.pathname === '/api/pool/accounts/kimi/add' && mode === 'my-create') {
      assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
      owned.push({ id: 'new-private-kimi', provider: 'kimi', status: 'active', state: 'ready', revision: 2 });
      body = { success: true, account_id: 'new-private-kimi' };
    }
    else if (url.pathname === '/api/pool/accounts/qwen/add') {
      assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
      assert.deepEqual(JSON.parse(request.postData()), { api_key: 'sk-sp-browser-fixture' });
      if (mode === 'my-qwen-key-error') { status = 502; body = { error: 'Qwen model discovery failed; the account was not added' }; }
      else { owned.push({ id: 'private-qwen', provider: 'qwen', status: 'active', state: 'ready', revision: 2 }); body = { success: true, account_id: 'private-qwen' }; }
    }
    else if (url.pathname === '/api/pool/accounts/qwen/login/init') {
      assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
      qwenAccountID = JSON.parse(request.postData()).account_id || '';
      if (mode === 'my-qwen-login-error') { status = 429; body = { error: 'Too many pending Qwen logins' }; }
      else body = { session_id: 'qwen-browser-session', oauth_url: 'about:blank#qwen-browser-authorization' };
    }
    else if (url.pathname === '/api/pool/accounts/qwen/login/authorize') {
      assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
      assert.deepEqual(JSON.parse(request.postData()), { session_id: 'qwen-browser-session', callback_url: 'http://127.0.0.1:12345/cli/callback?code=fixture&state=fixture' });
      qwenAuthorized = true;
      if (qwenAccountID) qwenLinked = true;
      body = { status: qwenAccountID ? 'complete' : 'awaiting_key', ...(qwenAccountID ? { account_id: qwenAccountID } : {}) };
    }
    else if (url.pathname === '/api/pool/accounts/qwen/login/complete') {
      assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
      assert.equal(qwenAuthorized, true);
      assert.deepEqual(JSON.parse(request.postData()), { session_id: 'qwen-browser-session', api_key: 'sk-sp-browser-fixture' });
      qwenLinked = true;
      owned.push({ id: 'private-qwen', provider: 'qwen', status: 'active', state: 'ready', revision: 2 });
      body = { status: 'complete', account_id: 'private-qwen' };
    }
    else if (url.pathname === '/api/accounts/qwen/private-qwen/token-plan') body = { token_plan: qwenLinked ? { mode: 'personal_browser' } : null, credits: qwenLinked ? qwenCredits() : null, error: qwenLinked ? '' : 'Token Plan credit tracking is not configured' };
    else if (url.pathname === '/api/accounts/kimi/private-kimi/controls') {
      if (request.method() === 'PUT') { assert.equal(request.headers()['x-csrf-token'], 'browser-fixture'); const value = JSON.parse(request.postData()); assert.equal(value.revision, accountControls.revision); accountControls = { ...accountControls, revision: accountControls.revision + 1, controls: value.controls }; owned = owned.map(item => ({ ...item, revision: accountControls.revision })); }
      body = accountControls;
    }
    else if (url.pathname === `/api/accounts/${sharing.provider}/${sharing.id}/grants`) {
      if (request.method() === 'POST') { assert.equal(request.headers()['x-csrf-token'], 'browser-fixture'); const value = JSON.parse(request.postData()); assert.equal(value.revision, sharing.revision); sharing = { ...sharing, revision: sharing.revision + 1, grants: [...sharing.grants, { ...value, revision: 1 }] }; }
      if (request.method() === 'PUT') {
        assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
        const value = JSON.parse(request.postData());
        assert.equal(value.revision, sharing.revision);
        const grant = sharing.grants.find(item => item.id === value.id);
        assert.equal(value.grant_revision, grant.revision);
        assert.equal(value.recipient_id, grant.recipient_id);
        sharing = { ...sharing, revision: sharing.revision + 1, grants: sharing.grants.map(item => item.id === value.id ? { ...value, revision: grant.revision + 1 } : item) };
      }
      body = sharing;
    }
    else if (url.pathname.startsWith('/api/account-grants/')) {
      assert.equal(request.method(), 'DELETE'); assert.equal(request.headers()['x-csrf-token'], 'browser-fixture'); const id = url.pathname.split('/').at(-1); sharing = { ...sharing, grants: sharing.grants.map(grant => grant.id === id ? { ...grant, revision: 2, revoked_at: new Date().toISOString() } : grant) }; body = { id, revoked: true };
    }
    else if (url.pathname.startsWith('/api/console/policies/')) {
      if (request.method() !== 'GET') { assert.equal(request.headers()['x-csrf-token'], 'browser-fixture'); const value = JSON.parse(request.postData()); assert.equal(value.revision, policyView.revision); body = { ...policyView, effective: value.policy }; if (request.method() === 'PUT') { policyView = { ...body, revision: policyView.revision + 1, principal_policy: value.policy }; if (mode === 'sharing-policy') policyView.sources = [{ source: `principal:${principal.id}`, policy: policyView.principal_policy }]; body = policyView; } }
      else body = policyView;
    }
    else if (url.pathname === '/api/me/passkeys') body = [];
    else if (url.pathname === '/api/passes') body = [pass];
    else if (url.pathname === '/api/console/shareable-accounts') body = [{ id: sharing.id, provider: sharing.provider, owner_id: 'owner' }];
    else if (url.pathname === '/api/console/principals') body = { principals: [{ ...principal, note: '', billable_tokens: 0, api_equivalent_cost_usd: 0, request_count: 0 }, { ...pass, kind: 'guest', can_contribute: false, billable_tokens: 0, api_equivalent_cost_usd: 0, request_count: 0 }, ...(mode === 'operator-access' ? [{ ...principal, id: 'private-owner', display_name: 'Private Owner', kind: 'member', can_contribute: registrationAllowed, note: '', billable_tokens: 0, api_equivalent_cost_usd: 0, request_count: 0 }] : [])] };
    else if (url.pathname === '/api/console/account-contribution') {
      assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
      const value = JSON.parse(request.postData()); assert.equal(value.principal_id, 'private-owner');
      registrationAllowed = value.can_contribute; body = { principal_id: 'private-owner', can_contribute: registrationAllowed };
    }
    else if (url.pathname === '/api/console/operator-accounts') { assert.equal(url.searchParams.get('owner_id'), 'private-owner'); body = [operatorAccount]; }
    else if (url.pathname === '/api/accounts/kimi/private-kimi/operator-access') {
      if (request.method() === 'PUT') {
        assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
        const value = JSON.parse(request.postData()); assert.equal(value.revision, operatorAccount.revision); assert.ok(value.reason.trim());
        operatorAccount = { ...operatorAccount, enabled: value.enabled, reason: value.reason, revision: operatorAccount.revision + 1, updated_at: '2026-10-21T12:00:00Z' }; body = operatorAccount;
      } else body = [{ operator_id: 'support-operator', enabled: true, updated_at: '2026-10-21T12:00:00Z', reason: 'Support investigation' }];
    }
    else if (url.pathname === '/api/console/members') body = { principal, link: `${origin}/recover#fixture-invite`, expires_at: '2026-09-04T12:30:00Z' };
    else if (url.pathname === '/api/console/audit') body = [];
    else if (url.pathname === '/api/console/analytics-health') body = { health: { state: 'CURRENT', outbox_depth: 0 }, accounting_gaps: [] };
    else if (url.pathname === '/api/console/usage-export' || url.pathname === '/api/me/usage-export') {
      exportRequests.push({ path: url.pathname, query: Object.fromEntries(url.searchParams) });
      const format = url.searchParams.get('format') || 'csv';
      const scope = url.pathname === '/api/console/usage-export' ? (url.searchParams.get('principal') || 'all') : 'me';
      await request.respond({
        status: 200,
        contentType: format === 'csv' ? 'text/csv; charset=utf-8' : 'application/json',
        headers: { 'Content-Disposition': `attachment; filename="usage-export-${scope}-fixture.${format}"`, 'X-Usage-Export-Rows': '1', 'X-Usage-Export-Truncated': 'false' },
        body: format === 'csv' ? 'observed_at,principal_id\n2026-11-16T12:00:00Z,fixture-member\n' : JSON.stringify({ rows: [], rows_count: 0, truncated: false, hours: Number(url.searchParams.get('hours')), limit: 50000, excludes_passthrough: true }),
      });
      return;
    }
    else if (url.pathname === '/api/me/runners') body = { runners: runnerItems };
    else if (url.pathname.startsWith('/api/me/runners/')) {
      assert.equal(request.method(), 'DELETE');
      assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
      const id = decodeURIComponent(url.pathname.split('/')[4]);
      runnerItems = runnerItems.map(item => item.id === id ? { ...item, revoked: true, online: false } : item);
      agentMutations.push({ path: url.pathname, method: 'DELETE', body: null });
      await request.respond({ status: 204 }); return;
    }
    else if (url.pathname === '/api/me/runner-pairings') body = { pairings: pairingItems };
    else if (url.pathname.startsWith('/api/me/runner-pairings/')) {
      assert.equal(request.method(), 'POST');
      assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
      const id = decodeURIComponent(url.pathname.split('/')[4]);
      const value = JSON.parse(request.postData());
      agentMutations.push({ path: url.pathname, method: 'POST', body: value });
      if (value.decision === 'approve' && value.user_code !== '123456') { status = 403; body = { error: 'machine code does not match' }; }
      else {
        pairingItems = pairingItems.filter(item => item.id !== id);
        if (value.decision === 'approve') runnerItems = [...runnerItems, runnerFixture('r3', 'smoke-box', false)];
        await request.respond({ status: 204 }); return;
      }
    }
    else if (url.pathname === '/api/conversations') {
      assert.equal(url.searchParams.get('limit'), '50');
      const cursor = url.searchParams.get('cursor');
      if (url.searchParams.get('storage') === 'archived') body = { conversations: [] };
      else if (cursor) { assert.equal(cursor, 'n1'); body = { conversations: conversationPageTwo }; }
      else body = { conversations: conversationItems, ...(mode === 'my-conversations' ? { next_cursor: 'n1' } : {}) };
    }
    else if (url.pathname.startsWith('/api/conversations/')) {
      const parts = url.pathname.split('/');
      const id = decodeURIComponent(parts[3]);
      if (parts[4] === 'events') {
        assert.equal(request.method(), 'GET');
        eventsRequests.push(id);
        await request.respond({ status: 200, contentType: 'text/event-stream', headers: { 'Cache-Control': 'no-cache' }, body: conversationEventStream(id) });
        return;
      }
      if (parts[4] === 'history') {
        assert.equal(url.searchParams.get('limit'), '100');
        historyRequests.push(id);
        if (id === 'c3') { status = 409; body = { error: 'history was not recorded for this conversation' }; }
        else {
          const record = [...conversationItems, ...conversationPageTwo].find(item => item.id === id);
          const events = agentHistory[id];
          body = { conversation: record, session: agentSessions[record.session_id], events, before: events.length ? events[0].id : 0, through: events.length ? events[events.length - 1].id : 0, has_older: false };
        }
      } else if (request.method() === 'DELETE') {
        assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
        agentMutations.push({ path: url.pathname, method: 'DELETE', body: null });
        deletedConversations.add(id);
        await request.respond({ status: 202 }); return;
      } else if (deletedConversations.has(id)) { status = 404; body = { error: 'conversation not found' }; }
      else body = [...conversationItems, ...conversationPageTwo].find(item => item.id === id);
    }
    else if (url.pathname.startsWith('/api/sessions/')) {
      const parts = url.pathname.split('/');
      const id = decodeURIComponent(parts[3]);
      const rest = parts.slice(4).join('/');
      if (rest === 'turns:cancel') {
        assert.equal(request.method(), 'POST');
        assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
        assert.ok(!request.postData());
        assert.equal(request.headers()['content-type'], undefined);
        agentMutations.push({ path: url.pathname, method: 'POST', body: null });
        await request.respond({ status: 204 }); return;
      }
      if (rest.startsWith('approvals/')) {
        assert.equal(request.method(), 'POST');
        assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
        const value = JSON.parse(request.postData());
        assert.deepEqual(value, { decision: 'deny' });
        const approvalID = decodeURIComponent(rest.split('/')[1]);
        agentSessions[id] = { ...agentSessions[id], approvals: agentSessions[id].approvals.filter(item => item.approval_id !== approvalID) };
        agentMutations.push({ path: url.pathname, method: 'POST', body: value });
        await request.respond({ status: 204 }); return;
      }
      if (request.method() === 'DELETE') {
        assert.equal(request.headers()['x-csrf-token'], 'browser-fixture');
        agentSessions[id] = { ...agentSessions[id], state: 'closed', closed_reason: 'user', closed_at: new Date().toISOString(), turn_id: undefined };
        if (id === 's1') agentHistory.c1 = [...agentHistory.c1, { id: 5, type: 'session.closed', data: { reason: 'user' } }];
        agentMutations.push({ path: url.pathname, method: 'DELETE', body: null });
        await request.respond({ status: 204 }); return;
      }
      body = agentSessions[id];
    }
    else if (url.pathname === '/api/pool/stats') body = poolStats;
    else if (url.pathname === '/api/pool/signal') body = { hourly: [], economics: [], origin_weekly: [], model_daily: [], quota_capacity: [], model_efficiency: [], reset_observations: [] };
    else if (url.pathname === '/api/pool/recent-errors') body = { errors: [{ at: '2026-11-16T12:00:00Z', message: 'codex upstream returned 502' }] };
    else if (url.pathname === '/api/pool/catalog') body = { models: [{ id: 'gpt-5.5', provider: 'codex', protocol: 'responses', available_now: true }, { id: 'claude-opus-5', provider: 'claude', protocol: 'messages', available_now: false }, { id: 'kimi-k2.5', provider: 'kimi', protocol: 'messages', available_now: true }, { id: 'claude-haiku-5-5', provider: 'claude', protocol: 'messages', available_now: true }] };
    else { status = 503; body = { error: 'Request failed. Try again.' }; }
    await request.respond({ status, contentType: 'application/json', body: JSON.stringify(body) });
  });
  await page.goto(origin + path);
  await page.waitForSelector(ready);
  return { page, errors, qwenRequests, exportRequests, eventsRequests, historyRequests, agentMutations };
};
// The inspector keeps the governance panel open after a save; close it so the
// next step reopens a freshly loaded form.
const closeGovernanceAfterSave = async (page) => {
  await page.waitForFunction(() => [...document.querySelectorAll('.account-inspector .governance-panel [role=status]')].some(node => /saved|created|updated|revoked/.test(node.textContent)));
  await page.click('.account-inspector .governance-panel > button');
  await page.waitForFunction(() => document.querySelector('.account-inspector .governance-panel > button')?.getAttribute('aria-expanded') === 'false');
};
// A disabled control drops clicks (forms disable their tabs while loading), so
// wait until the matching control can actually take the click.
// Find and click in one evaluation: a separate find could see the control
// disabled again by the time the click runs.
const clickText = async (page, selector, text) => {
  await page.waitForFunction((selector, text) => {
    const target = [...document.querySelectorAll(selector)].find(el => el.textContent.trim() === text && !el.disabled);
    target?.click();
    return Boolean(target);
  }, {}, selector, text);
};
const waitFor = async (predicate, timeout = 10000) => {
  const start = Date.now();
  while (!predicate()) {
    if (Date.now() - start > timeout) throw new Error('Timed out waiting for fixture state');
    await new Promise(resolve => setTimeout(resolve, 50));
  }
};
const check = async (name, test) => {
  try { await test(); console.log(`PASS ${name}`); }
  catch (error) { failures.push(name); console.error(`FAIL ${name}: ${error.message}`); }
};
try {
  await check('operators activate only their own access and enable member registration', async () => {
    const { page, errors } = await open('/?view=console&member=private-owner', 'operator-access');
    await page.waitForSelector('.principal-detail input[type="checkbox"]');
    const registration = '.principal-detail .operator-account-access input[type="checkbox"]';
    assert.equal(await page.$eval(registration, input => input.checked), false);
    await page.click(registration);
    await page.waitForFunction(selector => document.querySelector(selector)?.checked === true, {}, registration);
    await clickText(page, 'button', 'My access to private accounts');
    await page.waitForSelector('.operator-account-access .client-card form');
    assert.equal(await page.$eval('.operator-account-access .client-card button', button => button.disabled), true);
    await page.type('.operator-account-access .client-card input', 'Support investigation');
    await clickText(page, 'button', 'Activate my access');
    await page.waitForFunction(() => [...document.querySelectorAll('button')].some(button => button.textContent === 'Deactivate my access'));
    for (const width of [390, 768, 1365]) { await page.setViewport({ width, height: 900 }); assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Operator access overflows at ${width}px`); }
    await page.type('.operator-account-access .client-card input', 'Support finished');
    await clickText(page, 'button', 'Deactivate my access');
    await page.waitForFunction(() => [...document.querySelectorAll('button')].some(button => button.textContent === 'Activate my access'));
    assert.deepEqual(errors, []); await page.close();
  });
  await check('members can inspect operator activations on their private accounts', async () => {
    const { page, errors } = await open('/?view=accounts&account=private-kimi', 'my-operator-access');
    await page.waitForSelector('.account-inspector');
    await clickText(page, '.account-inspector button', 'Operator access');
    await page.waitForFunction(() => document.body.textContent.includes('Operator support-operator'));
    assert.ok(await page.evaluate(() => document.body.textContent.includes('Support investigation')));
    assert.equal(await page.$$eval('button', nodes => nodes.some(button => button.textContent === 'Activate my access')), false);
    assert.deepEqual(errors, []); await page.close();
  });
  await check('recovery waits for blur and keeps submit enabled', async () => {
    const { page } = await open('/recover#fixture-recovery', 'signed-out');
    await page.waitForSelector('input[autocomplete="new-password"]');
    await page.type('input[autocomplete="new-password"]', 'a-long-password');
    await page.type('label:nth-child(2) input', 'a');
    assert.equal(await page.$eval('label:nth-child(2) input', el => el.getAttribute('aria-invalid')), 'false');
    assert.equal(await page.$eval('button[type="submit"], .threshold-submit', el => el.disabled), false);
    await page.close();
  });
  await check('setup keeps the latest selection and excludes revoked credentials', async () => {
    const { page } = await open('/?view=setup');
    await clickText(page, 'button', 'Generate link');
    await page.waitForFunction(() => document.querySelector('.tool-detail')?.textContent.includes('fixture-laptop'));
    await clickText(page, '.setup-clients button', 'Home server');
    await clickText(page, 'button', 'Generate link');
    await clickText(page, '.setup-clients button', 'Work laptop');
    await clickText(page, 'button', 'Generate link');
    await page.waitForNetworkIdle();
    assert.equal(await page.$eval('.client-pill.active', el => el.textContent), 'Work laptop');
    await page.waitForFunction(() => document.querySelector('.tool-detail')?.textContent.includes('fixture-laptop'));
    const old = await page.$eval('.setup-clients', el => [...el.querySelectorAll('button')].find(button => button.textContent === 'Old machine')?.disabled ?? true);
    assert.equal(old, true);
    await page.close();
  });
  await check('clipboard rejection does not report success', async () => {
    const { page } = await open('/?view=setup');
    await page.waitForSelector('.copy-btn');
    await page.evaluate(() => Object.defineProperty(navigator.clipboard, 'writeText', { value: () => Promise.reject(new Error('Denied')) }));
    await page.click('.copy-btn');
    await page.waitForFunction(() => document.querySelector('[role="alert"]')?.textContent.includes('Copy failed'));
    assert.equal(await page.$eval('.copy-btn', el => el.textContent), 'Copy');
    await page.close();
  });
  await check('pass editing preserves local expiry', async () => {
    const { page } = await open('/?view=passes');
    await page.waitForSelector('.pass-row');
    await page.evaluate(() => [...document.querySelectorAll('.pass-row button')].find(el => el.textContent.toLowerCase() === 'edit').click());
    assert.equal(await page.$eval('input[type="datetime-local"]', el => el.value), '2026-10-12T11:30');
    await page.close();
  });
  await check('declining a guest pass keeps the current account', async () => {
    const { page } = await open('/join#fixture-pass');
    await clickText(page, 'button', 'Stay signed in as Alex Morgan');
    await page.waitForSelector('.identity-strip');
    assert.ok(await page.$eval('.identity-strip', el => el.textContent.includes('Alex Morgan')));
    await page.close();
  });
  await check('guests do not see unavailable pool metrics or a no-op refresh', async () => {
    const { page } = await open('/?view=mine', 'guest');
    await page.waitForSelector('.identity-strip');
    assert.equal(await page.$eval('.rail-readouts', el => el.textContent.includes('Refresh')), false);
    assert.equal(await page.$eval('.rail-readouts', el => el.textContent.includes('accounts live')), false);
    await page.close();
  });
  await check('failed client creation preserves input', async () => {
    const { page } = await open('/?view=setup', 'empty');
    await clickText(page, 'button', 'Create a client');
    await page.type('.setup-client-create input', 'Travel laptop');
    await page.click('.setup-client-create .gold-button');
    await page.waitForSelector('[role="alert"]');
    assert.equal(await page.$eval('.setup-client-create input', el => el.value), 'Travel laptop');
    await page.close();
  });
  await check('new clients select their own setup and generate a link explicitly', async () => {
    const { page } = await open('/?view=setup', 'create');
    await clickText(page, 'button', 'Create a client');
    await page.type('.setup-client-create input', 'Travel laptop');
    await page.click('.setup-client-create .gold-button');
    await page.waitForSelector('.client-pill.active');
    assert.equal(await page.$eval('.client-pill.active', el => el.textContent), 'Travel laptop');
    await clickText(page, 'button', 'Generate link');
    await page.waitForFunction(() => document.querySelector('.tool-detail')?.textContent.includes('fixture-new-client'));
    assert.ok(await page.$eval('.tool-detail', el => el.textContent.includes('fixture-new-client')));
    await page.close();
  });
  await check('member invitations show the private link and expiry', async () => {
    const { page } = await open('/?view=console');
    await clickText(page, 'button', 'Add member');
    await page.type('.member-admin input[type=email]', 'new@example.test');
    await page.click('.member-admin .gold-button');
    await page.waitForSelector('.member-link-result');
    assert.ok(await page.$eval('.member-link-result', el => el.textContent.includes('30 minutes')));
    assert.ok(await page.$eval('.member-link-result code', el => el.textContent.endsWith('#fixture-invite')));
    await page.close();
  });
  await check('pool account forms preserve credentials on failure', async () => {
    const { page, errors } = await open('/?view=accounts');
    await clickText(page, 'button', 'Add pool account');
    await clickText(page, '.contribution-providers button', 'Kimi');
    await page.type('.contribution-field input', 'fixture-provider-key');
    await page.click('.contribution-dialog .gold-button');
    await page.waitForSelector('.contribution-dialog [role=alert]');
    assert.equal(await page.$eval('.contribution-field input', el => el.value), 'fixture-provider-key');
    for (const width of [1365, 390]) {
      await page.setViewport({ width, height: 1000 });
      await page.screenshot({ path: `test-results/account-provider-${width}.png`, fullPage: true });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), JSON.stringify(await page.evaluate(() => [...document.querySelectorAll('body *')].filter(el => el.getBoundingClientRect().right > innerWidth + 1).map(el => `${el.tagName}.${el.className}`).slice(0, 20))));
    }
    assert.deepEqual(errors, []);
    await page.close();
  });
  await check('Qwen API key stays separate from browser sign-in and adds a private account', async () => {
    const { page, errors, qwenRequests } = await open('/?view=accounts', 'my-qwen-key');
    await clickText(page, '.account-title-actions button', 'Add account');
    await clickText(page, '.contribution-providers button', 'Qwen');
    await page.waitForSelector('.contribution-oauth .oauth-launch');
    assert.equal(await page.$('.contribution-dialog input'), null);
    await clickText(page, '.contribution-providers button', 'Qwen API key');
    assert.equal(await page.$$eval('.contribution-dialog input', inputs => inputs.length), 1);
    assert.equal(await page.$('.contribution-dialog select'), null);
    assert.equal(await page.$('.contribution-oauth'), null);
    assert.equal(await page.$eval('.contribution-dialog', dialog => dialog.textContent.includes('AccessKey')), false);
    for (const width of [390, 1365]) {
      await page.setViewport({ width, height: 1000 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Qwen contribution overflows at ${width}px`);
    }
    await page.type('.contribution-dialog input[type=password]', 'sk-sp-browser-fixture');
    await page.click('.contribution-dialog .gold-button');
    await page.waitForFunction(() => !document.querySelector('.contribution-dialog') && document.querySelector('.account-table')?.textContent.includes('private-qwen'));
    assert.deepEqual(qwenRequests.map(request => request.path), ['/api/pool/accounts/qwen/add']);
    assert.deepEqual(errors, []); await page.close();
  });
  await check('Qwen browser authorization adds models and displays proportional automatic credits', async () => {
    const { page, errors, qwenRequests } = await open('/?view=accounts', 'my-qwen-browser');
    await clickText(page, '.account-title-actions button', 'Add account');
    await clickText(page, '.contribution-providers button', 'Qwen');
    const popupOpened = new Promise(resolve => page.once('popup', resolve));
    await page.click('.contribution-oauth .oauth-launch');
    const popup = await popupOpened;
    await popup.waitForFunction(() => location.hash === '#qwen-browser-authorization');
    assert.equal(await page.$('.contribution-dialog input[type=password]'), null);
    await page.waitForFunction(() => document.querySelector('.contribution-oauth')?.textContent.includes('copy the full URL'));
    await popup.close();
    await page.type('.contribution-dialog input', 'http://127.0.0.1:12345/cli/callback?code=fixture&state=fixture');
    await clickText(page, 'button', 'Confirm Alibaba Cloud authorization');
    await page.waitForSelector('.contribution-dialog input[type=password]');
    await page.type('.contribution-dialog input[type=password]', 'sk-sp-browser-fixture');
    await page.click('.contribution-dialog .gold-button');
    await page.waitForFunction(() => !document.querySelector('.contribution-dialog') && document.querySelector('.account-table')?.textContent.includes('private-qwen'));
    await page.evaluate(() => [...document.querySelectorAll('.account-row')].find(row => row.textContent.includes('private-qwen')).click());
    await clickText(page, '.account-inspector button', 'Manage Token Plan credits');
    await page.waitForFunction(() => document.querySelector('.account-inspector')?.textContent.includes('25.0%'));
    assert.ok(await page.$eval('.account-inspector', element => element.textContent.includes('Automatic balance')));
    assert.equal(await page.$$eval('label > span', labels => labels.some(label => label.textContent.includes('AccessKey'))), false);
    assert.equal(qwenRequests.some(request => request.path.endsWith('/login/complete')), true);
    assert.equal(qwenRequests.some(request => request.path.endsWith('/qwen/add')), false);
    assert.deepEqual(errors, []); await page.close();
  });
  await check('Qwen API key accounts link Cloud credits without entering Cloud credentials', async () => {
    const { page, errors, qwenRequests } = await open('/?view=accounts&account=private-qwen', 'my-qwen-link');
    await clickText(page, '.account-inspector button', 'Manage Token Plan credits');
    await page.waitForSelector('.qwen-token-plan-fields select');
    await page.select('.qwen-token-plan-fields select', 'personal_browser');
    const popupOpened = new Promise(resolve => page.once('popup', resolve));
    await page.click('.contribution-oauth .oauth-launch');
    const popup = await popupOpened;
    await popup.waitForFunction(() => location.hash === '#qwen-browser-authorization');
    await popup.close();
    await page.type('.contribution-oauth input', 'http://127.0.0.1:12345/cli/callback?code=fixture&state=fixture');
    await clickText(page, 'button', 'Confirm Alibaba Cloud authorization');
    await page.waitForFunction(() => document.querySelector('.account-inspector')?.textContent.includes('25.0%'));
    assert.equal(await page.$('.contribution-oauth input'), null);
    assert.ok(await page.$eval('.account-inspector', element => element.textContent.includes('Alibaba Cloud account linked.')));
    assert.deepEqual(qwenRequests.find(request => request.path.endsWith('/login/init')).body, { account_id: 'private-qwen' });
    assert.equal(qwenRequests.some(request => request.path.endsWith('/login/complete') || request.path.endsWith('/qwen/add')), false);
    await clickText(page, 'button', 'Refresh Cloud balance');
    await page.waitForFunction(() => ![...document.querySelectorAll('button')].find(button => button.textContent === 'Refresh Cloud balance')?.disabled);
    assert.equal(qwenRequests.some(request => request.method === 'POST' && request.path.endsWith('/token-plan')), true);
    assert.deepEqual(errors, []); await page.close();
  });
  await check('Qwen key and browser failures keep the dialog open with explicit errors', async () => {
    const { page, errors } = await open('/?view=accounts', 'my-qwen-key-error');
    await clickText(page, '.account-title-actions button', 'Add account');
    await clickText(page, '.contribution-providers button', 'Qwen API key');
    await page.type('.contribution-dialog input[type=password]', 'sk-sp-browser-fixture');
    await page.click('.contribution-dialog .gold-button');
    await page.waitForSelector('.contribution-dialog [role=alert]');
    assert.equal(await page.$eval('.contribution-dialog input', input => input.value), 'sk-sp-browser-fixture');
    assert.deepEqual(errors, []); await page.close();
    const { page: unavailable, errors: loginErrors } = await open('/?view=accounts', 'my-qwen-login-error');
    await clickText(unavailable, '.account-title-actions button', 'Add account');
    await clickText(unavailable, '.contribution-providers button', 'Qwen');
    await unavailable.click('.contribution-oauth .oauth-launch');
    await unavailable.waitForFunction(() => document.querySelector('.contribution-dialog [role=alert]')?.textContent.includes('Too many pending Qwen logins'));
    assert.equal(await unavailable.$('.contribution-dialog input'), null);
    assert.deepEqual(loginErrors, []); await unavailable.close();
  });
  await check('a family Ultra account shows its plan name and family mark, and the mark toggles', async () => {
    for (const width of [1365, 390]) {
      const { page, errors } = await open('/?view=accounts&account=pool-ag-family', 'antigravity-family', { width, height: 1000 }, '.plan-chip');
      const row = await page.$eval('button.account-row[aria-label*="Google AI Ultra"]', el => el.textContent);
      assert.match(row, /Google AI Ultra/); assert.match(row, /Family/); assert.doesNotMatch(row, /g1-ultra-tier/);
      assert.match(await page.$eval('.inspector-provider', el => el.textContent), /Antigravity · Google AI UltraFamily plan/);
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Family plan overflows at ${width}px`);
      await page.screenshot({ path: `test-results/antigravity-family-${width}.png` });
      if (width === 1365) {
        await page.click('.inspector-plan-sharing input');
        await page.waitForFunction(() => !document.querySelector('.plan-chip') && document.querySelector('.inspector-plan-sharing input')?.checked === false);
        await page.click('.inspector-plan-sharing input');
        await page.waitForFunction(() => document.querySelectorAll('.plan-chip').length === 2);
      }
      assert.deepEqual(errors, []); await page.close();
    }
  });
  await check('verify probes reach every provider with a probe and skip the rest', async () => {
    const { page, errors } = await open('/?view=accounts&account=pool-codex', 'verify-probe');
    await page.waitForSelector('.operator-actions');
    await clickText(page, '.operator-actions button', 'Verify access');
    await page.waitForFunction(() => document.querySelector('.verify-result')?.textContent.includes('Access healthy'));
    await clickText(page, 'button', 'Verify all accounts');
    await page.waitForFunction(() => document.querySelector('.account-message')?.textContent.includes('1 account checked · 1 healthy · 0 banned'));
    await page.evaluate(() => [...document.querySelectorAll('.account-row')].find(row => row.textContent.includes('pool-xiaomi')).click());
    await page.waitForFunction(() => document.querySelector('.inspector-code.operator-section')?.textContent.includes('pool-xiaomi'));
    assert.equal(await page.$$eval('.operator-actions button', nodes => nodes.some(node => node.textContent === 'Verify access')), false);
    assert.ok(await page.$$eval('button', nodes => nodes.some(node => node.textContent === 'Verify all accounts')));
    for (const width of [390, 1365]) {
      await page.setViewport({ width, height: 1000 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Accounts verify overflows at ${width}px`);
    }
    assert.deepEqual(errors, []);
    await page.close();
  });
  await check('pulse lists recent provider errors', async () => {
    const { page, errors } = await open('/?view=pulse');
    await page.waitForFunction(() => document.querySelector('.error-list')?.textContent.includes('codex upstream returned 502'));
    await page.setViewport({ width: 390, height: 1000 });
    const box = await page.evaluate(() => {
      const rect = document.querySelector('.error-list span').getBoundingClientRect();
      return { width: rect.width, height: rect.height, right: rect.right, limit: innerWidth };
    });
    assert.ok(box.width > 200 && box.height > 0 && box.right <= box.limit, `Recent error message is squeezed or clipped: ${JSON.stringify(box)}`);
    assert.deepEqual(errors, []);
    await page.close();
  });
  await check('console exports the active window for everyone and for the selected member', async () => {
    const { page, errors, exportRequests } = await open('/?view=console');
    const exportIdle = selector => page.waitForFunction(sel => [...document.querySelectorAll(`${sel} button`)].every(button => !button.disabled), {}, selector);
    await page.waitForSelector('.console-toolbar .usage-export');
    await clickText(page, '.console-toolbar .usage-export button', 'Export CSV');
    await page.waitForNetworkIdle();
    assert.deepEqual(exportRequests, [{ path: '/api/console/usage-export', query: { hours: '168', format: 'csv' } }]);
    await page.select('.console-toolbar select', '720');
    await exportIdle('.console-toolbar .usage-export');
    await clickText(page, '.console-toolbar .usage-export button', 'Export JSON');
    await page.waitForNetworkIdle();
    assert.deepEqual(exportRequests[1], { path: '/api/console/usage-export', query: { hours: '720', format: 'json' } });
    await page.evaluate(() => [...document.querySelectorAll('.principal-row')].find(row => row.textContent.includes('Sam')).click());
    await page.waitForSelector('.detail-actions .usage-export');
    await clickText(page, '.detail-actions .usage-export button', 'Export CSV');
    await page.waitForNetworkIdle();
    assert.deepEqual(exportRequests[2], { path: '/api/console/usage-export', query: { hours: '720', format: 'csv', principal: 'guest' } });
    assert.equal(await page.$('.usage-export [role="alert"]'), null);
    assert.deepEqual(errors, []);
    await page.close();
  });
  await check('members export only their own usage window', async () => {
    const { page, errors, exportRequests } = await open('/?view=mine', 'my-controls');
    await page.waitForSelector('.signal-panel .usage-export');
    await clickText(page, '.signal-panel .usage-export button', 'Export CSV');
    await page.waitForNetworkIdle();
    assert.deepEqual(exportRequests, [{ path: '/api/me/usage-export', query: { hours: '168', format: 'csv' } }]);
    await page.waitForFunction(() => [...document.querySelectorAll('.signal-panel .usage-export button')].every(button => !button.disabled));
    await clickText(page, '.signal-panel .usage-export button', 'Export JSON');
    await page.waitForNetworkIdle();
    assert.deepEqual(exportRequests[1], { path: '/api/me/usage-export', query: { hours: '168', format: 'json' } });
    assert.equal(await page.$('.usage-export [role="alert"]'), null);
    assert.deepEqual(errors, []);
    await page.close();
  });
  for (const view of ['pulse', 'mine', 'setup', 'passes', 'console', 'runners', 'conversations']) {
    await check(`${view} renders at desktop and mobile widths`, async () => {
      const { page, errors } = await open(`/?view=${view}`);
      await page.waitForNetworkIdle();
      if (view === 'mine') await clickText(page, 'button', 'Edit profile');
      if (view === 'passes') await clickText(page, 'button', 'Create a pass');
      if (view === 'console') await clickText(page, 'button', 'Add member');
      for (const width of [1365, 390]) {
        await page.setViewport({ width, height: 1000 });
        await page.screenshot({ path: `test-results/account-${view}-${width}.png`, fullPage: true });
        assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Page overflows at ${width}px`);
      }
      assert.deepEqual(errors, []);
      await page.close();
    });
  }
  await check('members approve pairings with the machine code and revoke runners', async () => {
    const { page, errors, agentMutations } = await open('/?view=runners', 'my-runners');
    await page.waitForSelector('.pairing-card');
    assert.ok(await page.$eval('.pairing-card', el => el.textContent.includes('smoke-box')));
    assert.equal(await page.$eval('.pairing-card .gold-button', el => el.disabled), true);
    await page.type('.pairing-code input', '000000');
    await clickText(page, '.pairing-card button', 'Approve');
    await page.waitForSelector('.pairing-card [role="alert"]');
    assert.ok(await page.$eval('.pairing-card [role="alert"]', el => el.textContent.includes('machine code does not match')));
    assert.equal(await page.$eval('.pairing-code input', el => el.value), '000000');
    await page.evaluate(() => { const input = document.querySelector('.pairing-code input'); Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(input, '123456'); input.dispatchEvent(new Event('input', { bubbles: true })); });
    await clickText(page, '.pairing-card button', 'Approve');
    await page.waitForFunction(() => document.body.textContent.includes('Approved smoke-box'));
    await page.waitForFunction(() => document.body.textContent.includes('No pending pairings.'));
    await page.waitForFunction(() => [...document.querySelectorAll('.runner-row')].some(row => row.textContent.includes('smoke-box')));
    await clickText(page, '.runner-row button', 'Revoke');
    await page.waitForSelector('.runner-warning');
    await clickText(page, '.runner-row button', 'Confirm revoke');
    await page.waitForFunction(() => document.body.textContent.includes('Revoked desk'));
    await page.waitForFunction(() => [...document.querySelectorAll('.runner-row')].some(row => row.textContent.includes('desk') && row.textContent.includes('revoked')));
    assert.deepEqual(agentMutations.filter(mutation => mutation.path.startsWith('/api/me/runner-pairings/')).map(mutation => mutation.body), [{ decision: 'approve', user_code: '000000' }, { decision: 'approve', user_code: '123456' }]);
    assert.ok(agentMutations.some(mutation => mutation.method === 'DELETE' && mutation.path === '/api/me/runners/r1'));
    for (const width of [1365, 390]) {
      await page.setViewport({ width, height: 1000 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Runners overflows at ${width}px`);
    }
    await page.select('.mobile-nav select', 'conversations');
    await page.waitForFunction(() => document.activeElement?.id === 'main-content');
    await page.waitForFunction(() => document.querySelector('h1')?.textContent === 'Conversations');
    assert.deepEqual(errors, []); await page.close();
  });
  await check('conversations merge history with live deltas and stop on terminal errors', async () => {
    const { page, errors, eventsRequests, historyRequests } = await open('/?view=conversations', 'my-conversations');
    await page.waitForSelector('.conversation-row');
    await page.waitForFunction(() => [...document.querySelectorAll('.transcript .turn-block p')].some(p => p.textContent === 'Hi there'));
    assert.equal(await page.$eval('.transcript .turn-block.user p', el => el.textContent), 'hello');
    assert.ok(await page.$eval('.transcript', el => el.textContent.includes('State: running')));
    assert.ok(await page.$eval('.transcript', el => el.textContent.includes('authentication expired')));
    assert.ok(await page.$eval('.detail-facts', el => el.textContent.includes('desk')));
    assert.equal(await page.$eval('.live-status', el => el.textContent), 'disconnected');
    assert.deepEqual(eventsRequests, ['c1']);
    assert.deepEqual(historyRequests, ['c1']);
    await new Promise(resolve => setTimeout(resolve, 1200));
    assert.deepEqual(eventsRequests, ['c1']);
    await clickText(page, '.live-status-row button', 'Disconnected — Reload');
    await waitFor(() => eventsRequests.length === 2 && historyRequests.length === 2);
    await page.waitForFunction(() => [...document.querySelectorAll('.transcript .turn-block p')].some(p => p.textContent === 'Hi there'));
    assert.deepEqual(eventsRequests, ['c1', 'c1']);
    for (const width of [1365, 390]) {
      await page.setViewport({ width, height: 1000 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Conversations overflows at ${width}px`);
    }
    assert.deepEqual(errors, []); await page.close();
  });
  await check('conversation actions cancel turns, deny approvals, and close sessions', async () => {
    const { page, errors, agentMutations } = await open('/?view=conversations&conversation=c1', 'my-conversations');
    await page.waitForSelector('.approval-card');
    assert.ok(await page.$eval('.approval-card', el => el.textContent.includes('rm -rf build') && el.textContent.includes('Approve in the mobile app.')));
    await clickText(page, '.detail-actions button', 'Cancel turn');
    await waitFor(() => agentMutations.some(mutation => mutation.path === '/api/sessions/s1/turns:cancel'));
    await clickText(page, '.approval-card button', 'Deny');
    await page.waitForFunction(() => !document.querySelector('.approval-card'));
    await clickText(page, '.detail-actions button', 'Close session');
    await clickText(page, '.detail-actions button', 'Confirm close');
    await waitFor(() => agentMutations.some(mutation => mutation.method === 'DELETE' && mutation.path === '/api/sessions/s1'));
    await clickText(page, '.live-status-row button', 'Disconnected — Reload');
    await page.waitForFunction(() => [...document.querySelectorAll('.transcript-banner')].some(el => el.textContent === 'Session closed — user'));
    await page.waitForFunction(() => [...document.querySelectorAll('.detail-actions button')].some(button => button.textContent === 'Delete conversation'));
    assert.equal(await page.$$eval('.detail-actions button', nodes => nodes.some(button => button.textContent === 'Close session')), false);
    assert.deepEqual(agentMutations.find(mutation => mutation.path === '/api/sessions/s1/approvals/a1').body, { decision: 'deny' });
    assert.deepEqual(errors, []); await page.close();
  });
  await check('conversations delete polls until the record disappears', async () => {
    const { page, errors, agentMutations } = await open('/?view=conversations&conversation=c2', 'my-conversations');
    await page.waitForFunction(() => document.querySelector('.detail-facts')?.textContent.includes('closed'));
    await clickText(page, '.detail-actions button', 'Delete conversation');
    await clickText(page, '.detail-actions button', 'Confirm delete');
    await page.waitForFunction(() => document.querySelector('.deleting-badge')?.textContent === 'Deleting…');
    await page.waitForFunction(() => ![...document.querySelectorAll('.conversation-row')].some(row => row.textContent.includes('Refactor pool')), { timeout: 15000 });
    await page.waitForFunction(() => document.querySelector('.conversation-detail')?.textContent.includes('Select a conversation to view its transcript.'));
    assert.equal(await page.evaluate(() => new URL(location.href).searchParams.get('conversation')), null);
    assert.ok(agentMutations.some(mutation => mutation.method === 'DELETE' && mutation.path === '/api/conversations/c2'));
    assert.deepEqual(errors, []); await page.close();
  });
  await check('conversations paginate and switch storage', async () => {
    const { page, errors } = await open('/?view=conversations', 'my-conversations');
    await page.waitForSelector('.conversation-row');
    await clickText(page, '.conversation-roster button', 'Load more');
    await page.waitForFunction(() => [...document.querySelectorAll('.conversation-row')].some(row => row.textContent.includes('Audit export')));
    assert.equal(await page.$('.load-more'), null);
    await clickText(page, '.storage-toggle button', 'Archived');
    await page.waitForFunction(() => document.querySelector('.conversation-roster')?.textContent.includes('No archived conversations.'));
    assert.deepEqual(errors, []); await page.close();
  });
  await check('unrecorded conversation history falls back to the saved preview', async () => {
    const { page, errors } = await open('/?view=conversations', 'my-conversations-fallback');
    await page.waitForSelector('.conversation-row');
    await page.waitForFunction(() => document.querySelector('.conversation-detail .account-message')?.textContent.includes('history was not recorded for this conversation'));
    assert.ok(await page.$eval('.conversation-detail .account-message', el => el.textContent.includes('Showing the saved preview instead.')));
    assert.ok(await page.$eval('.transcript', el => el.textContent.includes('saved question') && el.textContent.includes('saved answer')));
    assert.ok(await page.$eval('.transcript', el => el.textContent.includes('Turn t9 · exit 0 · 12 tokens')));
    await page.waitForFunction(() => [...document.querySelectorAll('.transcript .turn-block p')].some(p => p.textContent === 'live goes on'));
    assert.equal(await page.$eval('.live-status', el => el.textContent), 'disconnected');
    assert.deepEqual(errors, []); await page.close();
  });
  await check('members add and delete their own accounts from the accounts table', async () => {
    const { page, errors } = await open('/?view=accounts', 'my-create');
    await page.waitForSelector('.account-table');
    assert.equal(await page.$$eval('button', nodes => nodes.some(node => ['Reload pool', 'Export accounts', 'Import accounts'].includes(node.textContent))), false);
    await clickText(page, '.account-title-actions button', 'Add account');
    await clickText(page, '.contribution-providers button', 'Kimi');
    await page.type('.contribution-field input', 'synthetic-private-key');
    await page.click('.contribution-dialog .gold-button');
    await page.waitForFunction(() => document.querySelector('.account-table').textContent.includes('new-private-kimi'));
    await page.waitForFunction(() => !document.querySelector('.contribution-dialog'));
    await page.evaluate(() => [...document.querySelectorAll('.account-row')].find(row => row.textContent.includes('new-private-kimi')).click());
    await clickText(page, '.account-inspector button', 'Delete account');
    await clickText(page, '.account-inspector button', 'Confirm delete');
    await page.waitForFunction(() => document.querySelector('.account-message')?.textContent.includes('new-private-kimi deleted') && !document.querySelector('.account-table').textContent.includes('new-private-kimi'));
    assert.ok(await page.$eval('.account-table', el => el.textContent.includes('private-kimi')));
    assert.deepEqual(errors, []);
    await page.close();
  });
  await check('member account authority failures remain explicit', async () => {
    const { page: unavailable } = await open('/?view=accounts', 'my-unavailable', undefined, '[role=alert]');
    await unavailable.waitForFunction(() => document.querySelector('[role=alert]')?.textContent.includes('Account authority unavailable'));
    assert.equal(await unavailable.evaluate(() => document.body.textContent.includes('You have not added any accounts yet.')), false);
    await unavailable.close();
  });
  await check('private account list fits mobile and respects contribution permission', async () => {
    const { page } = await open('/?view=accounts', 'my-disabled');
    await page.waitForFunction(() => document.querySelector('.account-table')?.textContent.includes('private-kimi'));
    assert.equal(await page.$$eval('button', nodes => nodes.some(el => el.textContent === 'Add account')), false);
    for (const width of [390, 768, 1365]) {
      await page.setViewport({ width, height: 900 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Member accounts overflow at ${width}px`);
    }
    await page.close();
  });
  await check('persistent controls save and fit mobile', async () => {
    const { page, errors } = await open('/?view=accounts&account=private-kimi', 'my-controls');
    await clickText(page, 'button', 'Controls and sharing');
    await page.waitForSelector('.governance-form select');
    await page.select('.governance-form select', 'draining');
    await page.type('.governance-form input[maxlength="240"]', 'Finish active conversations');
    await clickText(page, 'button', 'Save account controls');
    await closeGovernanceAfterSave(page);
    await clickText(page, 'button', 'Controls and sharing');
    await page.waitForSelector('.governance-form select');
    assert.equal(await page.$eval('.governance-form select', el => el.value), 'draining');
    for (const width of [390, 768, 1365]) { await page.setViewport({ width, height: 900 }); assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Controls overflow at ${width}px`); }
    assert.deepEqual(errors, []); await page.close();
  });
  await check('sharing loads and updates a saved grant and requires confirmation to revoke', async () => {
    const { page, errors } = await open('/?view=accounts&account=private-kimi', 'my-sharing');
    await clickText(page, 'button', 'Controls and sharing'); await clickText(page, 'button', 'Sharing');
    await page.waitForSelector('.governance-form input[type="datetime-local"]');
    await page.waitForSelector('.grant-save-actions button');
    assert.equal(await page.$eval('.grant-save-actions button', el => el.disabled), true);
    assert.ok(await page.$eval('.grant-save-help', el => el.textContent.includes('Enter a recipient principal ID.') && el.textContent.includes('Set Expires at to a future date and time.') && el.textContent.includes('Enter a grant reason.')));
    for (const width of [390, 768, 1365]) {
      await page.setViewport({ width, height: 900 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Sharing overflows at ${width}px`);
      assert.ok(await page.$eval('.grant-save-actions button', el => el.getBoundingClientRect().height >= 44), `Save action is too small at ${width}px`);
    }
    // Account inspectors also render this form in a narrow column.
    await page.$eval('.governance-panel', el => { el.style.width = '280px'; el.style.maxWidth = '100%'; });
    assert.ok(await page.$eval('.governance-form', el => el.scrollWidth <= el.clientWidth));
    await page.waitForSelector('.governance-form input[type="checkbox"][aria-label="kimi-k2.5"]');
    await page.evaluate(() => { const values = { 'Recipient principal ID': 'guest', 'Expires at': '2099-01-01T12:00', 'Grant reason': 'Team access' }; const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set; for (const label of document.querySelectorAll('.governance-form label')) { const input = label.querySelector('input'); const text = label.firstChild?.textContent; if (input && values[text]) { setter.call(input, values[text]); input.dispatchEvent(new Event('input', { bubbles: true })); } } });
    await page.click('.governance-form input[type="checkbox"][aria-label="kimi-k2.5"]');
    await page.waitForFunction(() => !document.querySelector('.grant-save-actions button').disabled);
    assert.ok(await page.$eval('.grant-save-help', el => el.textContent.includes('Ready to save this account grant.')));
    await page.$eval('.grant-save-actions button', el => el.scrollIntoView({ block: 'center' }));
    await page.click('.grant-save-actions button');
    await closeGovernanceAfterSave(page);
    await clickText(page, 'button', 'Controls and sharing'); await clickText(page, 'button', 'Sharing');
    await clickText(page, 'button', 'Edit account access');
    await page.waitForFunction(() => document.querySelector('.governance-form input[aria-label="kimi-k2.5"]').checked);
    assert.ok(await page.$eval('aside[aria-label="Current account access"]', el => el.textContent.includes('kimi-k2.5')));
    await page.evaluate(() => {
      const label = [...document.querySelectorAll('.governance-form label')].find(el => el.firstChild?.textContent === 'Daily requests');
      const input = label.querySelector('input');
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(input, '200');
      input.dispatchEvent(new Event('input', { bubbles: true }));
    });
    await page.click('.grant-save-actions button');
    await closeGovernanceAfterSave(page);
    await clickText(page, 'button', 'Controls and sharing'); await clickText(page, 'button', 'Sharing');
    await clickText(page, 'button', 'Edit account access');
    await page.waitForFunction(() => [...document.querySelectorAll('.governance-form label')].find(el => el.firstChild?.textContent === 'Daily requests')?.querySelector('input').value === '200');
    await page.evaluate(() => {
      const input = [...document.querySelectorAll('.governance-form label')].find(el => el.firstChild?.textContent === 'Daily requests').querySelector('input');
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(input, '999');
      input.dispatchEvent(new Event('input', { bubbles: true }));
    });
    await page.click('.governance-form input[aria-label="kimi-k2.5"]');
    await page.$eval('[aria-label="Account grants"]', el => el.scrollIntoView({ block: 'start' }));
    await clickText(page, '[aria-label="Account grants"] button', 'Edit account access');
    await page.waitForFunction(() => {
      const form = document.querySelector('[aria-label="Account access editor"]');
      return document.activeElement === form && form.getBoundingClientRect().top >= -1 && form.getBoundingClientRect().top < innerHeight;
    });
    assert.equal(await page.$eval('.governance-form input[aria-label="kimi-k2.5"]', el => el.checked), true);
    assert.equal(await page.evaluate(() => [...document.querySelectorAll('.governance-form label')].find(el => el.firstChild?.textContent === 'Daily requests').querySelector('input').value), '200');
    assert.equal((await page.$$('.governance-form article')).length, 1);
    for (const width of [390, 768, 1365]) {
      await page.setViewport({ width, height: 900 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Sharing edit overflows at ${width}px`);
    }
    await clickText(page, 'button', 'Revoke grant');
    assert.equal(await page.$$eval('.governance-form span', nodes => nodes.some(el => el.textContent === 'Revoked')), false);
    await clickText(page, 'button', 'Confirm revoke');
    await closeGovernanceAfterSave(page);
    await clickText(page, 'button', 'Controls and sharing'); await clickText(page, 'button', 'Sharing');
    await page.waitForFunction(() => document.querySelector('.governance-form')?.textContent.includes('Revoked'));
    assert.deepEqual(errors, []); await page.close();
  });
  await check('sharing identifies and edits a policy blocking a remotely discovered Haiku model', async () => {
    const { page, errors } = await open('/?view=console', 'sharing-policy');
    await clickText(page, 'button', 'Effective policy');
    const effectiveEditor = '.principal-detail .governance-panel';
    await page.waitForSelector(`${effectiveEditor} [aria-label="Allowed models"] input[aria-label="claude-haiku-5-5"]`);
    assert.equal(await page.$eval(`${effectiveEditor} [aria-label="Allowed models"] input[aria-label="claude-sonnet-5-5"]`, el => el.checked), true);
    assert.equal(await page.$eval(`${effectiveEditor} [aria-label="Allowed models"] input[aria-label="claude-haiku-5-5"]`, el => el.checked), false);
    await clickText(page, 'button', 'Share provider accounts');
    await page.waitForSelector('select option[value="claude:private-claude"]');
    await page.evaluate(() => {
      const select = [...document.querySelectorAll('select')].find(el => el.querySelector('option[value="claude:private-claude"]'));
      select.value = 'claude:private-claude';
      select.dispatchEvent(new Event('change', { bubbles: true }));
    });
    await page.waitForFunction(() => document.querySelector('[aria-label="Recipient model policies"] [role="alert"]')?.textContent.includes('claude-haiku-5-5'));
    assert.equal(await page.$eval('[aria-label="Granted models"] input[aria-label="claude-haiku-5-5"]', el => el.checked), true);
    await clickText(page, 'button', 'Edit user policy');
    await page.waitForFunction(() => {
      const editor = document.querySelector('[aria-label="Recipient policy editor"]');
      return document.activeElement === editor && editor.getBoundingClientRect().top >= -1 && editor.getBoundingClientRect().top < innerHeight;
    });
    await page.waitForSelector('[aria-label="Recipient model policies"] [aria-label="Allowed models"] input[aria-label="claude-haiku-5-5"]');
    await page.click('[aria-label="Recipient model policies"] [aria-label="Allowed models"] input[aria-label="claude-haiku-5-5"]');
    await clickText(page, '[aria-label="Recipient policy editor"] button', 'Save policy');
    await page.waitForFunction(() => document.querySelector('[aria-label="Recipient model policies"]')?.textContent.includes('The current user and active credential model policies allow the selected models.'));
    await page.waitForFunction((selector) => document.querySelector(`${selector} [aria-label="Allowed models"] input[aria-label="claude-haiku-5-5"]`)?.checked, {}, effectiveEditor);
    assert.ok(await page.$eval(effectiveEditor, el => el.textContent.includes('Revision 1.')));
    assert.equal(await page.$eval('[aria-label="Granted models"] input[aria-label="claude-haiku-5-5"]', el => el.checked), true);
    for (const width of [390, 768, 1365]) {
      await page.setViewport({ width, height: 900 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Policy conflict editor overflows at ${width}px`);
    }
    assert.deepEqual(errors, []); await page.close();
  });
  await check('provider permissions persist none, Claude only, and allow all', async () => {
    const { page, errors } = await open('/?view=console');
    await clickText(page, 'button', 'Effective policy');
    await page.waitForSelector('.provider-access');
    const providerLabels = await page.$$eval('.provider-access label', nodes => nodes.map(label => label.textContent));
    assert.ok(providerLabels.includes('qwen'), 'Qwen must be available in provider permissions');
    await clickText(page, '.provider-access button', 'Block all providers');
    assert.equal(await page.$$eval('.provider-access input', nodes => nodes.some(input => input.checked)), false);
    await clickText(page, 'button', 'Save policy');
    await page.waitForFunction(() => document.querySelector('.governance-form')?.textContent.includes('Policy saved'));
    await clickText(page, 'button', 'Reload policy');
    await page.waitForFunction(() => document.querySelector('.provider-access')?.textContent.includes('No providers allowed.'));
    await page.evaluate(() => [...document.querySelectorAll('.provider-access label')].find(label => label.textContent === 'Claude').querySelector('input').click());
    await clickText(page, 'button', 'Save policy');
    await page.waitForFunction(() => document.querySelector('.governance-form')?.textContent.includes('Policy saved'));
    await clickText(page, 'button', 'Reload policy');
    await page.waitForFunction(() => [...document.querySelectorAll('.provider-access input')].filter(input => input.checked).length === 1);
    assert.deepEqual(await page.$$eval('.provider-access label', nodes => nodes.filter(label => label.querySelector('input').checked).map(label => label.textContent)), ['Claude']);
    await clickText(page, '.provider-access button', 'Allow all providers');
    await clickText(page, 'button', 'Save policy');
    await page.waitForFunction(() => document.querySelector('.governance-form')?.textContent.includes('Policy saved'));
    await clickText(page, 'button', 'Reload policy');
    await page.waitForFunction(expected => document.querySelectorAll('.provider-access input').length === expected && [...document.querySelectorAll('.provider-access input')].every(input => input.checked), {}, providerLabels.length);
    assert.deepEqual(await page.$$eval('.provider-access label', nodes => nodes.map(label => label.textContent)), providerLabels);
    for (const width of [390, 768, 1365]) {
      await page.setViewport({ width, height: 900 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Provider permissions overflow at ${width}px`);
    }
    await page.screenshot({ path: 'test-results/provider-permissions.png', fullPage: true });
    assert.deepEqual(errors, []); await page.close();
  });
  await check('policy models use checkboxes and save directly with optional preview', async () => {
    const { page, errors } = await open('/?view=console');
    await clickText(page, 'button', 'Effective policy'); await page.waitForSelector('.governance-form');
    await page.waitForSelector('fieldset[aria-label="Allowed models"] input[type="checkbox"]');
    assert.equal(await page.$$eval('button', nodes => nodes.find(el => el.textContent === 'Save policy').disabled), false);
    await page.click('fieldset[aria-label="Allowed models"] input[aria-label="gpt-5.5"]');
    await clickText(page, 'button', 'Save policy');
    await page.waitForFunction(() => document.querySelector('.governance-form')?.textContent.includes('Policy saved'));
    assert.equal(await page.$eval('fieldset[aria-label="Allowed models"] input[aria-label="gpt-5.5"]', el => el.checked), true);
    await clickText(page, 'button', 'Preview policy'); await page.waitForFunction(() => document.querySelector('.governance-form')?.textContent.includes('Sample request allowed'));
    await page.evaluate(() => { const label = [...document.querySelectorAll('label')].find(el => el.textContent.startsWith('Sample model')); const input = label.querySelector('input'); Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(input, 'gpt-5.5'); input.dispatchEvent(new Event('input', { bubbles: true })); });
    assert.equal(await page.$$eval('button', nodes => nodes.find(el => el.textContent === 'Save policy').disabled), false);
    assert.equal(await page.$eval('.governance-form', el => el.textContent.includes('Sample request allowed')), false);
    await clickText(page, 'button', 'Preview policy'); await page.waitForFunction(() => document.querySelector('.governance-form')?.textContent.includes('Sample request allowed')); await clickText(page, 'button', 'Save policy');
    await page.waitForFunction(() => document.querySelector('.governance-form')?.textContent.includes('Revision 2.'));
    for (const width of [390, 768, 1365]) { await page.setViewport({ width, height: 900 }); assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `Policy editor overflows at ${width}px`); }
    assert.deepEqual(errors, []); await page.close();
  });
  await check('charts load on scroll and expose keyboard-readable values on mobile', async () => {
    // Load at mobile width so the chart starts below the fold instead of latching visible at desktop width.
    const { page, errors } = await open('/?view=mine', 'chart-data', { width: 390, height: 700 });
    await page.waitForSelector('.chart-placeholder');
    assert.equal(await page.$('.chart-stage canvas'), null);
    await page.$eval('.chart-stage', node => node.scrollIntoView());
    await page.waitForSelector('.chart-stage canvas');
    await page.focus('.chart-data summary'); await page.keyboard.press('Enter');
    await page.waitForSelector('.chart-data[open] table');
    assert.ok(await page.$eval('.chart-data table', node => node.textContent.includes('100')));
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
    await page.select('.mobile-nav select', 'setup');
    await page.waitForFunction(() => document.activeElement?.id === 'main-content');
    assert.deepEqual(errors, []); await page.close();
  });
  await check('pool status provider lanes fit every width', async () => {
    const overflows = [];
    for (const width of [390, 600, 761, 768, 900, 1024, 1121, 1200, 1280, 1365]) {
      const { page, errors } = await open('/?view=pulse', 'antigravity-update', { width, height: 900 }, '.provider-lane');
      const measured = await page.evaluate(() => ({ page: document.documentElement.scrollWidth, lanes: document.querySelector('.provider-lanes').scrollWidth, room: document.querySelector('.provider-lanes').clientWidth }));
      if (measured.page > width || measured.lanes > measured.room) overflows.push(`${width}px: page ${measured.page}, lanes ${measured.lanes} in ${measured.room}`);
      if (width === 768) await page.screenshot({ path: 'test-results/pulse-provider-lanes-768.png' });
      assert.deepEqual(errors, []); await page.close();
    }
    assert.deepEqual(overflows, []);
  });
  await check('operator home warns about a newer Antigravity CLI and the notice fits', async () => {
    for (const width of [390, 768, 1365]) {
      const { page, errors } = await open('/?view=pulse', 'antigravity-update', { width, height: 900 }, '.signal-toast');
      assert.match(await page.$eval('.signal-toast', el => el.textContent), /Antigravity CLI 1\.5\.27 is out/);
      // The notice is fixed over the page: it must not widen the document,
      // whatever the page underneath does at this width.
      const widths = await page.evaluate(() => {
        const withNotice = document.documentElement.scrollWidth;
        const notice = document.querySelector('.signal-toast');
        const marker = document.createComment('notice');
        notice.replaceWith(marker);
        const withoutNotice = document.documentElement.scrollWidth;
        marker.replaceWith(notice);
        return { withNotice, withoutNotice };
      });
      assert.equal(widths.withNotice, widths.withoutNotice, `Notice widens the page at ${width}px`);
      const box = await page.$eval('.signal-toast', el => { const r = el.getBoundingClientRect(); return { left: r.left, right: r.right }; });
      assert.ok(box.left >= 0 && box.right <= width, `Notice leaves the viewport at ${width}px`);
      await page.waitForFunction(() => document.querySelector('.signal-toast').getAnimations().every(animation => animation.playState === 'finished'));
      const covers = await page.evaluate(() => {
        const notice = document.querySelector('.signal-toast').getBoundingClientRect();
        return [...document.querySelectorAll('.mobile-nav select, .signal-nav .nav-item, .command-rail button')].filter(control => {
          const box = control.getBoundingClientRect();
          return box.width > 0 && box.height > 0 && box.left < notice.right && box.right > notice.left && box.top < notice.bottom && box.bottom > notice.top;
        }).length;
      });
      assert.equal(covers, 0, `Notice covers navigation at ${width}px`);
      await page.screenshot({ path: `test-results/antigravity-update-${width}.png` });
      await page.click('.signal-toast button');
      await page.waitForFunction(() => !document.querySelector('.signal-toast'));
      assert.deepEqual(errors, []); await page.close();
    }
  });
  await check('sign-in renders and retains input on failure', async () => {
    const { page } = await open('/', 'signed-out');
    await page.type('input[autocomplete="username"]', 'alex@example.test');
    await page.type('input[type="password"]', 'fixture-password');
    await page.click('.threshold-submit');
    await page.waitForSelector('[role="alert"]');
    assert.equal(await page.$eval('input[autocomplete="username"]', el => el.value), 'alex@example.test');
    await page.screenshot({ path: 'test-results/account-signin.png', fullPage: true });
    await page.close();
  });
} finally { await browser.close(); }
if (failures.length) process.exitCode = 1;
