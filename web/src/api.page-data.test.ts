import { afterEach, expect, it, vi } from "vitest";
import { ConnectionInterruptedError, loadAccountTable, loadAccountTableStats, loadModelCatalog, loadPoolStats, loadRecentErrors, loadSignalAnalytics } from "./api";

afterEach(() => vi.unstubAllGlobals());

it("passes cancellation to page data requests", async () => {
  const controller = new AbortController();
  const fetchMock = vi.fn(async (url: string) => new Response(JSON.stringify(url === "/api/account-table" ? [] : url === "/api/pool/recent-errors" ? { errors: [] } : {
    models: [], economics: [], hourly: [], origin_weekly: [], model_daily: [],
    quota_capacity: [], model_efficiency: [], reset_observations: [],
  }), { status: 200 }));
  vi.stubGlobal("fetch", fetchMock);
  await Promise.all([loadPoolStats(controller.signal), loadSignalAnalytics(controller.signal),
    loadModelCatalog(controller.signal), loadAccountTable(controller.signal), loadAccountTableStats(controller.signal), loadRecentErrors(controller.signal)]);
  for (const [, init] of fetchMock.mock.calls as unknown as Array<[string, RequestInit]>) {
    expect(init.signal).toBe(controller.signal);
    expect(init.credentials).toBe("same-origin");
  }
});

it("rejects an incomplete analytics response", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => new Response("{}", { status: 200 })));
  await expect(loadSignalAnalytics()).rejects.toThrow("economics must be an array");
});

it("rejects a malformed recent errors response", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => new Response('{"errors":[{"at":"2026-11-16T12:00:00Z"}]}', { status: 200 })));
  await expect(loadRecentErrors()).rejects.toThrow("Invalid recent errors response");
});

it("rejects a malformed catalog instead of presenting an empty catalog", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => new Response('{"models":null}', { status: 200 })));
  await expect(loadModelCatalog()).rejects.toThrow("models must be an array");
});

it("asks for the complete catalog only when requested", async () => {
  const fetchMock = vi.fn(async (_url: string) => new Response('{"models":[]}', { status: 200 }));
  vi.stubGlobal("fetch", fetchMock);
  await loadModelCatalog();
  await loadModelCatalog(undefined, { complete: true });
  expect(fetchMock.mock.calls.map(([url]) => url)).toEqual(["/api/pool/catalog", "/api/pool/catalog?complete=1"]);
});

it("reports a JSON body cut off in transit as a dropped connection, not malformed JSON", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => new Response('[{"can_manage":true,"id":"acc', { status: 200, headers: { "Content-Type": "application/json" } })));
  await expect(loadAccountTable()).rejects.toBeInstanceOf(ConnectionInterruptedError);
  vi.stubGlobal("fetch", vi.fn(async () => new Response("<!doctype html><title>app</title>", { status: 200, headers: { "Content-Type": "text/html" } })));
  await expect(loadAccountTable()).rejects.toThrow("Invalid JSON response (200)");
});
