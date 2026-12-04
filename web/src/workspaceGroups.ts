import { type AccountStats, type AdminAccount } from "./types";

// The server accepts only these tokens; each maps to a hue that stays legible
// on the dark theme and is distinct from the provider colours.
export const WORKSPACE_COLORS: Record<string, string> = {
  amber: "#f5b840",
  coral: "#ff8a65",
  rose: "#f06292",
  violet: "#b388ff",
  blue: "#64a8ff",
  cyan: "#4dd0e1",
  teal: "#26c6a6",
  lime: "#c0e05a",
};
export const WORKSPACE_COLOR_NAMES = Object.keys(WORKSPACE_COLORS);

const SHARED_PLANS = new Set(["team", "business", "enterprise", "edu"]);

export function workspaceColor(token?: string): string | undefined {
  return token ? WORKSPACE_COLORS[token] : undefined;
}

export function workspaceDisplayName(workspaceID: string, name?: string) {
  return name?.trim() || `Workspace ${workspaceID.slice(0, 6)}`;
}

export interface WorkspaceGroup {
  id: string;
  name?: string;
  color?: string;
  accounts: AccountStats[];
}

export type AccountListEntry =
  | { kind: "account"; account: AccountStats }
  | { kind: "workspace"; group: WorkspaceGroup };

// A workspace becomes a group when its plan is shared by design (Team and
// similar) or when two or more listed accounts belong to it. Each group sits
// where its first member falls in the current sort, keeping that order inside.
export function groupAccountsByWorkspace(
  accounts: AccountStats[],
  adminFor: (account: AccountStats) => AdminAccount | undefined,
): AccountListEntry[] {
  const members = new Map<string, AccountStats[]>();
  const workspaceOf = new Map<AccountStats, AdminAccount>();
  for (const account of accounts) {
    const admin = adminFor(account);
    if (!admin?.workspace_id) continue;
    workspaceOf.set(account, admin);
    members.set(admin.workspace_id, [...(members.get(admin.workspace_id) ?? []), account]);
  }
  const grouped = (account: AccountStats) => {
    const admin = workspaceOf.get(account);
    if (!admin?.workspace_id) return undefined;
    const shared = (members.get(admin.workspace_id)?.length ?? 0) > 1 || SHARED_PLANS.has((account.plan_type || "").toLowerCase());
    return shared ? admin : undefined;
  };

  const entries: AccountListEntry[] = [];
  const emitted = new Set<string>();
  for (const account of accounts) {
    const admin = grouped(account);
    if (!admin?.workspace_id) {
      entries.push({ kind: "account", account });
      continue;
    }
    if (emitted.has(admin.workspace_id)) continue;
    emitted.add(admin.workspace_id);
    entries.push({
      kind: "workspace",
      group: { id: admin.workspace_id, name: admin.workspace_name, color: admin.workspace_color, accounts: members.get(admin.workspace_id) ?? [account] },
    });
  }
  return entries;
}

export interface WorkspaceSummary {
  count: number;
  weeklyUsedPct: number | null;
  nextResetMinutes: number | null;
}

export function summarizeWorkspace(accounts: AccountStats[]): WorkspaceSummary {
  const weekly = accounts.filter((account) => account.secondary_window_available);
  const resets = weekly.map((account) => account.secondary_reset_minutes).filter((minutes) => minutes > 0);
  return {
    count: accounts.length,
    weeklyUsedPct: weekly.length ? weekly.reduce((sum, account) => sum + account.secondary_window_used_pct, 0) / weekly.length : null,
    nextResetMinutes: resets.length ? Math.min(...resets) : null,
  };
}

const GROUPING_STORAGE_KEY = "codex-pool.accounts.group-by-workspace";
const COLLAPSED_STORAGE_KEY = "codex-pool.accounts.collapsed-workspaces";

// Storage can be missing or throw; grouping then defaults on and nothing starts collapsed.
export function loadWorkspaceGrouping(): boolean {
  try {
    return window.localStorage.getItem(GROUPING_STORAGE_KEY) !== "off";
  } catch {
    return true;
  }
}

export function storeWorkspaceGrouping(enabled: boolean) {
  try {
    if (enabled) window.localStorage.removeItem(GROUPING_STORAGE_KEY);
    else window.localStorage.setItem(GROUPING_STORAGE_KEY, "off");
  } catch {
    // The preference just will not survive a reload.
  }
}

export function loadCollapsedWorkspaces(): Set<string> {
  try {
    const parsed: unknown = JSON.parse(window.localStorage.getItem(COLLAPSED_STORAGE_KEY) ?? "[]");
    return new Set(Array.isArray(parsed) ? parsed.filter((id): id is string => typeof id === "string") : []);
  } catch {
    return new Set();
  }
}

export function storeCollapsedWorkspaces(collapsed: Set<string>) {
  try {
    if (collapsed.size) window.localStorage.setItem(COLLAPSED_STORAGE_KEY, JSON.stringify([...collapsed]));
    else window.localStorage.removeItem(COLLAPSED_STORAGE_KEY);
  } catch {
    // The preference just will not survive a reload.
  }
}
