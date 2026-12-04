import { useCallback, useEffect, useRef, useState } from "react";
import { ConnectionInterruptedError, loadAccountTable, loadAccountTableStats, loadModelCatalog, loadPoolStats, loadRecentErrors, loadSignalAnalytics } from "./api";
import type { View } from "./navigation";
import { ResponseVersion } from "./response-version";
import type { AdminAccount, ModelDescriptor, PassportPrincipal, PoolStats, RecentError, SignalAnalytics } from "./types";

type PageData =
  | { view: "pulse"; stats: PoolStats; signal: SignalAnalytics; recentErrors: RecentError[] }
  | { view: "insights"; stats: PoolStats; signal: SignalAnalytics }
  | { view: "accounts"; stats: PoolStats; accounts: AdminAccount[] }
  | { view: "models"; models: ModelDescriptor[] };

type Snapshot = { scope: string; data: PageData | null; loading: boolean; error: string };

export function usePageData(view: View, principal: PassportPrincipal | null, enabled: boolean) {
  // Members share the accounts view; the server scopes it to the accounts they own.
  const managed = enabled && principal?.status === "active" && (
    principal.kind === "operator" && (view === "pulse" || view === "insights" || view === "accounts" || view === "models")
    || principal.kind === "member" && view === "accounts"
  );
  const scope = managed ? JSON.stringify([principal.id, view]) : null;
  const activeScope = useRef<string | null>(null);
  const request = useRef<AbortController | null>(null);
  const [guard] = useState(() => new ResponseVersion());
  const [snapshot, setSnapshot] = useState<Snapshot | null>(null);
  // A dropped connection is retried a few times right away instead of
  // leaving the error up until the next 30-second poll.
  const quickRetry = useRef<{ timer: number | null; attempts: number }>({ timer: null, attempts: 0 });

  const refresh = useCallback(async (): Promise<boolean> => {
    if (!scope || activeScope.current !== scope) return false;
    const version = guard.begin();
    request.current?.abort();
    const controller = new AbortController();
    request.current = controller;
    setSnapshot(current => ({ scope, data: current?.scope === scope ? current.data : null, loading: true, error: "" }));
    try {
      let data: PageData;
      switch (view) {
        case "pulse": {
          const [stats, signal, recentErrors] = await Promise.all([
            loadPoolStats(controller.signal), loadSignalAnalytics(controller.signal), loadRecentErrors(controller.signal),
          ]);
          data = { view, stats, signal, recentErrors };
          break;
        }
        case "insights": {
          const [stats, signal] = await Promise.all([loadPoolStats(controller.signal), loadSignalAnalytics(controller.signal)]);
          data = { view, stats, signal };
          break;
        }
        case "accounts": {
          const [stats, accounts] = await Promise.all([loadAccountTableStats(controller.signal), loadAccountTable(controller.signal)]);
          data = { view, stats, accounts };
          break;
        }
        case "models": {
          const catalog = await loadModelCatalog(controller.signal, { complete: true });
          data = { view, models: catalog.models };
          break;
        }
        default:
          throw new Error("This page does not load dashboard data");
      }
      if (!guard.isCurrent(version) || activeScope.current !== scope) return false;
      quickRetry.current.attempts = 0;
      setSnapshot({ scope, data, loading: false, error: "" });
      return true;
    } catch (cause) {
      if (!guard.isCurrent(version) || activeScope.current !== scope) return false;
      controller.abort();
      const interrupted = cause instanceof ConnectionInterruptedError || cause instanceof TypeError;
      setSnapshot({ scope, data: null, loading: false, error: interrupted ? new ConnectionInterruptedError().message : cause instanceof Error ? cause.message : "Unable to refresh page data" });
      if (interrupted && quickRetry.current.timer === null && quickRetry.current.attempts < 3) {
        quickRetry.current.attempts++;
        quickRetry.current.timer = window.setTimeout(() => {
          quickRetry.current.timer = null;
          if (activeScope.current === scope && !request.current) void refresh();
        }, 3_000);
      }
      return false;
    } finally {
      if (request.current === controller) request.current = null;
    }
  }, [guard, scope, view]);

  useEffect(() => {
    activeScope.current = scope;
    if (scope) {
      let timer: number | null = null;
      const stopPolling = () => {
        if (timer !== null) window.clearInterval(timer);
        timer = null;
      };
      const syncVisibility = () => {
        if (document.visibilityState !== "visible") {
          stopPolling();
          return;
        }
        if (timer !== null) return;
        if (!request.current) void refresh();
        timer = window.setInterval(() => {
          if (document.visibilityState === "visible" && !request.current) void refresh();
        }, 30_000);
      };
      document.addEventListener("visibilitychange", syncVisibility);
      syncVisibility();
      return () => {
        document.removeEventListener("visibilitychange", syncVisibility);
        stopPolling();
        if (quickRetry.current.timer !== null) window.clearTimeout(quickRetry.current.timer);
        quickRetry.current = { timer: null, attempts: 0 };
        activeScope.current = null;
        guard.invalidate();
        request.current?.abort();
        request.current = null;
      };
    }
    setSnapshot(null);
  }, [guard, refresh, scope]);

  const current = scope && snapshot?.scope === scope ? snapshot : null;
  return {
    managed,
    data: current?.data ?? null,
    loading: managed && (current === null || current.loading),
    error: current?.error ?? "",
    refresh,
  };
}
