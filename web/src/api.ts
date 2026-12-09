import type { AuthenticationResponseJSON, PublicKeyCredentialCreationOptionsJSON, PublicKeyCredentialRequestOptionsJSON, RegistrationResponseJSON } from "@simplewebauthn/browser";
import type { AccountsImportResult, AdminAccount, ClientCredential, ConsolePrincipal, GuestPass, ModelCatalog, PasskeyCredential, PassportAuditEntry, PassportPrincipal, PassportUsagePoint, PoolStats, RecentError, SignalAnalytics, TokenPlanCredits } from "./types";

import { validCompatibility } from "./compatibility";

export async function importModelVerification(verification: unknown): Promise<void> {
  await decode(await fetch("/api/console/model-verifications", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() }, body: JSON.stringify(verification) }));
}

function csrfToken() {
  return document.cookie.split("; ").find((part) => part.startsWith("pool_csrf="))?.split("=").slice(1).join("=") ?? "";
}

export async function loadAuthConfig(): Promise<{ operator_exists: boolean }> {
  return decode(await fetch("/api/auth/config", { credentials: "same-origin" }));
}
export async function operatorBootstrap(username: string, email: string, password: string, adminToken: string, displayName = ""): Promise<PassportPrincipal> {
  const result = await decode<{ principal: PassportPrincipal }>(await fetch("/api/setup/operator", {
    method: "POST", headers: { "Content-Type": "application/json", "X-Admin-Token": adminToken.trim() }, credentials: "same-origin",
    body: JSON.stringify({ username: username.trim(), email: email.trim(), password, display_name: displayName.trim() }),
  }));
  return result.principal;
}
export async function passportLogin(email: string, password: string): Promise<PassportPrincipal> {
  const result = await decode<{ principal: PassportPrincipal }>(await fetch("/api/auth/login", {
    method: "POST", headers: { "Content-Type": "application/json" }, credentials: "same-origin",
    body: JSON.stringify({ email, password }),
  }));
  return result.principal;
}
export async function beginPasskeyLogin(): Promise<{ challenge_id: string; options: PublicKeyCredentialRequestOptionsJSON }> {
  return decode(await fetch("/api/auth/passkey/begin", { method: "POST", credentials: "same-origin" }));
}
export async function finishPasskeyLogin(challengeID: string, credential: AuthenticationResponseJSON): Promise<PassportPrincipal> {
  const result = await decode<{ principal: PassportPrincipal }>(await fetch("/api/auth/passkey/finish", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-WebAuthn-Challenge": challengeID }, body: JSON.stringify(credential) }));
  return result.principal;
}
export async function beginPasskeyRegistration(password: string, label: string): Promise<{ challenge_id: string; options: PublicKeyCredentialCreationOptionsJSON }> {
  return decode(await fetch("/api/me/passkeys/register/begin", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() }, body: JSON.stringify({ password, label }) }));
}
export async function finishPasskeyRegistration(challengeID: string, credential: RegistrationResponseJSON): Promise<void> {
  await decode(await fetch("/api/me/passkeys/register/finish", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken(), "X-WebAuthn-Challenge": challengeID }, body: JSON.stringify(credential) }));
}
export async function loadPasskeys(): Promise<PasskeyCredential[]> {
  return decode(await fetch("/api/me/passkeys", { cache: "no-store", credentials: "same-origin" }));
}
export async function removePasskey(id: string): Promise<void> {
  await decode(await fetch(`/api/me/passkeys/${encodeURIComponent(id)}`, { method: "DELETE", credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() } }));
}
export async function loadPassportMe(): Promise<PassportPrincipal> {
  return decode(await fetch("/api/auth/me", { cache: "no-store", credentials: "same-origin" }));
}
export async function passportJoin(token: string, switchAccount = false): Promise<{ principal?: PassportPrincipal; switch_required?: boolean; current?: PassportPrincipal }> {
  return decode(await fetch("/api/auth/join", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ token, switch: switchAccount }) }));
}
export type RecoveryStatus = { valid: boolean; expiresAt?: string | null };
export async function recoverMemberStatus(token: string): Promise<RecoveryStatus> {
  const raw = await decode<{ valid: boolean; expires_at?: string | null }>(await fetch("/api/auth/recover/status", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ token }) }));
  // Normalize snake_case once at the boundary so consumers can never mix
  // expires_at with expiresAt.
  return { valid: Boolean(raw?.valid), expiresAt: raw?.expires_at ?? null };
}
export async function redeemMemberRecovery(token: string, password: string): Promise<PassportPrincipal> {
  const result = await decode<{ principal: PassportPrincipal }>(await fetch("/api/auth/recover", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ token, password }) }));
  return result.principal;
}
export async function passportLogout(): Promise<void> {
  await decode(await fetch("/api/auth/logout", { method: "POST", credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() } }));
}
export async function updateMyProfile(nickname: string): Promise<PassportPrincipal> {
  return decode(await fetch("/api/me/profile", { method: "PATCH", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() }, body: JSON.stringify({ nickname }) }));
}
export async function uploadMyAvatar(file: File): Promise<{ avatar_url: string }> {
  return decode(await fetch("/api/me/avatar", { method: "PUT", credentials: "same-origin", headers: { "Content-Type": file.type || "application/octet-stream", "X-CSRF-Token": csrfToken() }, body: file }));
}
export async function loadMyClients(): Promise<ClientCredential[]> {
  return decode(await fetch("/api/me/clients", { cache: "no-store", credentials: "same-origin" }));
}
export type ClientSetupLinks = { setup_urls: Record<string, string>; nonce_expires_at: string };
export async function createMyClient(label: string): Promise<ClientCredential> {
  return decode(await fetch("/api/me/clients", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() }, body: JSON.stringify({ label }) }));
}
export async function rotateMyClient(id: string): Promise<ClientCredential> {
  return decode(await fetch(`/api/me/clients/${encodeURIComponent(id)}/rotate`, { method: "POST", credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() } }));
}
export async function setupLinkMyClient(id: string): Promise<{ id: string } & ClientSetupLinks> {
  return decode(await fetch(`/api/me/clients/${encodeURIComponent(id)}/setup-link`, { method: "POST", credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() } }));
}
export async function revokeMyClient(id: string): Promise<void> {
  await decode(await fetch(`/api/me/clients/${encodeURIComponent(id)}`, { method: "DELETE", credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() } }));
}
export async function loadPasses(): Promise<GuestPass[]> {
  return decode(await fetch("/api/passes", { cache: "no-store", credentials: "same-origin" }));
}
export async function createPass(note: string, displayName: string, expiresAt: string | null): Promise<{ principal: PassportPrincipal; link: string }> {
  return decode(await fetch("/api/passes", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() }, body: JSON.stringify({ note, display_name: displayName, expires_at: expiresAt }) }));
}
export async function updatePass(id: string, note: string, displayName: string, expiresAt: string | null): Promise<PassportPrincipal> {
  return decode(await fetch(`/api/passes/${encodeURIComponent(id)}`, { method: "PATCH", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() }, body: JSON.stringify({ note, display_name: displayName, expires_at: expiresAt }) }));
}
export async function revokePass(id: string): Promise<void> {
  await decode(await fetch(`/api/passes/${encodeURIComponent(id)}`, { method: "DELETE", credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() } }));
}
export async function restorePass(id: string): Promise<void> {
  await decode(await fetch(`/api/passes/${encodeURIComponent(id)}/restore`, { method: "POST", credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() } }));
}
export async function rotatePassLink(id: string): Promise<{ link: string }> {
  return decode(await fetch(`/api/passes/${encodeURIComponent(id)}/rotate`, { method: "POST", credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() } }));
}
export interface MemberQuotaWindow {
  remaining_percent: number;
  reported_accounts: number;
  updated_at: string;
}
export interface MemberModelQuota {
  compatibility?: import("./types").ModelCompatibility;
  model: string;
  name: string;
  provider: string;
  supporting_accounts: number;
  available_now: boolean;
  primary: MemberQuotaWindow | null;
  secondary: MemberQuotaWindow | null;
}
export async function loadMemberQuotas(signal?: AbortSignal): Promise<{ models: MemberModelQuota[]; generated_at: string }> {
  const result = await decode<{ models: MemberModelQuota[]; generated_at: string }>(await fetch("/api/me/quotas", { credentials: "same-origin", cache: "no-store", signal }));
  const validWindow = (window: MemberQuotaWindow | null, total: number) => window === null || window && Number.isFinite(window.remaining_percent) && window.remaining_percent >= 0 && window.remaining_percent <= 100 && Number.isSafeInteger(window.reported_accounts) && window.reported_accounts > 0 && window.reported_accounts <= total && Number.isFinite(Date.parse(window.updated_at));
  if (!result || !Array.isArray(result.models) || !Number.isFinite(Date.parse(result.generated_at)) || result.models.some(model => !model || typeof model.model !== "string" || !model.model || typeof model.provider !== "string" || !model.provider || typeof model.name !== "string" || typeof model.available_now !== "boolean" || !Number.isSafeInteger(model.supporting_accounts) || model.supporting_accounts < 1 || !validWindow(model.primary, model.supporting_accounts) || !validWindow(model.secondary, model.supporting_accounts))) throw new Error("Invalid quota response");
  if (result.models.some(model => model.compatibility !== undefined && !validCompatibility(model.compatibility, model.model, model.provider))) throw new Error("Invalid model verification response");
  return result;
}

