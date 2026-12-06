// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { AccountContribution } from "./AccountContribution";
import { contributeAPIKey, exchangeAccountOAuth, exchangeClaudeRelogin, exchangeCodexRelogin, startAccountOAuth, startClaudeRelogin, startCodexRelogin, startZAILogin, startZAIRelogin, zaiLoginStatus, zaiReloginStatus } from "../api";

vi.mock("../api", async (importOriginal) => ({
  ...await importOriginal<typeof import("../api")>(),
  startAccountOAuth: vi.fn(), exchangeAccountOAuth: vi.fn(),
  startClaudeRelogin: vi.fn(), exchangeClaudeRelogin: vi.fn(),
  startCodexRelogin: vi.fn(), exchangeCodexRelogin: vi.fn(),
  contributeAPIKey: vi.fn(),
  startZAILogin: vi.fn(), zaiLoginStatus: vi.fn(),
  startZAIRelogin: vi.fn(), zaiReloginStatus: vi.fn(),
}));

beforeEach(() => {
  vi.spyOn(window, "open").mockReturnValue(null);
  vi.mocked(startAccountOAuth).mockResolvedValue({ oauth_url: "https://claude.com/authorize", verifier: "synthetic-verifier", state: "session-state" });
  vi.mocked(exchangeAccountOAuth).mockResolvedValue({ success: true, account_id: "claude-account" });
});

