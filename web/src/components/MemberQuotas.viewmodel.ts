import { useCallback, useEffect, useRef, useState } from "react";
import { loadMemberQuotas, type MemberModelQuota } from "../api";

export type MemberQuotasViewModel = {
  models: MemberModelQuota[] | null;
  error: string;
  loading: boolean;
  provider: string;
  setProvider: (provider: string) => void;
  providers: string[];
  shown: MemberModelQuota[] | undefined;
  refresh: () => Promise<void>;
};

export function useMemberQuotasViewModel(): MemberQuotasViewModel {
  const [models, setModels] = useState<MemberModelQuota[] | null>(null);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(true);
  const [provider, setProvider] = useState("");
  const request = useRef<AbortController | null>(null);
  const version = useRef(0);

  const refresh = useCallback(async () => {
    const current = ++version.current;
    request.current?.abort();
    const controller = new AbortController();
    request.current = controller;
    // Previously authorized percentages disappear while permissions are rechecked.
    setModels(null);
    setLoading(true);
    setError("");
    try {
      const result = await loadMemberQuotas(controller.signal);
      if (current === version.current) setModels(result.models);
    } catch (cause) {
      if (current === version.current) {
        setError(cause instanceof Error ? cause.message : "Unable to load quotas");
      }
    } finally {
      if (current === version.current) {
        setLoading(false);
        request.current = null;
      }
    }
  }, []);

  useEffect(() => {
    void refresh();
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible" && !request.current) void refresh();
    }, 30_000);
    const focus = () => { void refresh(); };
    const visibility = () => {
      if (document.visibilityState === "visible") void refresh();
      else {
        version.current++;
        request.current?.abort();
        request.current = null;
        setModels(null);
      }
    };
    window.addEventListener("focus", focus);
    document.addEventListener("visibilitychange", visibility);
    return () => {
      version.current++;
      request.current?.abort();
      window.clearInterval(timer);
      window.removeEventListener("focus", focus);
      document.removeEventListener("visibilitychange", visibility);
    };
  }, [refresh]);

  const providers = [...new Set(models?.map(model => model.provider))];
  const shown = models?.filter(model => !provider || model.provider === provider);
  return { models, error, loading, provider, setProvider, providers, shown, refresh };
}