export async function loadMyUsage(hours = 168): Promise<{ hourly: PassportUsagePoint[]; excludes_passthrough: boolean }> {
  return decode(await fetch(`/api/me/usage?hours=${hours}`, { cache: "no-store", credentials: "same-origin" }));
}
export async function downloadUsageExport(scope: "console" | "me", options: { hours: number; format: "csv" | "json"; principal?: string }): Promise<void> {
  const params = new URLSearchParams({ hours: String(options.hours), format: options.format });
  if (scope === "console" && options.principal) params.set("principal", options.principal);
  const path = scope === "console" ? "/api/console/usage-export" : "/api/me/usage-export";
  const response = await fetch(`${path}?${params}`, { cache: "no-store", credentials: "same-origin" });
  if (!response.ok) {
    await decode(response);
    return;
  }
  const disposition = response.headers.get("Content-Disposition") ?? "";
  const filename = /filename="?([^";]+)"?/.exec(disposition)?.[1] ?? `usage-export.${options.format}`;
  const url = URL.createObjectURL(await response.blob());
  const link = document.createElement("a");
  link.href = url;
  link.download = filename;
  document.body.appendChild(link);
  link.click();
  link.remove();
  URL.revokeObjectURL(url);
}
export async function loadConsolePrincipals(hours = 168): Promise<{ principals: ConsolePrincipal[]; hours: number; excludes_passthrough: boolean }> {
  const result = await decode<{ principals: ConsolePrincipal[]; hours: number; excludes_passthrough: boolean }>(await fetch(`/api/console/principals?hours=${hours}`, { cache: "no-store", credentials: "same-origin" }));
  if (!Array.isArray(result.principals) || result.principals.some(item => !item || typeof item.can_contribute !== "boolean")) throw new Error("Invalid member registration permissions response");
  return result;
}
export async function createMemberLink(email: string, displayName: string, purpose: "onboard" | "recover"): Promise<{ principal: PassportPrincipal; link: string; expires_at: string }> {
  return decode(await fetch("/api/console/members", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() }, body: JSON.stringify({ email, display_name: displayName, purpose }) }));
}
export async function loadConsolePrincipalUsage(id: string, hours = 168): Promise<{ principal: PassportPrincipal; hourly: PassportUsagePoint[]; excludes_passthrough: boolean }> {
  const result = await decode<{ principal: PassportPrincipal; hourly: PassportUsagePoint[] | null; excludes_passthrough: boolean }>(await fetch(`/api/console/principals/${encodeURIComponent(id)}/usage?hours=${hours}`, { cache: "no-store", credentials: "same-origin" }));
  return { ...result, hourly: result.hourly ?? [] };
}
export async function loadConsoleAudit(): Promise<PassportAuditEntry[]> {
  return decode(await fetch("/api/console/audit", { cache: "no-store", credentials: "same-origin" }));
}
export async function loadAnalyticsHealth(): Promise<{ health: { state: "CURRENT" | "LAGGING" | "FAULTED" | "GAP"; outbox_depth: number; oldest_outbox_at?: string; fault?: string; last_reconciliation?: { checked_at: string; clean: boolean; detail?: string } }; accounting_gaps: Array<{ started_at: string; ended_at?: string; reason: string }>; active_gap?: { started_at: string; reason: string } | null }> {
  return decode(await fetch("/api/console/analytics-health", { cache: "no-store", credentials: "same-origin" }));
}
export async function setPrincipalStatus(id: string, status: "active" | "suspended", kind?: "operator" | "member" | "guest"): Promise<PassportPrincipal> {
  return decode(await fetch(`/api/principals/${encodeURIComponent(id)}`, { method: "PATCH", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() }, body: JSON.stringify(kind === undefined ? { status } : { status, kind }) }));
}
export async function setPrincipalReasoningEffort(id: string, maxReasoningEffort: string): Promise<PassportPrincipal> {
  return decode(await fetch(`/api/principals/${encodeURIComponent(id)}`, { method: "PATCH", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() }, body: JSON.stringify({ max_reasoning_effort: maxReasoningEffort }) }));
}

