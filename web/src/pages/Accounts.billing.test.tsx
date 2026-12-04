// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Accounts } from "./Accounts";
import { billingCycleDisplay } from "../ui";
import type { AccountStats, AdminAccount, PoolStats } from "../types";

vi.mock("../api", () => ({ consumeResetCredit: vi.fn(), mutateAccount: vi.fn(), reloadAccounts: vi.fn() }));
vi.mock("../components/AccountGovernance", () => ({ AccountGovernance: () => null }));
vi.mock("../components/AccountContribution", () => ({ AccountContribution: () => null }));

const DAY_MS = 86_400_000;
const inDays = (days: number) => new Date(Date.now() + days * DAY_MS).toISOString();

const codexStats = (overrides: Partial<AccountStats> = {}): AccountStats => ({
  id: "public-1", type: "codex", plan_type: "pro", reset_windows: { tier: "pro_or_higher", primary: "five_hour", secondary: "weekly" },
  status: "healthy", penalty: 0, primary_window_used_pct: 10, secondary_window_used_pct: 20, primary_window_available: true, secondary_window_available: true,
  primary_reset_minutes: 120, secondary_reset_minutes: 3000, primary_window_minutes: 300, secondary_window_minutes: 10080, primary_pace_ratio: 1, secondary_pace_ratio: 1,
  total_input_tokens: 0, total_cached_tokens: 0, total_output_tokens: 0, total_reasoning_tokens: 0, total_billable_tokens: 0, cache_hit_rate_pct: 0,
  score: 1, is_primary: false, subscription_cost_monthly: 200, subscription_spend: 200, subscription_billing_cycles: 1, subscription_label: "Pro", api_cost_estimate: 0, api_cost_last_30d: 0, roi: 0,
  ...overrides,
});
const stats = (account: AccountStats): PoolStats => ({
  total_accounts: 1, active_accounts: 1, accounts: [account], generated_at: new Date().toISOString(),
  aggregate: { total_input_tokens: 0, total_cached_tokens: 0, total_output_tokens: 0, total_billable_tokens: 0, total_reasoning_tokens: 0, overall_cache_hit_rate_pct: 0, total_api_cost: 0, total_subscription_cost: 0, total_subscription_monthly: 0, overall_roi: 0 },
});
const admin = (overrides: Partial<AdminAccount> = {}) => ({
  can_manage: true, id: "pool-codex", public_id: "public-1", type: "codex", plan_type: "pro",
  disabled: false, dead: false, inflight: 0, penalty: 0, score: 1, is_primary: false, state: "healthy", state_routable: true, usage: {}, totals: {},
  ...overrides,
}) as unknown as AdminAccount;

function renderAccounts(account: AccountStats, adminAccount: AdminAccount) {
  render(<Accounts stats={stats(account)} adminAccounts={[adminAccount]} onAccountsChanged={vi.fn().mockResolvedValue(undefined)} />);
}

beforeEach(() => {
  window.history.replaceState({}, "", "/?account=pool-codex");
  window.matchMedia = vi.fn().mockReturnValue({ matches: false, addEventListener() {}, removeEventListener() {} }) as unknown as typeof window.matchMedia;
});
afterEach(() => { cleanup(); vi.resetAllMocks(); });

it("shows the renewal countdown and monthly period for a renewing plan", () => {
  renderAccounts(codexStats({ billing_active_until: inDays(10), billing_period: "month", billing_will_renew: true }), admin());
  expect(screen.getByText("Billing cycle")).toBeTruthy();
  expect(screen.getByText("Renews in 10 days")).toBeTruthy();
  expect(screen.getByText(/monthly ·/)).toBeTruthy();
});

it("labels a yearly plan as annual", () => {
  renderAccounts(codexStats({ billing_active_until: inDays(200), billing_period: "year", billing_will_renew: true }), admin());
  expect(screen.getByText("Renews in 200 days")).toBeTruthy();
  expect(screen.getByText(/annual ·/)).toBeTruthy();
});

it("warns when the subscription will not renew", () => {
  renderAccounts(codexStats({ billing_active_until: inDays(10), billing_period: "month", billing_will_renew: false }), admin());
  expect(screen.getByText("Does not renew")).toBeTruthy();
  expect(screen.getByText(/monthly · ends/)).toBeTruthy();
  expect(screen.queryByText(/Renews in/)).toBeNull();
});

it("reports unavailable when the provider does not expose billing", () => {
  renderAccounts(codexStats({ billing_unsupported: true }), admin());
  expect(screen.getByText("Unavailable")).toBeTruthy();
});

it("reports unavailable when no billing record exists yet", () => {
  renderAccounts(codexStats(), admin());
  expect(screen.getByText("Unavailable")).toBeTruthy();
});

it("hides the billing section for non-codex accounts", () => {
  renderAccounts(codexStats({ type: "claude" }), admin({ type: "claude" }));
  expect(screen.queryByText("Billing cycle")).toBeNull();
});

it("flags a past renewal date as due", () => {
  const now = Date.now();
  const display = billingCycleDisplay(codexStats({ billing_active_until: new Date(now - DAY_MS).toISOString(), billing_period: "month", billing_will_renew: true }), now);
  expect(display.headline).toBe("Renewal due");
  expect(display.tone).toBe("ok");
});

it("uses the singular day label for a one-day countdown", () => {
  const now = Date.now();
  const display = billingCycleDisplay(codexStats({ billing_active_until: new Date(now + DAY_MS).toISOString(), billing_period: "month", billing_will_renew: true }), now);
  expect(display.headline).toBe("Renews in 1 day");
});

it("marks a non-renewing subscription with the warn tone", () => {
  const display = billingCycleDisplay(codexStats({ billing_active_until: inDays(3), billing_period: "month", billing_will_renew: false }));
  expect(display.tone).toBe("warn");
});

it("marks missing data with the unknown tone", () => {
  expect(billingCycleDisplay(codexStats()).tone).toBe("unknown");
  expect(billingCycleDisplay(codexStats({ billing_unsupported: true })).tone).toBe("unknown");
});
