import { expect, it } from "vitest";
import type { AccountStats, AdminAccount } from "./types";
import { groupAccountsByWorkspace, summarizeWorkspace, workspaceDisplayName } from "./workspaceGroups";

const stats = (id: string, plan: string, weekly = 0, reset = 0): AccountStats => ({
  id, type: "codex", plan_type: plan, secondary_window_available: true, secondary_window_used_pct: weekly, secondary_reset_minutes: reset,
}) as AccountStats;
const admin = (id: string, workspace?: string, name?: string): AdminAccount => ({
  id, public_id: id, workspace_id: workspace, workspace_name: name,
}) as AdminAccount;

it("groups shared workspaces at their first member's position and leaves personal plans alone", () => {
  const accounts = [stats("plus-1", "plus"), stats("team-a", "team"), stats("other", "pro"), stats("solo-team", "team"), stats("team-b", "team")];
  const admins = new Map([
    ["plus-1", admin("plus-1", "ws-plus")],
    ["team-a", admin("team-a", "ws-team", "Team Alpha")],
    ["other", admin("other")],
    ["solo-team", admin("solo-team", "ws-solo")],
    ["team-b", admin("team-b", "ws-team", "Team Alpha")],
  ]);
  const entries = groupAccountsByWorkspace(accounts, (account) => admins.get(account.id));
  expect(entries.map((entry) => entry.kind === "account" ? entry.account.id : `[${entry.group.id}: ${entry.group.accounts.map((a) => a.id).join(",")}]`)).toEqual([
    "plus-1",
    "[ws-team: team-a,team-b]",
    "other",
    "[ws-solo: solo-team]",
  ]);
});

it("groups personal plans that share one workspace", () => {
  const accounts = [stats("a", "plus"), stats("b", "plus")];
  const entries = groupAccountsByWorkspace(accounts, (account) => admin(account.id, "ws-shared"));
  expect(entries).toHaveLength(1);
  expect(entries[0].kind).toBe("workspace");
});

it("summarises weekly use and the soonest reset", () => {
  const summary = summarizeWorkspace([stats("a", "team", 10, 300), stats("b", "team", 30, 120), { ...stats("c", "team"), secondary_window_available: false }]);
  expect(summary).toEqual({ count: 3, weeklyUsedPct: 20, nextResetMinutes: 120 });
  expect(workspaceDisplayName("61ee2dd4-7fb2", "  ")).toBe("Workspace 61ee2d");
});