// A JSON body that stops parsing mid-way after a success status was cut off in
// transit (a network change, VPN or proxy reset), not malformed by the server.
export class ConnectionInterruptedError extends Error {
  constructor() { super("The connection dropped while loading. Retrying…"); this.name = "ConnectionInterruptedError"; }
}

async function decode<T>(response: Response): Promise<T> {
  let data: unknown;
  try { data = await response.json(); } catch {
    if ([502, 503, 504].includes(response.status)) throw new Error(`Pool service is temporarily unavailable (${response.status}). Please try again shortly.`);
    if (response.ok && (response.headers.get("Content-Type") ?? "").includes("application/json")) throw new ConnectionInterruptedError();
    throw new Error(`Invalid JSON response (${response.status})`);
  }
  if (!response.ok) {
    if (data && typeof data === "object" && "error" in data) {
      const error = data.error;
      if (typeof error === "string" && error) throw new Error(error);
      if (error && typeof error === "object" && "message" in error && typeof error.message === "string") throw new Error(error.message);
    }
    throw new Error(`Request failed (${response.status} ${response.statusText})`);
  }
  return data as T;
}

export async function loadPoolStats(signal?: AbortSignal): Promise<PoolStats> {
  return decode(await fetch("/api/pool/stats", { credentials: "same-origin", cache: "no-store", signal }));
}

