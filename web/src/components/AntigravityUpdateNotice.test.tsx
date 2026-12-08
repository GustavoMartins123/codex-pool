// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { createElement } from "react";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { ANTIGRAVITY_NOTICE_MS, AntigravityUpdateNotice } from "./AntigravityUpdateNotice";
import type { AntigravityClientStatus } from "../types";

const newer: AntigravityClientStatus = { pinned_version: "1.5.26", pinned_cl: "1038183979", latest_version: "1.5.27", update_available: true };

beforeEach(() => {
  sessionStorage.clear();
  vi.useFakeTimers();
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

it("warns about a newer CLI release and dismisses itself", () => {
  render(createElement(AntigravityUpdateNotice, { client: newer }));
  const notice = screen.getByRole("status");
  expect(notice.textContent).toContain("Antigravity CLI 1.5.27 is out");
  expect(notice.textContent).toContain("1.5.26 (cl 1038183979)");
  act(() => { vi.advanceTimersByTime(ANTIGRAVITY_NOTICE_MS); });
  expect(screen.queryByRole("status")).toBeNull();
});

it("shows each release once per browser session and can be dismissed", () => {
  const first = render(createElement(AntigravityUpdateNotice, { client: newer }));
  fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));
  expect(screen.queryByRole("status")).toBeNull();
  first.unmount();

  render(createElement(AntigravityUpdateNotice, { client: newer }));
  expect(screen.queryByRole("status")).toBeNull();
  cleanup();

  render(createElement(AntigravityUpdateNotice, { client: { ...newer, latest_version: "1.5.28" } }));
  expect(screen.getByRole("status").textContent).toContain("1.5.28");
});

it("stays hidden without a newer release", () => {
  render(createElement(AntigravityUpdateNotice, { client: { pinned_version: "1.5.26", latest_version: "1.5.26", update_available: false } }));
  render(createElement(AntigravityUpdateNotice, { client: null }));
  expect(screen.queryByRole("status")).toBeNull();
});
