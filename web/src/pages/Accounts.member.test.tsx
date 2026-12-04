// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Accounts } from "./Accounts";
import type { AccountStats, AdminAccount, PoolStats } from "../types";

vi.mock("../components/AccountGovernance", () => ({ AccountGovernance: () => <p>Account governance</p> }));
vi.mock("../components/OperatorAccountAccess", () => ({ OwnedAccountOperatorAccess: () => <p>Owner operator access</p> }));

const account = (id: string): AccountStats => ({
  id, type: "codex", plan_type: "plus", status: "healthy", penalty: 0,
  reset_windows: { tier: "unknown", primary: "five_hour", secondary: "weekly" },
  primary_window_used_pct: 0, secondary_window_used_pct: 0, primary_window_available: true, secondary_window_available: true,
  primary_reset_minutes: 0, secondary_reset_minutes: 0, primary_window_minutes: 300, secondary_window_minutes: 10080, primary_pace_ratio: 0, secondary_pace_ratio: 0,
  total_input_tokens: 0, total_cached_tokens: 0, total_output_tokens: 0, total_reasoning_tokens: 0, total_billable_tokens: 0, cache_hit_rate_pct: 0,
  score: 1, is_primary: false, subscription_cost_monthly: 0, subscription_spend: 0, subscription_billing_cycles: 0, subscription_label: "", api_cost_estimate: 0, api_cost_last_30d: 0, roi: 0,
}) as AccountStats;
const stats = (accounts: AccountStats[]): PoolStats => ({
  total_accounts: accounts.length, active_accounts: accounts.length, generated_at: new Date().toISOString(), accounts,
  aggregate: { total_input_tokens: 0, total_cached_tokens: 0, total_output_tokens: 0, total_billable_tokens: 0, total_reasoning_tokens: 0, overall_cache_hit_rate_pct: 0, total_api_cost: 0, total_subscription_cost: 0, total_subscription_monthly: 0, overall_roi: 0 },
});
const owned: AdminAccount = {
  can_manage: true, owned: true, can_verify: true, id: "carol-codex", public_id: "carol-codex", type: "codex", plan_type: "plus",
  disabled: false, dead: false, inflight: 0, penalty: 0, score: 1, is_primary: false, usage: {}, totals: {},
};
const noop = vi.fn().mockResolvedValue(undefined);

beforeEach(() => {
  window.localStorage.clear();
  window.history.replaceState({}, "", "/");
  window.matchMedia = vi.fn().mockReturnValue({ matches: false, addEventListener() {}, removeEventListener() {} }) as unknown as typeof window.matchMedia;
  window.requestAnimationFrame = ((callback: FrameRequestCallback) => { callback(0); return 0; }) as typeof window.requestAnimationFrame;
});
afterEach(() => { cleanup(); vi.restoreAllMocks(); });

it("gives a member the same table with their own account and only owner tools", () => {
  render(<Accounts stats={stats([account("carol-codex")])} adminAccounts={[owned]} onAccountsChanged={noop} canContribute />);
  expect(screen.getByRole("button", { name: "Add account" })).toBeTruthy();
  for (const name of ["Reload pool", "Export accounts", "Import accounts", "Add pool account"]) {
    expect(screen.queryByRole("button", { name })).toBeNull();
  }

  fireEvent.click(screen.getByRole("button", { name: /Open Codex plus details/ }));
  expect(screen.getByText("Account governance")).toBeTruthy();
  expect(screen.getByText("Owner operator access")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Disable account" })).toBeTruthy();
});

it("hides adding accounts from a member who may not contribute and explains an empty table", () => {
  render(<Accounts stats={stats([])} adminAccounts={[]} onAccountsChanged={noop} />);
  expect(screen.queryByRole("button", { name: "Add account" })).toBeNull();
  expect(screen.getByText("You have not added any accounts yet.")).toBeTruthy();
});

it("keeps the pool tools for operators", () => {
  render(<Accounts stats={stats([account("carol-codex")])} adminAccounts={[{ ...owned, owned: false }]} onAccountsChanged={noop} operator />);
  for (const name of ["Add pool account", "Reload pool", "Export accounts", "Import accounts"]) {
    expect(screen.getByRole("button", { name })).toBeTruthy();
  }
});