export async function loadSignalAnalytics(signal?: AbortSignal): Promise<SignalAnalytics> {
  const analytics = await decode<SignalAnalytics>(await fetch("/api/pool/signal?weeks=6", { credentials: "same-origin", cache: "no-store", signal }));
  for (const field of ["economics", "hourly", "origin_weekly", "model_daily", "quota_capacity", "model_efficiency", "reset_observations"] as const) {
    if (!Array.isArray(analytics[field])) throw new Error(`Invalid analytics response: ${field} must be an array`);
  }
  return analytics;
}

export async function loadRecentErrors(signal?: AbortSignal): Promise<RecentError[]> {
  const result = await decode<{ errors: RecentError[] }>(await fetch("/api/pool/recent-errors", { credentials: "same-origin", cache: "no-store", signal }));
  if (!Array.isArray(result.errors) || result.errors.some(item => !item || typeof item.message !== "string" || typeof item.at !== "string")) throw new Error("Invalid recent errors response");
  return result.errors;
}

// complete also lists built-in models no visible account serves, as unavailable.
export async function loadModelCatalog(signal?: AbortSignal, options: { complete?: boolean } = {}): Promise<ModelCatalog> {
  const catalog = await decode<ModelCatalog>(await fetch(options.complete ? "/api/pool/catalog?complete=1" : "/api/pool/catalog", { credentials: "same-origin", cache: "no-store", signal }));
  if (!Array.isArray(catalog.models)) throw new Error("Invalid catalog response: models must be an array");
  if (catalog.models.some(model => model.compatibility !== undefined && !validCompatibility(model.compatibility, model.id, model.provider))) throw new Error("Invalid model verification response");
  return catalog;
}

