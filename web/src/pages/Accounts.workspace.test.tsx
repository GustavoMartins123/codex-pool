// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Accounts } from "./Accounts";
import type { AccountStats, AdminAccount, PoolStats } from "../types";

vi.mock("../components/AccountGovernance", () => ({ AccountGovernance: () => null }));

const make = (id: string, plan: string, weekly = 0): AccountStats => ({
  id, type: "codex", plan_type: plan, status: "healthy", penalty: 0,
  reset_windows: { tier: "unknown", primary: "five_hour", secondary: "weekly" },
  primary_window_used_pct: 0, secondary_window_used_pct: weekly, primary_window_available: true, secondary_window_available: true,
  primary_reset_minutes: 0, secondary_reset_minutes: 600, primary_window_minutes: 300, secondary_window_minutes: 10080, primary_pace_ratio: 0, secondary_pace_ratio: 0,
  total_input_tokens: 0, total_cached_tokens: 0, total_output_tokens: 0, total_reasoning_tokens: 0, total_billable_tokens: 0, cache_hit_rate_pct: 0,
  score: 1, is_primary: false, subscription_cost_monthly: 0, subscription_spend: 0, subscription_billing_cycles: 0, subscription_label: "", api_cost_estimate: 0, api_cost_last_30d: 0, roi: 0,
}) as AccountStats;
const admin = (id: string, workspace: string, name?: string, color?: string): AdminAccount => ({
  can_manage: true, can_verify: false, id, public_id: id, type: "codex", plan_type: "team", disabled: false, dead: false,
  inflight: 0, penalty: 0, score: 1, is_primary: false, usage: {}, totals: {},
  workspace_id: workspace, workspace_name: name, workspace_color: color,
});
const poolStats = (): PoolStats => ({
  total_accounts: 3, active_accounts: 3, generated_at: new Date().toISOString(),
  accounts: [make("team-a", "team", 10), make("plus", "plus"), make("team-b", "team", 30)],
  aggregate: { total_input_tokens: 0, total_cached_tokens: 0, total_output_tokens: 0, total_billable_tokens: 0, total_reasoning_tokens: 0, overall_cache_hit_rate_pct: 0, total_api_cost: 0, total_subscription_cost: 0, total_subscription_monthly: 0, overall_roi: 0 },
});
const admins = () => [admin("team-a", "ws-team", "Team Alpha", "teal"), admin("plus", "ws-plus"), admin("team-b", "ws-team", "Team Alpha", "teal")];
const rowIDs = (container: HTMLElement) => [...container.querySelectorAll("button.account-row")].map((row) => row.querySelector(".account-identity small span")?.textContent);
const noop = vi.fn().mockResolvedValue(undefined);

beforeEach(() => {
  window.localStorage.clear();
  window.history.replaceState({}, "", "/");
  window.matchMedia = vi.fn().mockReturnValue({ matches: false, addEventListener() {}, removeEventListener() {} }) as unknown as typeof window.matchMedia;
  window.requestAnimationFrame = ((callback: FrameRequestCallback) => { callback(0); return 0; }) as typeof window.requestAnimationFrame;
});
afterEach(() => { cleanup(); vi.restoreAllMocks(); });

it("groups a Team workspace under one coloured header and remembers collapsing it", () => {
  const { container, unmount } = render(<Accounts stats={poolStats()} adminAccounts={admins()} onAccountsChanged={noop} />);
  const group = screen.getByRole("region", { name: "Workspace Team Alpha" });
  expect(within(group).getByText("2 accounts")).toBeTruthy();
  expect(within(group).getByText("weekly avg 20%")).toBeTruthy();
  expect(rowIDs(container)).toEqual(["team-a", "team-b", "plus"]);
  expect(container.querySelectorAll("button.account-row.has-workspace")).toHaveLength(2);

  fireEvent.click(within(group).getByRole("button", { expanded: true }));
  expect(rowIDs(container)).toEqual(["plus"]);
  unmount();

  const reloaded = render(<Accounts stats={poolStats()} adminAccounts={admins()} onAccountsChanged={noop} />);
  expect(rowIDs(reloaded.container)).toEqual(["plus"]);
});

it("can switch grouping off and still finds accounts by workspace name", () => {
  const { container } = render(<Accounts stats={poolStats()} adminAccounts={admins()} onAccountsChanged={noop} />);
  fireEvent.click(screen.getByRole("button", { name: "Group by workspace" }));
  expect(screen.queryByRole("region", { name: "Workspace Team Alpha" })).toBeNull();
  expect(rowIDs(container)).toEqual(["team-a", "plus", "team-b"]);
  expect(window.localStorage.getItem("codex-pool.accounts.group-by-workspace")).toBe("off");

  fireEvent.change(screen.getByPlaceholderText("Provider, plan, or account ID"), { target: { value: "team alpha" } });
  expect(rowIDs(container)).toEqual(["team-a", "team-b"]);
});

it("lets an operator name and colour a workspace", async () => {
  const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify({ workspace_id: "ws-team", name: "Bolsistas", color: "rose" }), { status: 200, headers: { "Content-Type": "application/json" } }));
  const changed = vi.fn().mockResolvedValue(undefined);
  render(<Accounts stats={poolStats()} adminAccounts={admins()} onAccountsChanged={changed} operator />);
  fireEvent.click(screen.getByRole("button", { name: "Edit workspace Team Alpha" }));
  const form = screen.getByRole("form", { name: "Workspace label" });
  fireEvent.change(within(form).getByRole("textbox"), { target: { value: "Bolsistas" } });
  fireEvent.click(within(form).getByRole("radio", { name: "rose" }));
  fireEvent.click(within(form).getByRole("button", { name: "Save" }));

  await waitFor(() => expect(changed).toHaveBeenCalled());
  const [url, init] = fetchMock.mock.calls[0];
  expect(url).toBe("/admin/workspaces/ws-team");
  expect(init?.method).toBe("PUT");
  expect(JSON.parse(String(init?.body))).toEqual({ name: "Bolsistas", color: "rose" });
  await waitFor(() => expect(screen.queryByRole("form", { name: "Workspace label" })).toBeNull());
});

it("hides the workspace editor from non-operators", () => {
  render(<Accounts stats={poolStats()} adminAccounts={admins()} onAccountsChanged={noop} />);
  expect(screen.queryByRole("button", { name: "Edit workspace Team Alpha" })).toBeNull();
});
