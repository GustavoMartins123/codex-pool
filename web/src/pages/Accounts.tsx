import { PlanSharingControl } from "../components/PlanSharingControl";
import { familyPlan, planLabel } from "../planDisplay";
import { AccountContribution } from "../components/AccountContribution";
import { AccountGovernance } from "../components/AccountGovernance";
import { AccountShare, SharedWithMe } from "../components/AccountShare";
import { OwnedAccountOperatorAccess } from "../components/OperatorAccountAccess";
import { QwenCreditBalance, QwenCreditManager } from "../components/QwenTokenPlan";
import { WorkspaceLabelEditor } from "../components/WorkspaceLabelEditor";
import { Sparkline } from "../charts";
import { type AccountStats, type AdminAccount, type PoolStats } from "../types";
import { type AccountSortKey } from "../accountSort";
import { updateURL } from "../navigation";
import { zaiAccountHint, zaiAccountSummary, zaiCanRelogin } from "../zaiAccount";
import { type WorkspaceGroup, summarizeWorkspace, workspaceColor, workspaceDisplayName } from "../workspaceGroups";
import { AccountQuotaWindows, AccountResetWindows, CodexBillingCycle, Instrument, QuotaFamilyBreakdown, ResetCreditExpirations, SignalSkeleton, WeeklyPace, accountThroughput, classNames, compact, focusedQuotaAccount, formatAPIValue, formatAdmission, formatReset, formatTokens, money, providerDisplay, accountEmailLabel } from "../ui";
import { type CSSProperties, type UIEvent, useEffect, useLayoutEffect, useRef } from "react";

import { QUOTA_SHARE_PROVIDERS, useAccountsViewModel, type AccountAction } from "./Accounts.viewmodel";



const VERIFY_STATUS_LABELS: Record<string, string> = {
  healthy: "Access healthy",
  banned: "Banned — Terms of Service violation",
  needs_verification: "Verification required",
  revoked: "Access revoked",
  quota_exhausted: "Quota exhausted",
  rate_limited: "Rate limited — cooling down",
  error: "Access check failed",
};

type ArmedAccountAction = { accountID: string; kind: AccountAction } | null;


export function isArmedAccountAction(action: ArmedAccountAction, accountID: string, kind: AccountAction) {
  return action?.accountID === accountID && action.kind === kind;
}