export async function loadLivePiModels(downloadToken: string): Promise<string> {
  const config = await decode<unknown>(await fetch(`/config/pi/${encodeURIComponent(downloadToken)}`, { cache: "no-store" }));
  return JSON.stringify(config, null, 2);
}

export async function loadLiveCuteCodeSettings(downloadToken: string): Promise<string> {
  const config = await decode<unknown>(await fetch(`/config/cute-code/${encodeURIComponent(downloadToken)}`, { cache: "no-store" }));
  return JSON.stringify(config, null, 2);
}

// The account table serves operators and members alike: the server scopes
// rows and stats to the caller (members see only the accounts they own).
export async function loadAccountTable(signal?: AbortSignal): Promise<AdminAccount[]> {
  const result = await decode<AdminAccount[]>(await fetch("/api/account-table", { credentials: "same-origin", cache: "no-store", signal }));
  if (!Array.isArray(result) || result.some(item => !item || typeof item.can_manage !== "boolean")) throw new Error("Invalid account management permissions response");
  return result;
}

export async function loadAccountTableStats(signal?: AbortSignal): Promise<PoolStats> {
  return decode(await fetch("/api/account-table/stats", { credentials: "same-origin", cache: "no-store", signal }));
}

export async function mutateAccount(accountID: string, action: "enable" | "disable" | "resurrect" | "refresh") {
  return decode<Record<string, unknown>>(await fetch(`/api/account-table/${encodeURIComponent(accountID)}/${action}`, {
    method: "POST",
    credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() },
  }));
}

export interface WorkspaceLabel {
  workspace_id: string;
  name: string;
  color: string;
}

// An empty name and color clears the label.
export async function saveWorkspaceLabel(workspaceID: string, label: { name: string; color: string }) {
  return decode<WorkspaceLabel>(await fetch(`/admin/workspaces/${encodeURIComponent(workspaceID)}`, {
    method: "PUT",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify(label),
  }));
}

export interface AccountDeletionResult {
  id: string;
  status: string;
  partial_purge?: boolean;
}

export async function deleteAccount(accountID: string) {
  return decode<AccountDeletionResult>(await fetch(`/api/account-table/${encodeURIComponent(accountID)}/delete`, {
    method: "POST",
    credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() },
  }));
}

export interface AccountVerifyResult {
  account_id: string;
  status: "healthy" | "banned" | "needs_verification" | "revoked" | "quota_exhausted" | "rate_limited" | "error";
  detail?: string;
  verification_url?: string;
  appeal_url?: string;
  checked_at: string;
}

export async function verifyAccount(accountID: string) {
  return decode<AccountVerifyResult>(await fetch(`/api/account-table/${encodeURIComponent(accountID)}/verify`, {
    method: "POST",
    credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() },
  }));
}

// An empty sharing records the account's own plan.
export async function setAccountPlanSharing(accountID: string, sharing: "family" | "") {
  return decode<{ account_id: string; plan_sharing: string }>(await fetch(`/api/account-table/${encodeURIComponent(accountID)}/plan-sharing`, {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ sharing }),
  }));
}

export async function verifyAllAccounts() {
  const result = await decode<{ accounts: AccountVerifyResult[] }>(await fetch("/api/account-table/verify", {
    method: "POST",
    credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() },
  }));
  if (!Array.isArray(result.accounts)) throw new Error("Invalid verification response");
  return result;
}

export interface ResetCreditConsumption {
  credit_id: string;
  code: string;
  windows_reset: number;
  refresh_error?: string;
}

