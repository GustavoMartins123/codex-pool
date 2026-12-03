// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { AccountGovernanceForm } from "./AccountGovernance";
import { normalizeQuotaShare } from "./QuotaShareFields";
import * as api from "../governance-api";
import { loadModelCatalog } from "../api";

vi.mock("../governance-api", async (original) => ({ ...await original<typeof import("../governance-api")>(), loadSharing: vi.fn(), createGrant: vi.fn(), updateGrant: vi.fn(), loadPolicies: vi.fn() }));
vi.mock("../api", async (original) => ({ ...await original<typeof import("../api")>(), loadModelCatalog: vi.fn() }));

const grant: api.Grant = { id: "grant-one", recipient_id: "bob", models: ["gpt-5.5"], budget: { daily_requests: 5 }, quota_share: { weekly_percent: 50, clients: { laptop: { weekly_percent: 20 } } }, expires_at: "2099-01-01T00:00:00Z", revision: 1, reason: "Team access" };
const sharing: api.SharingView = {
  provider: "codex", id: "private", revision: 3, owner: true, operator_may_delegate: false, grants: [grant], quota_share_supported: true,
  recipient_clients: { bob: [{ id: "desk", label: "Desk" }, { id: "laptop", label: "Laptop" }] },
  quota_usage: { "grant-one": [{ window: "weekly", used_percent: 12.5, limit_percent: 50, account_used_percent: 40, clients: { laptop: 12.5 } }] },
};
beforeEach(() => { vi.mocked(api.loadSharing).mockResolvedValue(sharing); vi.mocked(loadModelCatalog).mockResolvedValue({ models: [{ id: "gpt-5.5", provider: "codex", protocol: "responses", available_now: true }] }); });
afterEach(() => { cleanup(); vi.resetAllMocks(); });
const change = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });
const help = () => { const button = screen.getByRole("button", { name: "Save account access" }); return document.getElementById(button.getAttribute("aria-describedby")!)!.textContent ?? ""; };

it("saves a grant that carries only a quota share", async () => {
  vi.mocked(api.loadSharing).mockResolvedValue({ ...sharing, grants: [], recipient_clients: {}, quota_usage: {} });
  vi.mocked(api.createGrant).mockImplementation(async (_provider, _id, value) => ({ ...sharing, revision: 4, grants: [{ ...value, revision: 1 }] }));
  render(<AccountGovernanceForm provider="codex" id="private" sharingOnly />);
  await screen.findByLabelText("Recipient principal ID");
  change("Recipient principal ID", "carol");
  fireEvent.click(within(screen.getByRole("group", { name: "Granted models" })).getByRole("checkbox", { name: "gpt-5.5" }));
  change("Expires at", "2099-01-01T12:00"); change("Grant reason", "Half of the week"); change("Daily requests", "0");
  expect(help()).toContain("Set a positive daily or monthly request or token budget, or a quota share.");
  expect(screen.getByText(/become available once this recipient has access/)).toBeTruthy();
  change("Weekly share (%)", "50");
  expect(help()).toContain("Ready to save this account grant.");
  fireEvent.click(screen.getByRole("button", { name: "Save account access" }));
  await screen.findByText("Account grant created");
  expect(api.createGrant).toHaveBeenCalledWith("codex", "private", expect.objectContaining({ recipient_id: "carol", quota_share: { weekly_percent: 50 } }));
});

it("limits machine tokens inside the share and shows what each one used", async () => {
  vi.mocked(api.updateGrant).mockResolvedValue(sharing);
  render(<AccountGovernanceForm provider="codex" id="private" sharingOnly recipientID="bob" />);
  expect(await screen.findByText(/Weekly: 12\.5% of 50% used; account at 40\.0%/)).toBeTruthy();
  expect(within(screen.getByLabelText("Quota share usage")).getByText("Laptop: 12.5%")).toBeTruthy();
  await waitFor(() => expect((screen.getByLabelText("Laptop: weekly limit (%)") as HTMLInputElement).value).toBe("20"));
  expect((screen.getByLabelText("Weekly share (%)") as HTMLInputElement).value).toBe("50");

  change("Desk: weekly limit (%)", "60");
  expect(help()).toContain("Keep each machine limit within the recipient's share.");
  change("Desk: weekly limit (%)", "10");
  fireEvent.click(screen.getByRole("button", { name: "Save account access" }));
  await screen.findByText("Account access updated");
  expect(api.updateGrant).toHaveBeenCalledWith("codex", "private", expect.objectContaining({ id: "grant-one", budget: { daily_requests: 5 }, quota_share: { weekly_percent: 50, clients: { laptop: { weekly_percent: 20 }, desk: { weekly_percent: 10 } } } }));
});

it("drops unset windows and removes an empty share", () => {
  expect(normalizeQuotaShare({ weekly_percent: 0, five_hour_percent: 0, clients: { laptop: { weekly_percent: 0 } } })).toBeUndefined();
  expect(normalizeQuotaShare({ weekly_percent: 30, five_hour_percent: 0 })).toEqual({ weekly_percent: 30 });
});
