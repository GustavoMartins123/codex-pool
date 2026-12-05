// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { AccountShare, SharedWithMe } from "./AccountShare";
import * as api from "../governance-api";

vi.mock("../governance-api", async (original) => ({ ...await original<typeof import("../governance-api")>(), loadSharing: vi.fn(), loadSharingPeople: vi.fn(), loadSharedWithMe: vi.fn(), createGrant: vi.fn(), updateGrant: vi.fn(), revokeGrant: vi.fn() }));

const bobGrant: api.Grant = { id: "bob-share", recipient_id: "bob", models: ["*"], budget: {}, quota_share: { weekly_percent: 30 }, expires_at: "2099-01-01T00:00:00Z", revision: 2, reason: "Shares up to 30% of the weekly quota" };
const sharing: api.SharingView = {
  provider: "codex", id: "mine", revision: 4, owner: true, operator_may_delegate: false, grants: [bobGrant], quota_share_supported: true,
  recipient_names: { bob: "Bob" },
  quota_usage: { "bob-share": [{ window: "weekly", used_percent: 12, limit_percent: 30, account_used_percent: 70 }] },
};
const people: api.SharingPerson[] = [{ id: "bob", name: "Bob", kind: "member" }, { id: "op", name: "Operator", kind: "operator" }];

beforeEach(() => {
  vi.mocked(api.loadSharing).mockResolvedValue(sharing);
  vi.mocked(api.loadSharingPeople).mockResolvedValue(people);
});
afterEach(() => { cleanup(); vi.resetAllMocks(); });

it("shows each person's own use against their limit", async () => {
  render(<AccountShare provider="codex" id="mine" />);
  const card = await screen.findByRole("article", { name: "Shared with Bob" });
  expect(within(card).getByText("Up to 30% of the weekly quota · until " + new Date(bobGrant.expires_at).toLocaleDateString())).toBeTruthy();
  expect(within(card).getByText("12% of 30%")).toBeTruthy();
  expect(within(card).getByRole("img").getAttribute("aria-label")).toBe("Weekly: Bob used 12% of 30%; the account is at 70%");
});

it("shares with a person picked by name using a slider", async () => {
  vi.mocked(api.createGrant).mockImplementation(async (_provider, _id, value) => ({ ...sharing, revision: 5, grants: [bobGrant, { ...value, revision: 1 }], recipient_names: { bob: "Bob", op: "Operator" } }));
  render(<AccountShare provider="codex" id="mine" />);
  fireEvent.click(await screen.findByRole("button", { name: "Share with someone" }));
  const select = screen.getByLabelText("Share with");
  // Bob already has access, so only the operator is offered.
  expect(within(select).queryByRole("option", { name: "Bob" })).toBeNull();
  fireEvent.change(select, { target: { value: "op" } });
  const slider = screen.getByLabelText("Weekly limit");
  expect(slider.getAttribute("max")).toBe("70");
  fireEvent.change(slider, { target: { value: "50" } });
  expect(screen.getByText(/Operator can use up to 50% of the weekly quota/)).toBeTruthy();
  expect(screen.getByText(/you and everyone else keep 20% of the week/)).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Share" }));
  await screen.findByText("Account shared with Operator");
  expect(api.createGrant).toHaveBeenCalledWith("codex", "mine", expect.objectContaining({ recipient_id: "op", models: ["*"], budget: {}, quota_share: { weekly_percent: 50 } }));
});

it("refuses a limit beyond what other shares leave", async () => {
  vi.mocked(api.loadSharing).mockResolvedValue({ ...sharing, grants: [{ ...bobGrant, quota_share: { weekly_percent: 100 } }] });
  render(<AccountShare provider="codex" id="mine" />);
  fireEvent.click(await screen.findByRole("button", { name: "Share with someone" }));
  fireEvent.change(screen.getByLabelText("Share with"), { target: { value: "op" } });
  expect(screen.getByText("Other shares already reserve the whole week. Lower one of them first.")).toBeTruthy();
  expect((screen.getByRole("button", { name: "Share" }) as HTMLButtonElement).disabled).toBe(true);
});

it("changes a limit and keeps the grant's models and end date", async () => {
  vi.mocked(api.updateGrant).mockResolvedValue(sharing);
  render(<AccountShare provider="codex" id="mine" />);
  fireEvent.click(await screen.findByRole("button", { name: "Change limit" }));
  fireEvent.change(screen.getByLabelText("Weekly limit"), { target: { value: "40" } });
  fireEvent.click(screen.getByRole("button", { name: "Save limit" }));
  await screen.findByText("Limit for Bob saved");
  expect(api.updateGrant).toHaveBeenCalledWith("codex", "mine", expect.objectContaining({ id: "bob-share", grant_revision: 2, models: ["*"], expires_at: bobGrant.expires_at, quota_share: { weekly_percent: 40 } }));
});

it("asks before it stops sharing", async () => {
  vi.mocked(api.revokeGrant).mockResolvedValue();
  render(<AccountShare provider="codex" id="mine" />);
  fireEvent.click(await screen.findByRole("button", { name: "Stop sharing" }));
  expect(api.revokeGrant).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Confirm stop sharing" }));
  await screen.findByText("Stopped sharing with Bob");
  expect(api.revokeGrant).toHaveBeenCalledWith("bob-share", 2);
});

it("shows the recipient their own use of each shared account", async () => {
  vi.mocked(api.loadSharedWithMe).mockResolvedValue([{ grant_id: "bob-share", provider: "codex", account_id: "mine", owner_name: "Alice", plan_type: "plus", quota_share: { weekly_percent: 50 }, expires_at: "2099-01-01T00:00:00Z", usage: [{ window: "weekly", used_percent: 40, limit_percent: 50, account_used_percent: 70 }] }]);
  render(<SharedWithMe />);
  const card = await screen.findByRole("article", { name: "Alice's codex account" });
  expect(within(card).getByText("40% of 50%")).toBeTruthy();
  expect(within(card).getByText(/Account at 70% in total/)).toBeTruthy();
});

it("stays hidden when nothing is shared with the recipient", async () => {
  vi.mocked(api.loadSharedWithMe).mockResolvedValue([]);
  const { container } = render(<SharedWithMe />);
  await vi.waitFor(() => expect(api.loadSharedWithMe).toHaveBeenCalled());
  await vi.waitFor(() => expect(container.textContent).toBe(""));
});