/** Spends the account's soonest-expiring banked reset. The server picks the credit. */
export async function consumeResetCredit(accountID: string) {
  return decode<ResetCreditConsumption>(await fetch(`/admin/accounts/${encodeURIComponent(accountID)}/reset-credit/consume`, {
    method: "POST",
    credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() },
  }));
}

export interface AccountContributionResult {
  success?: boolean;
  account_id?: string;
  oauth_url?: string;
  verifier?: string;
  state?: string;
	  session_id?: string;
          status?: "pending" | "exchanging" | "awaiting_key" | "complete" | "error";
	  error?: string;
}

export interface QwenTokenPlanConfig {
  mode: "personal_manual" | "team_api" | "personal_cloud" | "personal_browser";
  plan?: string;
  total_credits?: number;
  remaining_credits?: number;
  cycle_start?: string;
  cycle_end?: string;
  access_key_id?: string;
  access_key_secret?: string;
  security_token?: string;
  seat_id?: string;
}

interface QwenTokenPlanView {
  token_plan: QwenTokenPlanConfig | null;
  credits: TokenPlanCredits | null;
  error: string;
}

export async function loadQwenTokenPlan(id: string): Promise<QwenTokenPlanView> {
  return decode(await fetch(`/api/accounts/qwen/${encodeURIComponent(id)}/token-plan`, { credentials: "same-origin" }));
}

export async function saveQwenTokenPlan(id: string, tokenPlan: QwenTokenPlanConfig | null): Promise<QwenTokenPlanView> {
  return decode(await fetch(`/api/accounts/qwen/${encodeURIComponent(id)}/token-plan`, { method: "PUT", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() }, body: JSON.stringify({ token_plan: tokenPlan }) }));
}

export async function refreshQwenTokenPlan(id: string): Promise<QwenTokenPlanView> {
  return decode(await fetch(`/api/accounts/qwen/${encodeURIComponent(id)}/token-plan`, { method: "POST", credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() } }));
}

export async function contributeAPIKey(provider: "kimi" | "minimax" | "zai" | "xiaomi" | "opencode_go" | "qwen" | "aistudio", apiKey: string) {
  // The backend route uses a hyphen (opencode-go); the pool type uses an underscore.
  const route = provider === "opencode_go" ? "opencode-go" : provider;
  return decode<AccountContributionResult>(await fetch(`/api/pool/accounts/${route}/add`, {
    method: "POST",
    credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ api_key: apiKey }),
  }));
}

export async function contributeGrok(authJSON: string) {
  return decode<AccountContributionResult>(await fetch("/api/pool/accounts/grok/add", {
    method: "POST",
    credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ auth_json: authJSON }),
  }));
}

export async function startAccountOAuth(provider: "codex" | "claude") {
  return decode<AccountContributionResult>(await fetch(`/api/pool/accounts/${provider}/add`, {
    method: "POST",
    credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: "{}",
  }));
}

export async function startZAILogin() {
  return decode<AccountContributionResult>(await fetch("/api/pool/accounts/zai/login/init", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: "{}",
  }));
}

export async function zaiLoginStatus(sessionID: string) {
  return decode<AccountContributionResult>(await fetch("/api/pool/accounts/zai/login/poll", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ session_id: sessionID }),
  }));
}

export async function startZAIRelogin(accountID: string) {
  return decode<AccountContributionResult>(await fetch("/api/account-relogin/zai", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ account_id: accountID }),
  }));
}

export async function zaiReloginStatus(sessionID: string) {
  return decode<AccountContributionResult>(await fetch("/api/account-relogin/zai/poll", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ session_id: sessionID }),
  }));
}

export async function startQwenLogin(accountID?: string) {
  return decode<AccountContributionResult>(await fetch("/api/pool/accounts/qwen/login/init", {
    method: "POST", credentials: "same-origin",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify(accountID ? { account_id: accountID } : {}),
  }));
}

export async function authorizeQwenLogin(sessionID: string, callbackURL: string) {
  return decode<AccountContributionResult>(await fetch("/api/pool/accounts/qwen/login/authorize", {
    method: "POST", credentials: "same-origin",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ session_id: sessionID, callback_url: callbackURL }),
  }));
}