it("separates Qwen browser sign-in from the API-key-only form", async () => {
  vi.mocked(contributeAPIKey).mockResolvedValue({ success: true, account_id: "qwen-account" });
  const onAdded = vi.fn().mockResolvedValue(undefined);
  render(<AccountContribution onClose={vi.fn()} onAdded={onAdded} />);
  fireEvent.click(screen.getByRole("button", { name: "Qwen" }));
  expect(screen.getByRole("button", { name: "Sign in to Qwen" })).toBeTruthy();
  expect(screen.queryByLabelText("Qwen API key")).toBeNull();
  expect(screen.queryByLabelText("Credit source")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Qwen API key" }));
  fireEvent.change(screen.getByLabelText("Qwen API key"), { target: { value: "sk-sp-synthetic-test-key" } });
  expect(screen.queryByRole("button", { name: "Sign in to Qwen" })).toBeNull();
  expect(screen.queryByLabelText("Credit source")).toBeNull();
  expect(screen.queryByLabelText("Alibaba Cloud AccessKey ID")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Add to pool" }));
  await waitFor(() => expect(onAdded).toHaveBeenCalledOnce());
  expect(contributeAPIKey).toHaveBeenCalledWith("qwen", "sk-sp-synthetic-test-key");
});

it("keeps a rejected Qwen contribution open and shows the discovery error", async () => {
  vi.mocked(contributeAPIKey).mockRejectedValue(new Error("Qwen model discovery failed; the account was not added"));
  const onAdded = vi.fn();
  render(<AccountContribution onClose={vi.fn()} onAdded={onAdded} />);
  fireEvent.click(screen.getByRole("button", { name: "Qwen API key" }));
  fireEvent.change(screen.getByLabelText("Qwen API key"), { target: { value: "sk-sp-test" } });
  fireEvent.click(screen.getByRole("button", { name: "Add to pool" }));
  expect((await screen.findByRole("alert")).textContent).toContain("discovery failed");
  expect(onAdded).not.toHaveBeenCalled();
});
afterEach(() => { cleanup(); vi.resetAllMocks(); vi.restoreAllMocks(); });

async function start(provider: "Claude" | "Codex" = "Claude") {
  const onAdded = vi.fn().mockResolvedValue(undefined);
  render(<AccountContribution onClose={vi.fn()} onAdded={onAdded} />);
  fireEvent.click(screen.getByRole("button", { name: provider }));
  fireEvent.click(screen.getByRole("button", { name: `Sign in to ${provider}` }));
  const input = await screen.findByLabelText(provider === "Claude" ? "Claude authentication code" : "Authorization code or callback URL");
  return { input, onAdded };
}

it("explains and submits the full Claude authentication code", async () => {
  const { input, onAdded } = await start();
  expect(screen.getByText(/including the # and everything after it/)).toBeTruthy();
  fireEvent.change(input, { target: { value: "  synthetic-code#session-state  " } });
  fireEvent.click(screen.getByRole("button", { name: "Add to pool" }));
  await waitFor(() => expect(onAdded).toHaveBeenCalledOnce());
  expect(exchangeAccountOAuth).toHaveBeenCalledWith("claude", "synthetic-code#session-state", "synthetic-verifier");
});

it.each(["synthetic-code#another-state", "synthetic-code#", "#session-state"])("rejects an invalid Claude code before sending it and allows correction: %s", async (code) => {
  const { input, onAdded } = await start();
  fireEvent.change(input, { target: { value: code } });
  fireEvent.click(screen.getByRole("button", { name: "Add to pool" }));
  expect((await screen.findByRole("alert")).textContent).toContain("does not match this sign-in session");
  expect(exchangeAccountOAuth).not.toHaveBeenCalled();
  expect(onAdded).not.toHaveBeenCalled();
  fireEvent.change(input, { target: { value: "synthetic-code#session-state" } });
  fireEvent.click(screen.getByRole("button", { name: "Add to pool" }));
  await waitFor(() => expect(onAdded).toHaveBeenCalledOnce());
  expect(startAccountOAuth).toHaveBeenCalledOnce();
});

it.each(["Claude", "Codex"] as const)("continues accepting matching callback URLs for %s", async (provider) => {
  const { input, onAdded } = await start(provider);
  fireEvent.change(input, { target: { value: "https://example.test/callback?code=synthetic-code&state=session-state" } });
  fireEvent.click(screen.getByRole("button", { name: "Add to pool" }));
  await waitFor(() => expect(onAdded).toHaveBeenCalledOnce());
  expect(exchangeAccountOAuth).toHaveBeenCalledWith(provider.toLowerCase(), "synthetic-code", "synthetic-verifier");
});

it("rejects callback URLs from another session", async () => {
  const { input } = await start();
  fireEvent.change(input, { target: { value: "https://example.test/callback?code=synthetic-code&state=another-state" } });
  fireEvent.click(screen.getByRole("button", { name: "Add to pool" }));
  expect((await screen.findByRole("alert")).textContent).toContain("Callback does not match");
  expect(exchangeAccountOAuth).not.toHaveBeenCalled();
});

it.each(["claude", "codex"] as const)("renews the selected %s account through its relogin flow", async (provider) => {
  const startRelogin = provider === "claude" ? startClaudeRelogin : startCodexRelogin;
  const exchangeRelogin = provider === "claude" ? exchangeClaudeRelogin : exchangeCodexRelogin;
  vi.mocked(startRelogin).mockResolvedValue({ oauth_url: "https://example.test/authorize", verifier: "relogin-verifier", state: "relogin-state" });
  vi.mocked(exchangeRelogin).mockResolvedValue({ success: true, account_id: "existing-account" });
  const onAdded = vi.fn().mockResolvedValue(undefined);
  render(<AccountContribution onClose={vi.fn()} onAdded={onAdded} reloginAccountID="existing-account" reloginProvider={provider} />);
  expect(screen.getByRole("heading", { name: "Relogin account" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Codex" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Claude" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: `Sign in to ${provider === "claude" ? "Claude" : "Codex"}` }));
  const input = await screen.findByLabelText(provider === "claude" ? "Claude authentication code" : "Authorization code or callback URL");
  expect(startRelogin).toHaveBeenCalledWith("existing-account");
  fireEvent.change(input, { target: { value: provider === "claude" ? "new-code#relogin-state" : "new-code" } });
  fireEvent.click(screen.getByRole("button", { name: "Save credentials" }));
  await waitFor(() => expect(onAdded).toHaveBeenCalledOnce());
  expect(exchangeRelogin).toHaveBeenCalledWith(provider === "claude" ? "new-code#relogin-state" : "new-code", "relogin-verifier");
  expect(startAccountOAuth).not.toHaveBeenCalled();
  expect(exchangeAccountOAuth).not.toHaveBeenCalled();
});

it("keeps the Claude relogin dialog open when another account is rejected", async () => {
  vi.mocked(startClaudeRelogin).mockResolvedValue({ oauth_url: "https://claude.com/authorize", verifier: "relogin-verifier", state: "relogin-state" });
  vi.mocked(exchangeClaudeRelogin).mockRejectedValue(new Error("signed-in Claude account does not match the existing pool account"));
  const onAdded = vi.fn().mockResolvedValue(undefined);
  render(<AccountContribution onClose={vi.fn()} onAdded={onAdded} reloginAccountID="existing-account" reloginProvider="claude" />);
  fireEvent.click(screen.getByRole("button", { name: "Sign in to Claude" }));
  fireEvent.change(await screen.findByLabelText("Claude authentication code"), { target: { value: "new-code#relogin-state" } });
  fireEvent.click(screen.getByRole("button", { name: "Save credentials" }));
  expect((await screen.findByRole("alert")).textContent).toContain("does not match");
  expect(onAdded).not.toHaveBeenCalled();
  expect(screen.getByRole("dialog")).toBeTruthy();
});

it("adds a Google AI Studio API key", async () => {
  vi.mocked(contributeAPIKey).mockResolvedValue({ success: true, account_id: "aistudio-account" });
  const onAdded = vi.fn().mockResolvedValue(undefined);
  render(<AccountContribution onClose={vi.fn()} onAdded={onAdded} />);
  fireEvent.click(screen.getByRole("button", { name: "Google AI Studio" }));
  fireEvent.change(screen.getByLabelText("Google AI Studio API key"), { target: { value: "AIza-synthetic-test-key" } });
  fireEvent.click(screen.getByRole("button", { name: "Add to pool" }));
  await waitFor(() => expect(onAdded).toHaveBeenCalledOnce());
  expect(contributeAPIKey).toHaveBeenCalledWith("aistudio", "AIza-synthetic-test-key");
});

it("signs a Z.ai account in again through its bound relogin flow", async () => {
  vi.mocked(startZAIRelogin).mockResolvedValue({ oauth_url: "https://chat.z.ai/api/oauth/authorize", session_id: "zai-session" });
  vi.mocked(zaiReloginStatus).mockResolvedValue({ status: "complete", account_id: "zai-account" });
  const onAdded = vi.fn().mockResolvedValue(undefined);
  render(<AccountContribution onClose={vi.fn()} onAdded={onAdded} reloginAccountID="zai-account" reloginProvider="zai" />);
  expect(screen.getByRole("heading", { name: "Relogin account" })).toBeTruthy();
  expect(screen.getByText(/switches to project access tokens/)).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Sign in to Z.ai" }));
  await waitFor(() => expect(onAdded).toHaveBeenCalledOnce(), { timeout: 4000 });
  expect(startZAIRelogin).toHaveBeenCalledWith("zai-account");
  expect(zaiReloginStatus).toHaveBeenCalledWith("zai-session");
  expect(startZAILogin).not.toHaveBeenCalled();
  expect(zaiLoginStatus).not.toHaveBeenCalled();
});

it.each([
  "Z.ai login expired; start a new login",
  "Z.ai account has no active Individual Coding Plan",
])("shows the Z.ai error %s as sent", async (message) => {
  vi.mocked(startZAILogin).mockResolvedValue({ oauth_url: "https://chat.z.ai/api/oauth/authorize", session_id: "zai-session" });
  vi.mocked(zaiLoginStatus).mockResolvedValue({ status: "error", error: message });
  const onAdded = vi.fn().mockResolvedValue(undefined);
  render(<AccountContribution onClose={vi.fn()} onAdded={onAdded} />);
  fireEvent.click(screen.getByRole("button", { name: "Z.ai" }));
  fireEvent.click(screen.getByRole("button", { name: "Sign in to Z.ai" }));
  const alert = await screen.findByRole("alert", {}, { timeout: 4000 });
  expect(alert.textContent).toBe(message);
  expect(onAdded).not.toHaveBeenCalled();
});
