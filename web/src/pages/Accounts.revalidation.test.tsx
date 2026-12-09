// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Accounts } from "./Accounts";
import { verifyAccount } from "../api";
import type { AccountStats, AdminAccount, PoolStats } from "../types";

vi.mock("../api", async (importOriginal) => ({
  ...await importOriginal<typeof import("../api")>(),
  verifyAccount: vi.fn(),
}));
vi.mock("../components/AccountGovernance", () => ({ AccountGovernance: () => null }));

const verificationURL = "https://accounts.google.com/v3/signin/continue?sarp=1&scc=1&continue=https%3A%2F%2Fexample.test";
const account: AccountStats = {
  id: "public-ag", type: "antigravity", plan_type: "free-tier", status: "verification_required", needs_verification: true, penalty: 0,
  reset_windows: { tier: "unknown", primary: "five_hour", secondary: "weekly" },
  primary_window_used_pct: 0, secondary_window_used_pct: 0, primary_window_available: true, secondary_window_available: true,
  primary_reset_minutes: 0, secondary_reset_minutes: 0, primary_window_minutes: 300, secondary_window_minutes: 10080, primary_pace_ratio: 0, secondary_pace_ratio: 0,
  total_input_tokens: 0, total_cached_tokens: 0, total_output_tokens: 0, total_reasoning_tokens: 0, total_billable_tokens: 0, cache_hit_rate_pct: 0,
  score: 0, is_primary: false, subscription_cost_monthly: 0, subscription_spend: 0, subscription_billing_cycles: 0, subscription_label: "", api_cost_estimate: 0, api_cost_last_30d: 0, roi: 0,
};
const stats: PoolStats = {
  total_accounts: 1, active_accounts: 0, accounts: [account], generated_at: new Date().toISOString(),
  aggregate: { total_input_tokens: 0, total_cached_tokens: 0, total_output_tokens: 0, total_billable_tokens: 0, total_reasoning_tokens: 0, overall_cache_hit_rate_pct: 0, total_api_cost: 0, total_subscription_cost: 0, total_subscription_monthly: 0, overall_roi: 0 },
};
const admin = (canVerify: boolean) => ({
  can_manage: true, can_verify: canVerify, id: "pool-ag", public_id: "public-ag", type: "antigravity", plan_type: "free-tier", email: "person@example.test",
  needs_verification: true, health_blocked: true, verification_url: verificationURL,
  disabled: false, dead: false, inflight: 0, penalty: 0, score: 0, is_primary: false, state: "needs_verification", state_routable: false, usage: {}, totals: {},
}) as unknown as AdminAccount;

const returnToTab = () => act(() => { window.dispatchEvent(new Event("focus")); });

beforeEach(() => {
  window.history.replaceState({}, "", "/?account=pool-ag");
  window.matchMedia = vi.fn().mockReturnValue({ matches: false, addEventListener() {}, removeEventListener() {} }) as unknown as typeof window.matchMedia;
});
afterEach(() => { cleanup(); vi.resetAllMocks(); vi.restoreAllMocks(); });

it("checks the account again once the operator returns from Google's verification", async () => {
  vi.mocked(verifyAccount).mockResolvedValue({ account_id: "pool-ag", status: "healthy", checked_at: "2026-12-09T18:00:00Z" });
  const onAccountsChanged = vi.fn().mockResolvedValue(undefined);
  render(<Accounts stats={stats} adminAccounts={[admin(true)]} onAccountsChanged={onAccountsChanged} />);

  expect(screen.getByText(/complete Google's verification for this account; the pool checks it again when you come back to this tab/)).toBeTruthy();
  returnToTab();
  expect(verifyAccount).not.toHaveBeenCalled();

  const link = screen.getByRole("link", { name: "Verify person@example.test" });
  link.addEventListener("click", (event) => event.preventDefault());
  fireEvent.click(link);
  returnToTab();

  await waitFor(() => expect(verifyAccount).toHaveBeenCalledWith("pool-ag"));
  expect(await screen.findByText("Access healthy")).toBeTruthy();
  await waitFor(() => expect(onAccountsChanged).toHaveBeenCalled());

  returnToTab();
  expect(verifyAccount).toHaveBeenCalledTimes(1);
});

it("does not check an account the operator cannot verify", () => {
  render(<Accounts stats={stats} adminAccounts={[admin(false)]} onAccountsChanged={vi.fn().mockResolvedValue(undefined)} />);
  const link = screen.getByRole("link", { name: "Verify person@example.test" });
  link.addEventListener("click", (event) => event.preventDefault());
  fireEvent.click(link);
  returnToTab();
  expect(verifyAccount).not.toHaveBeenCalled();
});