export async function completeQwenLogin(sessionID: string, apiKey: string) {
  return decode<AccountContributionResult>(await fetch("/api/pool/accounts/qwen/login/complete", {
    method: "POST", credentials: "same-origin",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ session_id: sessionID, api_key: apiKey }),
  }));
}

export async function startCodexRelogin(accountID: string) {
  return decode<AccountContributionResult>(await fetch("/api/account-relogin/codex", {
    method: "POST",
    credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ account_id: accountID }),
  }));
}

export async function exchangeCodexRelogin(code: string, verifier: string) {
  return decode<AccountContributionResult>(await fetch("/api/account-relogin/codex/exchange", {
    method: "POST",
    credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ code, verifier }),
  }));
}

export async function startClaudeRelogin(accountID: string) {
  return decode<AccountContributionResult>(await fetch("/api/account-relogin/claude", {
    method: "POST",
    credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ account_id: accountID }),
  }));
}

export async function exchangeClaudeRelogin(code: string, verifier: string) {
  return decode<AccountContributionResult>(await fetch("/api/account-relogin/claude/exchange", {
    method: "POST",
    credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ code, verifier }),
  }));
}

export async function exchangeAccountOAuth(provider: "codex" | "claude", code: string, verifier: string) {
  return decode<AccountContributionResult>(await fetch(`/api/pool/accounts/${provider}/exchange`, {
    method: "POST",
    credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ code, verifier }),
  }));
}

export async function startAntigravityOAuth() {
  return decode<AccountContributionResult>(await fetch("/api/pool/accounts/antigravity/add", {
    method: "POST",
    credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: "{}",
  }));
}

export async function startAntigravityRelogin(accountID: string) {
  return decode<AccountContributionResult>(await fetch("/api/account-relogin/antigravity", {
    method: "POST",
    credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ account_id: accountID }),
  }));
}

export async function exchangeAntigravityRelogin(sessionID: string, value: string, state: string) {
  const trimmed = value.trim();
  const isCallback = /^https?:\/\//i.test(trimmed);
  return decode<AccountContributionResult>(await fetch("/api/account-relogin/antigravity/exchange", {
    method: "POST",
    credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ session_id: sessionID, ...(isCallback ? { callback_url: trimmed } : { code: trimmed, state }) }),
  }));
}

export async function antigravityOAuthStatus(sessionID: string) {
  return decode<AccountContributionResult>(await fetch("/api/pool/accounts/antigravity/status", {
    method: "POST",
    credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
    body: JSON.stringify({ session_id: sessionID }),
  }));
}

export async function exchangeAntigravityOAuth(sessionID: string, value: string, state: string) {
  const trimmed = value.trim();
  const isCallback = /^https?:\/\//i.test(trimmed);
  return decode<AccountContributionResult>(await fetch("/api/pool/accounts/antigravity/exchange", {
    method: "POST",
    credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() },
	    body: JSON.stringify({ session_id: sessionID, ...(isCallback ? { callback_url: trimmed } : { code: trimmed, state }) }),
  }));
}

export async function reloadAccounts() {
  const response = await fetch("/admin/reload", { method: "POST", credentials: "same-origin", headers: { "X-CSRF-Token": csrfToken() } });
  if (!response.ok) throw new Error(`${response.status} ${response.statusText}`);
}

export async function exportAccounts(): Promise<void> {
  const response = await fetch("/admin/accounts/export", { credentials: "same-origin", cache: "no-store" });
  if (!response.ok) await decode(response);
  const url = URL.createObjectURL(await response.blob());
  const link = document.createElement("a");
  link.href = url;
  link.download = `codex-pool-accounts-${new Date().toISOString().slice(0, 10)}.json`;
  document.body.appendChild(link);
  link.click();
  link.remove();
  URL.revokeObjectURL(url);
}

export async function importAccounts(file: Blob): Promise<AccountsImportResult> {
  return decode<AccountsImportResult>(await fetch("/admin/accounts/import", {
    method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken() }, body: await file.text(),
  }));
}
