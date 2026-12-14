import { useCallback, useEffect, useRef, useState, type ChangeEvent } from "react";
import {
  consumeResetCredit,
  deleteAccount,
  exportAccounts,
  importAccounts,
  mutateAccount,
  reloadAccounts,
  verifyAccount,
  verifyAllAccounts,
  type AccountVerifyResult,
} from "../api";
import { type AccountStats, type AdminAccount, type PoolStats, type Provider } from "../types";
import {
  type AccountSort,
  type AccountSortKey,
  loadStoredAccountSort,
  nextAccountSort,
  parseAccountSort,
  sortAccounts,
  storeAccountSort,
} from "../accountSort";
import { queryValue, updateURL } from "../navigation";
import {
  type AccountListEntry,
  type WorkspaceGroup,
  groupAccountsByWorkspace,
  loadCollapsedWorkspaces,
  loadWorkspaceGrouping,
  storeCollapsedWorkspaces,
  storeWorkspaceGrouping,
} from "../workspaceGroups";
import { focusedQuotaAccount, providerDisplay } from "../ui";

export type AccountAction = "enable" | "disable" | "resurrect" | "refresh" | "consume-reset" | "delete";
export type ArmedAccountAction = { accountID: string; kind: AccountAction } | null;
export type AccountMessage = { tone: "success" | "error"; text: string } | null;
export type ReloginProvider = "codex" | "claude" | "antigravity" | "zai";

export function isArmedAccountAction(action: ArmedAccountAction, accountID: string, kind: AccountAction) {
  return action?.accountID === accountID && action.kind === kind;
}

type AccountsViewModelOptions = {
  stats: PoolStats | null;
  adminAccounts: AdminAccount[];
  onAccountsChanged: () => Promise<void>;
  focusAccountTrigger?: () => void;
};

export type AccountsViewModel = {
  selected: string | null;
  query: string;
  attentionOnly: boolean;
  sort: AccountSort | null;
  groupByWorkspace: boolean;
  collapsedWorkspaces: Set<string>;
  editingWorkspace: string | null;
  mobileInspector: boolean;
  contributing: boolean;
  reloginAccountID: string | null;
  reloginProvider: ReloginProvider;
  action: ArmedAccountAction;
  busy: boolean;
  message: AccountMessage;
  verifying: string | null;
  exporting: boolean;
  importing: boolean;
  verifyResults: Record<string, AccountVerifyResult>;
  setQuery: (value: string) => void;
  setAttentionOnly: (value: boolean) => void;
  setGroupByWorkspace: (value: boolean | ((current: boolean) => boolean)) => void;
  setEditingWorkspace: (value: string | null) => void;
  setContributing: (value: boolean) => void;
  setReloginAccountID: (value: string | null) => void;
  setReloginProvider: (value: ReloginProvider) => void;
  setAction: (value: ArmedAccountAction) => void;
  setMessage: (value: AccountMessage) => void;
  selectAccount: (accountID: string | null) => void;
  closeInspector: () => void;
  toggleWorkspace: (workspaceID: string) => void;
  setSort: (value: AccountSort | null | ((current: AccountSort | null) => AccountSort | null)) => void;
  adminFor: (account: AccountStats) => AdminAccount | undefined;
  displayID: (account: AccountStats) => string;
  needsAttention: (account: AccountStats) => boolean;
  filteredAccounts: AccountStats[];
  listEntries: AccountListEntry[];
  attentionCount: number;
  selectedAdmin: AdminAccount | null;
  selectedAccount: AccountStats | null;
  selectedVerificationURL: string;
  selectedVerifyResult: AccountVerifyResult | undefined;
  selectedVerifyLink: string;
  canVerifyAll: boolean;
  toggleAction: AccountAction | null;
  perform: (nextAction: AccountAction) => Promise<void>;
  reloadPool: () => Promise<void>;
  exportAccountList: () => Promise<void>;
  importAccountList: (event: ChangeEvent<HTMLInputElement>) => Promise<void>;
  verifyAccess: (accountID: string) => Promise<void>;
  verifyAll: () => Promise<void>;
  awaitVerification: (accountID: string, canVerify: boolean) => void;
  nextAccountSort: (key: AccountSortKey) => AccountSort | null;
};

