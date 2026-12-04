// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { SetupPage } from "./Setup";
import { loadMyClients, setupLinkMyClient } from "../api";
import { type ClientCredential } from "../types";

vi.mock("../api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../api")>()),
  loadMyClients: vi.fn(),
  setupLinkMyClient: vi.fn(),
}));

const client: ClientCredential = { id: "c1", label: "Work laptop", status: "active", created_at: "2026-11-27T00:00:00Z" };
const base = window.location.origin;

beforeEach(() => {
  vi.mocked(loadMyClients).mockResolvedValue([client]);
  vi.mocked(setupLinkMyClient).mockResolvedValue({
    id: "c1",
    setup_urls: { antigravity: `${base}/config/antigravity/nonce-agy` },
    nonce_expires_at: new Date(Date.now() + 300_000).toISOString(),
  });
});
afterEach(() => { cleanup(); vi.resetAllMocks(); });

it("sets up Antigravity on Windows from the JSON config without running a downloaded script", async () => {
  render(<SetupPage />);
  fireEvent.click(await screen.findByRole("button", { name: "Antigravity" }));
  fireEvent.click(screen.getByRole("button", { name: "Generate link" }));
  await waitFor(() => expect(setupLinkMyClient).toHaveBeenCalledWith("c1"));

  const command = await screen.findByText((_, element) => element?.tagName === "PRE" && (element.textContent ?? "").startsWith("& {"));
  const text = command.textContent ?? "";
  expect(text).toContain(`irm "${base}/config/antigravity/nonce-agy"`);
  expect(text).not.toMatch(/\|\s*iex|Invoke-Expression/);
  expect(text).toContain("'.gemini\\antigravity-cli\\settings.json'");
  expect(text).toContain("[Environment]::SetEnvironmentVariable($_.Name, $_.Value, 'User')");
});
