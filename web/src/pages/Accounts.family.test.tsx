// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Accounts } from "./Accounts";
import { setAccountPlanSharing } from "../api";
import type { AccountStats, AdminAccount, PoolStats } from "../types";

vi.mock("../api", async (importOriginal) => ({
  ...await importOriginal<typeof import("../api")>(),
  setAccountPlanSharing: vi.fn(),
}));
vi.mock("../components/AccountGovernance", () => ({ AccountGovernance: () => null }));

const account = (extra: Partial<AccountStats> = {}): AccountStats => ({
  id: "public-ag", type: "antigravity", plan_type: "g1-ultra-tier", plan_name: "Google AI Ultra", status: "healthy", penalty: 0,
  reset_windows: { tier: "unknown", primary: "five_hour", secondary: "weekly" },
  primary_window_used_pct: 0, secondary_window_used_pct: 0, primary_window_available: true, secondary_window_available: true,
  primary_reset_minutes: 0, secondary_reset_minutes: 0, primary_window_minutes: 300, secondary_window_minutes: 10080, primary_pace_ratio: 0, secondary_pace_ratio: 0,
  total_input_tokens: 0, total_cached_tokens: 0, total_output_tokens: 0, total_reasoning_tokens: 0, total_billable_tokens: 0, cache_hit_rate_pct: 0,
  score: 1, is_primary: false, subscription_cost_monthly: 0, subscription_spend: 0, subscription_billing_cycles: 0, subscription_label: "", api_cost_estimate: 0, api_cost_last_30d: 0, roi: 0,
  ...extra,
});
const stats = (item: AccountStats): PoolStats => ({
  total_accounts: 1, active_accounts: 1, accounts: [item], generated_at: new Date().toISOString(),
  aggregate: { total_input_tokens: 0, total_cached_tokens: 0, total_output_tokens: 0, total_billable_tokens: 0, total_reasoning_tokens: 0, overall_cache_hit_rate_pct: 0, total_api_cost: 0, total_subscription_cost: 0, total_subscription_monthly: 0, overall_roi: 0 },
});
const admin = (canManage: boolean, sharing?: string) => ({
  can_manage: canManage, can_verify: true, id: "pool-ag", public_id: "public-ag", type: "antigravity", plan_type: "g1-ultra-tier", plan_name: "Google AI Ultra", plan_sharing: sharing,
  disabled: false, dead: false, inflight: 0, penalty: 0, score: 1, is_primary: false, state: "healthy", state_routable: true, usage: {}, totals: {},
}) as unknown as AdminAccount;

beforeEach(() => {
  window.history.replaceState({}, "", "/?account=pool-ag");
  window.matchMedia = vi.fn().mockReturnValue({ matches: false, addEventListener() {}, removeEventListener() {} }) as unknown as typeof window.matchMedia;
});
afterEach(() => { cleanup(); vi.resetAllMocks(); vi.restoreAllMocks(); });

it("names the plan as Google does and marks a family plan in the list and details", () => {
  render(<Accounts stats={stats(account({ plan_sharing: "family" }))} adminAccounts={[admin(true, "family")]} onAccountsChanged={vi.fn().mockResolvedValue(undefined)} />);

  const row = screen.getByRole("button", { name: "Open Antigravity Google AI Ultra family plan details" });
  expect(within(row).getByText("Google AI Ultra")).toBeTruthy();
  expect(within(row).getByText("Family")).toBeTruthy();
  expect(row.textContent).not.toContain("g1-ultra-tier");

  const details = screen.getByRole("complementary", { name: /Account details/ });
  expect(within(details).getByText(/Antigravity · Google AI Ultra/)).toBeTruthy();
  expect(within(details).getByText("Family plan", { selector: ".plan-chip" })).toBeTruthy();
  expect((within(details).getByRole("checkbox", { name: "Family plan" }) as HTMLInputElement).checked).toBe(true);
});

it("falls back to the plan id and shows no family mark for the account's own plan", () => {
  render(<Accounts stats={stats(account({ plan_name: undefined, plan_type: "free-tier" }))} adminAccounts={[admin(true)]} onAccountsChanged={vi.fn().mockResolvedValue(undefined)} />);
  const row = screen.getByRole("button", { name: "Open Antigravity free-tier details" });
  expect(within(row).queryByText("Family")).toBeNull();
  expect((screen.getByRole("checkbox", { name: "Family plan" }) as HTMLInputElement).checked).toBe(false);
});

it("records the family plan and refreshes the accounts", async () => {
  vi.mocked(setAccountPlanSharing).mockResolvedValue({ account_id: "pool-ag", plan_sharing: "family" });
  const onAccountsChanged = vi.fn().mockResolvedValue(undefined);
  render(<Accounts stats={stats(account())} adminAccounts={[admin(true)]} onAccountsChanged={onAccountsChanged} />);

  fireEvent.click(screen.getByRole("checkbox", { name: "Family plan" }));

  await waitFor(() => expect(setAccountPlanSharing).toHaveBeenCalledWith("pool-ag", "family"));
  await waitFor(() => expect(onAccountsChanged).toHaveBeenCalledOnce());
});

it("hides the family control from people who cannot manage the account", () => {
  render(<Accounts stats={stats(account({ plan_sharing: "family" }))} adminAccounts={[admin(false, "family")]} onAccountsChanged={vi.fn().mockResolvedValue(undefined)} />);
  expect(screen.queryByRole("checkbox", { name: "Family plan" })).toBeNull();
  expect(screen.getAllByText(/Family/).length).toBeGreaterThan(0);
});