const QUOTA_SHARE_PROVIDERS = new Set(["codex", "claude", "antigravity"]);
const VERIFICATION_HOSTS = new Set(["accounts.google.com", "forms.gle", "docs.google.com"]);

function safeVerificationURL(raw: string | undefined) {
  if (!raw) return "";
  try {
    const parsed = new URL(raw);
    if (parsed.protocol !== "https:" || parsed.username || parsed.password) return "";
    if (!VERIFICATION_HOSTS.has(parsed.hostname)) return "";
    if (parsed.port && parsed.port !== "443") return "";
    return parsed.toString();
  } catch {
    return "";
  }
}

export function useAccountsViewModel({ stats, adminAccounts, onAccountsChanged, focusAccountTrigger }: AccountsViewModelOptions): AccountsViewModel {
  const [selected, setSelected] = useState<string | null>(() => queryValue("account"));
  const [query, setQuery] = useState("");
  const [attentionOnly, setAttentionOnly] = useState(() => queryValue("accounts") === "attention");
  const [sort, setSort] = useState<AccountSort | null>(() => parseAccountSort(queryValue("sort"), queryValue("dir")) ?? loadStoredAccountSort());
  const [groupByWorkspace, setGroupByWorkspace] = useState(loadWorkspaceGrouping);
  const [collapsedWorkspaces, setCollapsedWorkspaces] = useState(loadCollapsedWorkspaces);
  const [editingWorkspace, setEditingWorkspace] = useState<string | null>(null);
  const [mobileInspector, setMobileInspector] = useState(() => window.matchMedia("(max-width: 1300px)").matches);
  const [contributing, setContributing] = useState(false);
  const [reloginAccountID, setReloginAccountID] = useState<string | null>(null);
  const [reloginProvider, setReloginProvider] = useState<ReloginProvider>("codex");
  const [action, setAction] = useState<ArmedAccountAction>(null);
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState<AccountMessage>(null);
  const [verifying, setVerifying] = useState<string | null>(null);
  const [exporting, setExporting] = useState(false);
  const [importing, setImporting] = useState(false);
  const [verifyResults, setVerifyResults] = useState<Record<string, AccountVerifyResult>>({});
  const mounted = useRef(true);
  const operationEpoch = useRef({ action: 0, reload: 0, export: 0, import: 0, verify: 0 });
  const pendingVerification = useRef<string | null>(null);

  const beginOperation = useCallback((kind: keyof typeof operationEpoch.current) => ++operationEpoch.current[kind], []);
  const isCurrent = useCallback((kind: keyof typeof operationEpoch.current, epoch: number) => mounted.current && operationEpoch.current[kind] === epoch, []);

  useEffect(() => () => {
    mounted.current = false;
    operationEpoch.current.action += 1;
    operationEpoch.current.reload += 1;
    operationEpoch.current.export += 1;
    operationEpoch.current.import += 1;
    operationEpoch.current.verify += 1;
  }, []);

  const selectAccount = useCallback((accountID: string | null) => {
    if (accountID === selected) return;
    setSelected(accountID);
    setAction(null);
    setMessage(null);
  }, [selected]);

  const closeInspector = useCallback(() => {
    updateURL({ account: null }, "replace");
    selectAccount(null);
    focusAccountTrigger?.();
  }, [focusAccountTrigger, selectAccount]);

  useEffect(() => updateURL({ account: selected }, "replace"), [selected]);
  useEffect(() => updateURL({ accounts: attentionOnly ? "attention" : null }, "replace"), [attentionOnly]);
  useEffect(() => {
    updateURL({ sort: sort?.key ?? null, dir: sort?.direction ?? null }, "replace");
    storeAccountSort(sort);
  }, [sort]);
  useEffect(() => storeWorkspaceGrouping(groupByWorkspace), [groupByWorkspace]);
  useEffect(() => storeCollapsedWorkspaces(collapsedWorkspaces), [collapsedWorkspaces]);
  useEffect(() => {
    const restoreAccountState = () => {
      selectAccount(queryValue("account"));
      setAttentionOnly(queryValue("accounts") === "attention");
    };
    window.addEventListener("popstate", restoreAccountState);
    return () => window.removeEventListener("popstate", restoreAccountState);
  }, [selectAccount]);
  useEffect(() => {
    const media = window.matchMedia("(max-width: 1300px)");
    const update = () => setMobileInspector(media.matches);
    media.addEventListener("change", update);
    return () => media.removeEventListener("change", update);
  }, []);

  const needsAttention = useCallback((account: AccountStats) => {
    const quota = focusedQuotaAccount(account);
    return account.status !== "healthy" || (quota.secondary_window_available && quota.secondary_window_used_pct >= 80);
  }, []);
  const adminFor = useCallback((account: AccountStats) => adminAccounts.find((candidate) => candidate.public_id === account.id), [adminAccounts]);
  const displayID = useCallback((account: AccountStats) => adminFor(account)?.id ?? account.id, [adminFor]);
  const normalizedQuery = query.trim().toLowerCase();
  const filteredAccounts = stats ? sortAccounts(stats.accounts.filter((account) => {
    if (attentionOnly && !needsAttention(account)) return false;
    if (!normalizedQuery) return true;
    const provider = providerDisplay(account.type);
    return [provider.label, account.type, account.plan_type, account.id, adminFor(account)?.workspace_name]
      .some((value) => value?.toLowerCase().includes(normalizedQuery));
  }), sort, displayID) : [];
  const listEntries: AccountListEntry[] = groupByWorkspace
    ? groupAccountsByWorkspace(filteredAccounts, adminFor)
    : filteredAccounts.map((account) => ({ kind: "account", account }));
  const attentionCount = stats?.accounts.filter(needsAttention).length ?? 0;

  const toggleWorkspace = useCallback((workspaceID: string) => setCollapsedWorkspaces((current) => {
    const next = new Set(current);
    if (next.has(workspaceID)) next.delete(workspaceID);
    else next.add(workspaceID);
    return next;
  }), []);
  const selectedAdmin = adminAccounts.find((account) => account.id === selected) ?? null;
  const selectedAccount = stats?.accounts.find((account) => (adminFor(account)?.id ?? account.id) === selected) ?? null;
  const selectedVerificationURL = selectedAdmin
    ? safeVerificationURL(selectedAdmin.account_verification_url) || safeVerificationURL(selectedAdmin.verification_url)
    : "";
  const selectedVerifyResult = selectedAdmin ? verifyResults[selectedAdmin.id] : undefined;
  const selectedVerifyLink = selectedVerifyResult
    ? safeVerificationURL(selectedVerifyResult.appeal_url) || safeVerificationURL(selectedVerifyResult.verification_url)
    : "";
  const canVerifyAll = adminAccounts.some((account) => account.can_verify && account.can_manage);
  const toggleAction: AccountAction | null = selectedAdmin ? selectedAdmin.disabled ? "enable" : "disable" : null;

  const consumeReset = useCallback(async (accountID: string, operationEpochValue?: number) => {
    const epoch = operationEpochValue ?? beginOperation("action");
    let result;
    try {
      result = await consumeResetCredit(accountID);
    } catch (cause) {
      if (isCurrent("action", epoch)) setAction(null);
      throw cause;
    }
    if (!isCurrent("action", epoch)) return;
    const spent = `${accountID} banked reset consumed${result.windows_reset > 0 ? ` · ${result.windows_reset} window${result.windows_reset === 1 ? "" : "s"} reset` : ""}`;
    setAction(null);
    setMessage({ tone: "success", text: result.refresh_error ? `${spent} · usage numbers may be stale until the next refresh` : spent });
    try {
      await onAccountsChanged();
    } catch {
      if (isCurrent("action", epoch)) setMessage({ tone: "success", text: `${spent} · reload the pool to see the new numbers` });
    }
  }, [beginOperation, isCurrent, onAccountsChanged]);

  const perform = useCallback(async (nextAction: AccountAction) => {
    if (!selectedAdmin) return;
    if (!isArmedAccountAction(action, selectedAdmin.id, nextAction)) {
      setAction({ accountID: selectedAdmin.id, kind: nextAction });
      return;
    }
    const epoch = beginOperation("action");
    setBusy(true);
    try {
      if (nextAction === "consume-reset") {
        await consumeReset(selectedAdmin.id, epoch);
        return;
      }
      if (nextAction === "delete") {
        const result = await deleteAccount(selectedAdmin.id);
        if (!isCurrent("action", epoch)) return;
        const deleted = `${selectedAdmin.id} deleted${result.partial_purge ? " · some stored usage could not be purged; check the server logs" : ""}`;
        closeInspector();
        setMessage({ tone: "success", text: deleted });
        try {
          await onAccountsChanged();
        } catch {
          if (isCurrent("action", epoch)) setMessage({ tone: "success", text: `${deleted} · reload the pool to refresh the list` });
        }
        return;
      }
      await mutateAccount(selectedAdmin.id, nextAction);
      if (!isCurrent("action", epoch)) return;
      setMessage({ tone: "success", text: `${selectedAdmin.id} ${nextAction} complete` });
      setAction(null);
      await onAccountsChanged();
    } catch (cause) {
      if (isCurrent("action", epoch)) setMessage({ tone: "error", text: cause instanceof Error ? cause.message : "Action failed" });
    } finally {
      if (isCurrent("action", epoch)) setBusy(false);
    }
  }, [action, beginOperation, closeInspector, consumeReset, isCurrent, onAccountsChanged, selectedAdmin]);

  const reloadPool = useCallback(async () => {
    const epoch = beginOperation("reload");
    setBusy(true);
    setMessage(null);
    try {
      await reloadAccounts();
      await onAccountsChanged();
      if (isCurrent("reload", epoch)) setMessage({ tone: "success", text: "Pool accounts reloaded" });
    } catch (cause) {
      if (isCurrent("reload", epoch)) setMessage({ tone: "error", text: cause instanceof Error ? cause.message : "Unable to reload pool accounts" });
    } finally {
      if (isCurrent("reload", epoch)) setBusy(false);
    }
  }, [beginOperation, isCurrent, onAccountsChanged]);

  const exportAccountList = useCallback(async () => {
    const epoch = beginOperation("export");
    setExporting(true);
    setMessage(null);
    try {
      await exportAccounts();
      if (isCurrent("export", epoch)) setMessage({ tone: "success", text: "Account list exported. It is encrypted and holds no credential; only a pool with this pool's secret can open it." });
    } catch (cause) {
      if (isCurrent("export", epoch)) setMessage({ tone: "error", text: cause instanceof Error ? cause.message : "Export failed" });
    } finally {
      if (isCurrent("export", epoch)) setExporting(false);
    }
  }, [beginOperation, isCurrent]);

  const importAccountList = useCallback(async (event: ChangeEvent<HTMLInputElement>) => {
    const file = event.target.files?.[0];
    event.target.value = "";
    if (!file) return;
    const epoch = beginOperation("import");
    setImporting(true);
    setMessage(null);
    try {
      const result = await importAccounts(file);
      if (!isCurrent("import", epoch)) return;
      const summary = [`${result.imported.length} imported, waiting for sign-in`, `${result.skipped.length} already present`];
      if (result.invalid.length > 0) summary.push(`${result.invalid.length} rejected`);
      setMessage({ tone: result.invalid.length > 0 ? "error" : "success", text: summary.join(" · ") });
      await onAccountsChanged().catch(() => {});
    } catch (cause) {
      if (isCurrent("import", epoch)) setMessage({ tone: "error", text: cause instanceof Error ? cause.message : "Import failed" });
    } finally {
      if (isCurrent("import", epoch)) setImporting(false);
    }
  }, [beginOperation, isCurrent, onAccountsChanged]);

  const verifyAccess = useCallback(async (accountID: string) => {
    const epoch = beginOperation("verify");
    setVerifying(accountID);
    try {
      const result = await verifyAccount(accountID);
      if (!isCurrent("verify", epoch)) return;
      setVerifyResults((current) => ({ ...current, [accountID]: result }));
      await onAccountsChanged().catch(() => {});
    } catch (cause) {
      if (isCurrent("verify", epoch)) setMessage({ tone: "error", text: cause instanceof Error ? cause.message : "Verification failed" });
    } finally {
      if (isCurrent("verify", epoch)) setVerifying(null);
    }
  }, [beginOperation, isCurrent, onAccountsChanged]);

  const awaitVerification = useCallback((accountID: string, canVerify: boolean) => {
    if (canVerify) pendingVerification.current = accountID;
  }, []);

  const verifyAll = useCallback(async () => {
    const epoch = beginOperation("verify");
    setVerifying("all");
    setMessage(null);
    try {
      const { accounts } = await verifyAllAccounts();
      if (!isCurrent("verify", epoch)) return;
      setVerifyResults((current) => {
        const next = { ...current };
        for (const result of accounts) next[result.account_id] = result;
        return next;
      });
      const banned = accounts.filter((result) => result.status === "banned").length;
      const healthy = accounts.filter((result) => result.status === "healthy").length;
      setMessage({ tone: banned > 0 ? "error" : "success", text: `${accounts.length} account${accounts.length === 1 ? "" : "s"} checked · ${healthy} healthy · ${banned} banned` });
      await onAccountsChanged().catch(() => {});
    } catch (cause) {
      if (isCurrent("verify", epoch)) setMessage({ tone: "error", text: cause instanceof Error ? cause.message : "Verification failed" });
    } finally {
      if (isCurrent("verify", epoch)) setVerifying(null);
    }
  }, [beginOperation, isCurrent, onAccountsChanged]);

  const verifyAccessRef = useRef(verifyAccess);
  verifyAccessRef.current = verifyAccess;
  useEffect(() => {
    const recheck = () => {
      const accountID = pendingVerification.current;
      if (!accountID || document.visibilityState === "hidden") return;
      pendingVerification.current = null;
      void verifyAccessRef.current(accountID);
    };
    window.addEventListener("focus", recheck);
    document.addEventListener("visibilitychange", recheck);
    return () => {
      window.removeEventListener("focus", recheck);
      document.removeEventListener("visibilitychange", recheck);
    };
  }, []);

  return {
    selected, query, attentionOnly, sort, groupByWorkspace, collapsedWorkspaces, editingWorkspace, mobileInspector,
    contributing, reloginAccountID, reloginProvider, action, busy, message, verifying, exporting, importing, verifyResults,
    setQuery, setAttentionOnly, setGroupByWorkspace, setEditingWorkspace, setContributing, setReloginAccountID,
    setReloginProvider, setAction, setMessage, selectAccount, closeInspector, toggleWorkspace, setSort,
    adminFor, displayID, needsAttention, filteredAccounts, listEntries, attentionCount, selectedAdmin, selectedAccount,
    selectedVerificationURL, selectedVerifyResult, selectedVerifyLink, canVerifyAll, toggleAction, perform, reloadPool,
    exportAccountList, importAccountList, verifyAccess, verifyAll, awaitVerification,
    nextAccountSort: (key: AccountSortKey) => nextAccountSort(sort, key),
  };
}

export { QUOTA_SHARE_PROVIDERS };