// One accounts screen for operators and members. The server scopes the rows
// (members get only the accounts they own); pool-wide tools stay operator-only.
export function Accounts({ stats, adminAccounts, onAccountsChanged, operator = false, canContribute = operator }: {
  stats: PoolStats | null;
  adminAccounts: AdminAccount[];
  onAccountsChanged: () => Promise<void>;
  operator?: boolean;
  canContribute?: boolean;
}) {
  const importInput = useRef<HTMLInputElement | null>(null);
  const inspectorRef = useRef<HTMLElement | null>(null);
  const closeRef = useRef<HTMLButtonElement | null>(null);
  const accountTriggerRef = useRef<HTMLButtonElement | null>(null);
  const {
    selected,
    query,
    attentionOnly,
    sort,
    groupByWorkspace,
    collapsedWorkspaces,
    editingWorkspace,
    mobileInspector,
    contributing,
    reloginAccountID,
    reloginProvider,
    action,
    busy,
    message,
    verifying,
    exporting,
    importing,
    verifyResults,
    setQuery,
    setAttentionOnly,
    setGroupByWorkspace,
    setEditingWorkspace,
    setContributing,
    setReloginAccountID,
    setReloginProvider,
    selectAccount,
    closeInspector,
    toggleWorkspace,
    setSort,
    adminFor,
    displayID,
    filteredAccounts,
    listEntries,
    attentionCount,
    selectedAdmin,
    selectedAccount,
    selectedVerificationURL,
    selectedVerifyResult,
    selectedVerifyLink,
    canVerifyAll,
    toggleAction,
    perform,
    reloadPool,
    exportAccountList,
    importAccountList,
    verifyAccess,
    verifyAll,
    awaitVerification,
    nextAccountSort,
  } = useAccountsViewModel({
    stats,
    adminAccounts,
    onAccountsChanged,
    focusAccountTrigger: () => window.requestAnimationFrame(() => accountTriggerRef.current?.focus()),
  });
  // Inspector scroll lives in memory only, per account, so a refresh or a switch between profiles keeps the reader's place.
  const inspectorScroll = useRef(new Map<string, number>());
  const rememberInspectorScroll = (event: UIEvent<HTMLElement>) => {
    if (selected) inspectorScroll.current.set(selected, event.currentTarget.scrollTop);
  };
  useLayoutEffect(() => {
    const node = inspectorRef.current;
    if (!node || !selected) return;
    const saved = inspectorScroll.current.get(selected) ?? 0;
    if (node.scrollTop !== saved) node.scrollTop = saved;
  });

  useEffect(() => {
    if (!selected || !mobileInspector) return;

    const previousOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    window.requestAnimationFrame(() => closeRef.current?.focus({ preventScroll: true }));

    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        event.preventDefault();
        closeInspector();
        return;
      }
      if (event.key !== "Tab" || !inspectorRef.current) return;

      const focusable = [...inspectorRef.current.querySelectorAll<HTMLElement>('button:not([disabled]), [href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])')].filter(element => element.getClientRects().length > 0);
      if (focusable.length === 0) return;
      const first = focusable[0];
      const last = focusable[focusable.length - 1];
      if (event.shiftKey && document.activeElement === first) {
        event.preventDefault();
        last.focus();
      } else if (!inspectorRef.current.contains(document.activeElement) || !event.shiftKey && document.activeElement === last) {
        event.preventDefault();
        first.focus();
      }
    };

    document.addEventListener("keydown", handleKeyDown);
    return () => {
      document.body.style.overflow = previousOverflow;
      document.removeEventListener("keydown", handleKeyDown);
    };
  }, [closeInspector, mobileInspector, selected]);

  useEffect(() => {
    if (!selected || mobileInspector) return;
    const frame = requestAnimationFrame(() => closeRef.current?.focus({ preventScroll: true }));
    const closeOnEscape = (event: KeyboardEvent) => {
      if (event.key === "Escape") { event.preventDefault(); closeInspector(); }
    };
    document.addEventListener("keydown", closeOnEscape);
    return () => { cancelAnimationFrame(frame); document.removeEventListener("keydown", closeOnEscape); };
  }, [closeInspector, mobileInspector, selected]);

  if (!stats) return <SignalSkeleton />;
  const sortHeader = (key: AccountSortKey, label: string) => {
    const active = sort?.key === key;
    return (
      <button
        type="button"
        className={classNames("sort-header", active && "active")}
        aria-label={`Sort by ${label.toLowerCase()}`}
        onClick={() => setSort(nextAccountSort(key))}
      >{label}<i aria-hidden="true">{active ? (sort.direction === "asc" ? "▲" : "▼") : "↕"}</i></button>
    );
  };
  const ariaSort = (key: AccountSortKey) => sort?.key === key ? (sort.direction === "asc" ? "ascending" : "descending") : undefined;
  // Inside a workspace group the header already names the workspace, so rows carry only its colour.
  const renderAccountRow = (account: AccountStats, inGroup = false) => {
    const adminMatch = adminFor(account);
    const stripe = workspaceColor(adminMatch?.workspace_color);
    const rowID = adminMatch?.id ?? account.id;
    const provider = providerDisplay(account.type);
    return (
      <button
        className={classNames("account-row", selected === rowID && "selected", stripe && "has-workspace")}
        key={account.id}
        onClick={(event) => {
          accountTriggerRef.current = event.currentTarget;
          updateURL({ account: rowID }, "push");
          selectAccount(rowID);
        }}
        style={{ "--provider": provider.color, ...(stripe ? { "--workspace": stripe } : {}) } as CSSProperties}
        aria-label={`Open ${provider.label} ${planLabel(account)}${familyPlan(account) ? " family plan" : ""} details`}
      >
        <span className="account-identity"><i className="provider-mark" aria-hidden="true" /><b>{provider.label}</b><small><em>{planLabel(account)}</em>{familyPlan(account) && <span className="plan-chip">Family</span>}<span>{adminMatch?.id ?? account.id}</span>{!inGroup && adminMatch?.workspace_name && <span className="workspace-chip">{adminMatch.workspace_name}</span>}</small></span>
        <span className={`state ${account.status}`} data-label="State">{account.status === "dead" ? "offline" : account.status === "verification_required" ? "revalidation" : account.status === "needs_login" ? "relogin" : account.status}</span>
        <span className="account-pace" data-label="Weekly pace"><WeeklyPace account={focusedQuotaAccount(account)} /></span>
        <span className="account-windows" data-label="Reset windows">
          <AccountQuotaWindows account={account} />
        </span>
        <span data-label="24h burn">{formatTokens(accountThroughput(account))}</span>
        <strong data-label="API value">{formatAPIValue(account.api_cost_estimate)}</strong>
        <span className="account-spark" aria-hidden="true"><Sparkline data={[0, account.total_input_tokens, accountThroughput(account), account.total_output_tokens]} color={provider.dither} /></span>
      </button>
    );
  };
  const renderWorkspaceGroup = (group: WorkspaceGroup) => {
    const collapsed = collapsedWorkspaces.has(group.id) && !group.accounts.some((account) => displayID(account) === selected);
    const summary = summarizeWorkspace(group.accounts);
    const label = workspaceDisplayName(group.id, group.name);
    const color = workspaceColor(group.color);
    return (
      <section key={`workspace-${group.id}`} className={classNames("workspace-group", color && "has-workspace")} style={color ? { "--workspace": color } as CSSProperties : undefined} aria-label={`Workspace ${label}`}>
        <div className="workspace-group-head">
          <button type="button" className="workspace-group-toggle" aria-expanded={!collapsed} onClick={() => toggleWorkspace(group.id)}>
            <i aria-hidden="true">{collapsed ? "▸" : "▾"}</i>
            <b>{label}</b>
            <small>
              <span>{summary.count} account{summary.count === 1 ? "" : "s"}</span>
              {summary.weeklyUsedPct !== null && <span>weekly avg {Math.round(summary.weeklyUsedPct)}%</span>}
              {summary.nextResetMinutes !== null && <span>next reset {formatReset(summary.nextResetMinutes)}</span>}
            </small>
          </button>
          {operator && editingWorkspace !== group.id && <button type="button" className="workspace-group-edit" onClick={() => setEditingWorkspace(group.id)} aria-label={`Edit workspace ${label}`}>Edit</button>}
        </div>
        {operator && editingWorkspace === group.id && (
          <WorkspaceLabelEditor key={`${group.id}-${group.name ?? ""}-${group.color ?? ""}`} workspaceID={group.id} name={group.name} color={group.color} onSaved={onAccountsChanged} onCancel={() => setEditingWorkspace(null)} />
        )}
        {!collapsed && group.accounts.map((account) => renderAccountRow(account, true))}
      </section>
    );
  };
  return (
    <div className="signal-view accounts-view">
      <div className="view-title account-title">
        <h1>Accounts</h1>
        <div className="account-title-actions">
          {canContribute && <button className="contribute-button" onClick={() => { setReloginAccountID(null); setReloginProvider("codex"); setContributing(true); }}>{operator ? "Add pool account" : "Add account"}</button>}
          {operator && <button className="operator-badge" disabled={busy || exporting || importing} onClick={exportAccountList} title="Download the list of sign-in accounts, encrypted and without any credential. Another pool with the same secret can import it.">{exporting ? "Exporting…" : "Export accounts"}</button>}
          {operator && <button className="operator-badge" disabled={busy || exporting || importing} onClick={() => importInput.current?.click()} title="Add every account of an exported list as waiting for its sign-in. Accounts already present are left alone.">{importing ? "Importing…" : "Import accounts"}</button>}
          <input ref={importInput} type="file" accept="application/json,.json" hidden onChange={importAccountList} aria-label="Account list to import" />
          {operator && <button className="operator-badge" disabled={busy} onClick={reloadPool}>{busy ? "Reloading…" : "Reload pool"}</button>}
          {canVerifyAll && <button className="operator-badge" disabled={busy || verifying !== null} onClick={verifyAll} title="Probe every manageable account for bans or lost access. No generation cost.">{verifying === "all" ? "Verifying…" : "Verify all accounts"}</button>}
        </div>
      </div>
      {message && <div className={classNames("account-message", message.tone)} role="status" aria-live="polite">{message.text}</div>}
      <section className="account-filters" aria-label="Filter accounts">
        <label><span>Search accounts</span><input value={query} onChange={(event) => setQuery(event.target.value)} placeholder="Provider, plan, or account ID" /></label>
        <div>
          <button className={!attentionOnly ? "active" : ""} aria-pressed={!attentionOnly} onClick={() => { updateURL({ accounts: null }, "push"); setAttentionOnly(false); }}>All <b>{stats.accounts.length}</b></button>
          <button className={attentionOnly ? "active" : ""} aria-pressed={attentionOnly} onClick={() => { updateURL({ accounts: "attention" }, "push"); setAttentionOnly(true); }}>Needs attention <b>{attentionCount}</b></button>
          <button className={groupByWorkspace ? "active" : ""} aria-pressed={groupByWorkspace} onClick={() => setGroupByWorkspace((current) => !current)} title="Group Codex accounts that share a ChatGPT workspace">Group by workspace</button>
        </div>
      </section>
      <div className={classNames("accounts-layout", selected && "inspecting")}>
        <div className="account-table" role="list" aria-label="Provider accounts" aria-hidden={mobileInspector && Boolean(selected) ? true : undefined}>
          <div className="account-row account-head" role="presentation">
            <span className="sort-group">{sortHeader("provider", "Provider")}{sortHeader("plan", "Plan")}{sortHeader("account", "Account")}</span>
            <span aria-sort={ariaSort("state")}>{sortHeader("state", "State")}</span>
            <span aria-sort={ariaSort("pace")}>{sortHeader("pace", "Weekly pace")}</span>
            <span aria-sort={ariaSort("reset")}>{sortHeader("reset", "Reset windows")}</span>
            <span aria-sort={ariaSort("burn")}>{sortHeader("burn", "24h burn")}</span>
            <span aria-sort={ariaSort("value")}>{sortHeader("value", "API value")}</span>
            <span aria-hidden="true">Trend</span>
          </div>
          {filteredAccounts.length === 0 && <div className="empty-state">{stats.accounts.length === 0 ? (operator ? "No provider accounts are connected." : "You have not added any accounts yet.") : "No accounts match this filter."}</div>}
          {listEntries.map((entry) => entry.kind === "account"
            ? renderAccountRow(entry.account)
            : renderWorkspaceGroup(entry.group))}
        </div>
        {selected && (
          <aside
            ref={inspectorRef}
            onScroll={rememberInspectorScroll}
            className="account-inspector"
            role={mobileInspector ? "dialog" : "complementary"}
            aria-modal={mobileInspector ? true : undefined}
            aria-label={selectedAccount ? `Account details for ${selectedAdmin?.id ?? selectedAccount.id}` : "Account details"}
          >
            <button ref={closeRef} className="inspector-close" onClick={closeInspector} aria-label="Close account details">Close</button>
            {selectedAccount ? (
              <>
                <span className="inspector-code">Account details</span>
                <h2 id="account-inspector-title">{selectedAdmin?.id ?? selectedAccount.id}</h2>
                <div className="inspector-provider" style={{ color: providerDisplay(selectedAccount.type).color }}>{providerDisplay(selectedAccount.type).label} · {planLabel(selectedAccount)}{familyPlan(selectedAccount) && <span className="plan-chip">Family plan</span>}</div>
                {selectedAdmin?.can_manage && selectedAccount.type === "antigravity" && (
                  <PlanSharingControl key={`plan-sharing:${selectedAdmin.id}`} accountID={selectedAdmin.id} sharing={selectedAdmin.plan_sharing} onChanged={onAccountsChanged} />
                )}
                {selectedAdmin?.workspace_id && (
                  <section className="inspector-workspace" aria-label="Workspace" style={{ "--workspace": workspaceColor(selectedAdmin.workspace_color) ?? "var(--rule)" } as CSSProperties}>
                    <header><span>Workspace</span><strong>{workspaceDisplayName(selectedAdmin.workspace_id, selectedAdmin.workspace_name)}</strong></header>
                    {operator && (
                      <details>
                        <summary>Name and color</summary>
                        <WorkspaceLabelEditor
                          key={`${selectedAdmin.workspace_id}-${selectedAdmin.workspace_name ?? ""}-${selectedAdmin.workspace_color ?? ""}`}
                          workspaceID={selectedAdmin.workspace_id}
                          name={selectedAdmin.workspace_name}
                          color={selectedAdmin.workspace_color}
                          onSaved={onAccountsChanged}
                        />
                      </details>
                    )}
                    <small>Every account signed in to this ChatGPT workspace shares the label.</small>
                  </section>
                )}
                {(selectedAdmin?.needs_login || selectedAccount.status === "needs_login") && (
                  <div className="inspector-alert" role="alert">
                    <b>{selectedAdmin?.awaiting_login ? "Imported without credentials — sign in to activate" : "Credentials rejected — relogin required"}</b>
                    {!selectedAdmin?.awaiting_login && (selectedAdmin?.auth_error || selectedAccount.auth_error) && <span>{selectedAdmin?.auth_error || selectedAccount.auth_error}</span>}
                    <small>{selectedAdmin?.can_manage ? (selectedAdmin.awaiting_login ? "This account holds no credential and never serves requests. Use Sign in below with the account it lists." : selectedAdmin.dead ? "The provider ended this session, so the account no longer serves requests. Use Relogin account below to restore it." : "The access token can keep serving requests, but this account will go offline when it expires. Use Relogin account below to restore it.") : "The account owner needs to sign in again to restore this account."}</small>
                  </div>
                )}
                <div className="account-admission">Added {formatAdmission(selectedAccount.account_added_at)} · Spend {money.format(selectedAccount.subscription_spend)}</div>
                <div className="inspector-windows" aria-label="Account usage reset windows">
                  <AccountResetWindows account={focusedQuotaAccount(selectedAccount)} />
                </div>
                {(selectedAccount.quota_families?.length ?? 0) > 0 && (
                  <section className="inspector-quota-families" aria-label="Quota by model family">
                    <header><span>Quota by model family</span></header>
                    <QuotaFamilyBreakdown account={selectedAccount} />
                    <small>The windows above follow the Gemini quota; each family draws from its own buckets.</small>
                  </section>
                )}
                {selectedAccount.type === "qwen" && <QwenCreditBalance credits={selectedAccount.token_plan_credits} error={selectedAccount.token_plan_credits_error} />}
                {selectedAccount.type === "codex" && (
                  <section className="inspector-reset-credits" aria-label="Banked usage resets">
                    <header><span>Banked usage resets</span><strong>{selectedAccount.reset_credits_known ? selectedAccount.reset_credits_available ?? 0 : "—"}</strong></header>
                    <div>{selectedAccount.reset_credits_known ? <ResetCreditExpirations account={selectedAccount} /> : <span>Reset credit data is not reported.</span>}</div>
                    <small>Expiration times use your local timezone.</small>
                    {selectedAdmin?.can_consume_reset && (
                      <div className="reset-consume">
                        <button
                          disabled={busy || (Boolean(selectedAccount.reset_credits_known) && !selectedAccount.reset_credits_available)}
                          className={isArmedAccountAction(action, selectedAdmin.id, "consume-reset") ? "confirm" : ""}
                          onClick={() => perform("consume-reset")}
                        >{isArmedAccountAction(action, selectedAdmin.id, "consume-reset") ? "Confirm consume" : "Consume banked reset"}</button>
                        <small>Spends the soonest-expiring banked reset on this account. This cannot be undone.</small>
                      </div>
                    )}
                  </section>
                )}
                {selectedAccount.type === "codex" && <CodexBillingCycle account={selectedAccount} />}
                <div className="inspector-metrics">
                  <Instrument label="24h burn" value={formatTokens(accountThroughput(selectedAccount))} accent />
                  <Instrument label="Cache hit rate" value={`${selectedAccount.cache_hit_rate_pct.toFixed(1)}%`} />
                  <Instrument label="API-equivalent value" value={money.format(selectedAccount.api_cost_estimate)} />
                  <Instrument label="Return on cost" value={selectedAccount.subscription_spend ? `${selectedAccount.roi.toFixed(2)}×` : "—"} />
                </div>
                {selectedAdmin ? (
                  <>
                    <span className="inspector-code operator-section">{operator ? "Operator controls" : "Account controls"} · {selectedAdmin.id}</span>
                    <div className="inspector-metrics operator-metrics">
                      <Instrument label="Score" value={selectedAdmin.score.toFixed(2)} accent />
                      <Instrument label="Penalty" value={selectedAdmin.penalty.toFixed(1)} danger={selectedAdmin.penalty > 2} />
                      <Instrument label="In flight" value={String(selectedAdmin.inflight)} />
                      <Instrument label="Primary" value={selectedAdmin.is_primary ? "Yes" : "No"} />
                    </div>
                    <pre className="score-trace">{selectedAdmin.score_tooltip || "No score detail is available."}</pre>
                    {selectedVerifyResult && (
                      <div className={classNames("verify-result", selectedVerifyResult.status)} role="status">
                        <b>{VERIFY_STATUS_LABELS[selectedVerifyResult.status] ?? selectedVerifyResult.status}</b>
                        {selectedVerifyResult.detail && <span>{selectedVerifyResult.detail}</span>}
                        {selectedVerifyLink && <a href={selectedVerifyLink} target="_blank" rel="noreferrer" onClick={() => awaitVerification(selectedAdmin.id, selectedAdmin.can_verify)}>{selectedVerifyResult.status === "banned" ? "Open appeal form" : "Open verification"}</a>}
                        <small>Checked {new Date(selectedVerifyResult.checked_at).toLocaleString()}</small>
                      </div>
                    )}
                    {!selectedAdmin.can_manage && <p>{selectedAdmin.shared_by ? `Shared with you by ${selectedAdmin.shared_by}.` : "You have use access."} Account management remains with the owner.</p>}
                    {!selectedAdmin.can_manage && <SharedWithMe key={`shared:${selectedAccount.type}:${selectedAdmin.public_id}`} provider={selectedAccount.type} id={selectedAdmin.public_id} />}
                    {selectedAdmin.can_manage && QUOTA_SHARE_PROVIDERS.has(selectedAccount.type) && <AccountShare key={`share:${selectedAccount.type}:${selectedAdmin.id}`} provider={selectedAccount.type} id={selectedAdmin.id} onChanged={onAccountsChanged} />}
                    {selectedAdmin.can_manage && <AccountGovernance key={`${selectedAccount.type}:${selectedAdmin.id}`} provider={selectedAccount.type} id={selectedAdmin.id} onChanged={onAccountsChanged} />}
                    {selectedAdmin.owned && !operator && <OwnedAccountOperatorAccess key={`operator-access:${selectedAdmin.id}`} provider={selectedAccount.type} id={selectedAdmin.id} />}
                    {selectedAdmin.can_manage && selectedAccount.type === "qwen" && <QwenCreditManager key={`qwen-credits:${selectedAdmin.id}`} id={selectedAdmin.id} onChanged={onAccountsChanged} />}
                    {selectedAccount.type === "zai" && zaiAccountSummary(selectedAdmin) && <p className="account-identity-hint">{zaiAccountSummary(selectedAdmin)}{zaiAccountHint(selectedAdmin) ? ` · ${zaiAccountHint(selectedAdmin)}` : ""}</p>}
                    {selectedAdmin.email && <p className="account-identity-hint">{accountEmailLabel(selectedAccount.type)}: {selectedAdmin.email}{selectedAccount.type === "antigravity" && selectedVerificationURL ? " · complete Google's verification for this account; the pool checks it again when you come back to this tab" : ""}</p>}
                    {selectedAdmin.can_manage && <div className="operator-actions">
                      {toggleAction && <button disabled={busy} className={isArmedAccountAction(action, selectedAdmin.id, toggleAction) ? "confirm" : ""} onClick={() => perform(toggleAction)}>{isArmedAccountAction(action, selectedAdmin.id, toggleAction) ? `Confirm ${selectedAdmin.disabled ? "enable" : "disable"}` : selectedAdmin.disabled ? "Enable account" : "Disable account"}</button>}
                      <button disabled={busy || !selectedAdmin.dead} className={isArmedAccountAction(action, selectedAdmin.id, "resurrect") ? "confirm" : ""} onClick={() => perform("resurrect")}>{isArmedAccountAction(action, selectedAdmin.id, "resurrect") ? "Confirm restore" : "Restore offline account"}</button>
                      <button disabled={busy} className={isArmedAccountAction(action, selectedAdmin.id, "refresh") ? "confirm" : ""} onClick={() => perform("refresh")}>{isArmedAccountAction(action, selectedAdmin.id, "refresh") ? "Confirm refresh" : "Refresh credentials"}</button>
                      {selectedAccount.type === "antigravity" && selectedVerificationURL && <a className="verification-link" href={selectedVerificationURL} target="_blank" rel="noreferrer" onClick={() => awaitVerification(selectedAdmin.id, selectedAdmin.can_verify)} title={selectedAdmin.email ? `Google verification pinned to ${selectedAdmin.email}. If that account is not signed in here, Google will ask for its password instead of reusing another account in the browser.` : "Open the Google verification flow."}>{selectedAdmin.email ? `Verify ${selectedAdmin.email}` : "Open Google verification"}</a>}
                      {(selectedAccount.type === "codex" || selectedAccount.type === "claude" || selectedAccount.type === "antigravity" || (selectedAccount.type === "zai" && zaiCanRelogin(selectedAdmin))) && <button disabled={busy} onClick={() => { setReloginAccountID(selectedAdmin.id); setReloginProvider(selectedAccount.type === "antigravity" ? "antigravity" : selectedAccount.type === "claude" ? "claude" : selectedAccount.type === "zai" ? "zai" : "codex"); setContributing(true); }}>{selectedAdmin.awaiting_login ? "Sign in" : selectedAccount.type === "antigravity" ? "Relogin / revalidate" : "Relogin account"}</button>}
                      {selectedAdmin.can_verify && <button disabled={busy || verifying !== null} onClick={() => verifyAccess(selectedAdmin.id)} title="Probe the provider for bans or lost access. No generation cost.">{verifying === selectedAdmin.id ? "Verifying…" : "Verify access"}</button>}
                      <button disabled={busy} className={classNames("danger-action", isArmedAccountAction(action, selectedAdmin.id, "delete") && "confirm")} onClick={() => perform("delete")} title="Permanently removes the credential, access grants and stored usage for this account.">{isArmedAccountAction(action, selectedAdmin.id, "delete") ? "Confirm delete" : "Delete account"}</button>
                    </div>}

                  </>
                ) : null}
              </>
            ) : null}
          </aside>
        )}
      </div>
      {contributing && <AccountContribution reloginAccountID={reloginAccountID ?? undefined} reloginProvider={reloginProvider} onClose={() => setContributing(false)} onAdded={async () => { await onAccountsChanged(); setContributing(false); }} />}
    </div>
  );
}
