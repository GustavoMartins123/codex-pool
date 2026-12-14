import { useCallback, useEffect, useRef, useState } from "react";
import {
  loadQwenTokenPlan,
  refreshQwenTokenPlan,
  saveQwenTokenPlan,
  type QwenTokenPlanConfig,
} from "../api";

export interface QwenTokenPlanDraft {
  mode: "none" | "personal_manual" | "team_api" | "personal_cloud" | "personal_browser";
  plan: string;
  total: string;
  remaining: string;
  cycleStart: string;
  cycleEnd: string;
  accessKeyID: string;
  accessKeySecret: string;
  securityToken: string;
  seatID: string;
}

export const emptyQwenTokenPlan = (): QwenTokenPlanDraft => ({
  mode: "none",
  plan: "",
  total: "",
  remaining: "",
  cycleStart: "",
  cycleEnd: "",
  accessKeyID: "",
  accessKeySecret: "",
  securityToken: "",
  seatID: "",
});

export function qwenTokenPlanConfig(draft: QwenTokenPlanDraft): QwenTokenPlanConfig | null {
  if (draft.mode === "none") return null;
  if (draft.mode === "personal_browser" || draft.mode === "personal_cloud") {
    throw new Error("Sign in to Alibaba Cloud to link automatic credit tracking.");
  }
  if (draft.mode === "team_api") {
    if (!draft.accessKeyID.trim() || !draft.accessKeySecret.trim() || !draft.seatID.trim()) {
      throw new Error("AccessKey ID, AccessKey secret and seat ID are required.");
    }
    return {
      mode: draft.mode,
      access_key_id: draft.accessKeyID.trim(),
      access_key_secret: draft.accessKeySecret.trim(),
      security_token: draft.securityToken.trim(),
      seat_id: draft.seatID.trim(),
    };
  }
  const total = Number(draft.total);
  const remaining = Number(draft.remaining);
  const start = new Date(draft.cycleStart);
  const end = new Date(draft.cycleEnd);
  if (!draft.total.trim() || !draft.remaining.trim() || !Number.isFinite(total)
    || !Number.isFinite(remaining) || total <= 0 || remaining < 0 || remaining > total) {
    throw new Error("Enter a positive credit allowance and a remaining balance between zero and the allowance.");
  }
  if (!Number.isFinite(start.valueOf()) || !Number.isFinite(end.valueOf()) || start.valueOf() > Date.now()
    || end.valueOf() <= Date.now() || end <= start) {
    throw new Error("Enter the current subscription cycle start and end.");
  }
  return {
    mode: draft.mode,
    plan: draft.plan.trim(),
    total_credits: total,
    remaining_credits: remaining,
    cycle_start: start.toISOString(),
    cycle_end: end.toISOString(),
  };
}

function localDate(value?: string) {
  if (!value) return "";
  const date = new Date(value);
  return Number.isFinite(date.valueOf())
    ? new Date(date.valueOf() - date.getTimezoneOffset() * 60_000).toISOString().slice(0, 16)
    : "";
}

export type QwenCreditViewModel = {
  draft: QwenTokenPlanDraft;
  credits: Awaited<ReturnType<typeof loadQwenTokenPlan>>["credits"];
  balanceError: string;
  error: string;
  busy: boolean;
  loaded: boolean;
  savedSource: QwenTokenPlanConfig["mode"] | "none";
  setDraft: (draft: QwenTokenPlanDraft) => void;
  submit: (refresh?: boolean) => Promise<void>;
  reloadAfterLogin: () => Promise<void>;
};

export function useQwenCreditViewModel(
  id: string,
  onChanged?: () => Promise<void>,
): QwenCreditViewModel {
  const [draft, setDraft] = useState(emptyQwenTokenPlan);
  const [credits, setCredits] = useState<QwenCreditViewModel["credits"]>(null);
  const [balanceError, setBalanceError] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(true);
  const [loaded, setLoaded] = useState(false);
  const [savedSource, setSavedSource] = useState<QwenCreditViewModel["savedSource"]>("none");
  const mounted = useRef(true);
  const operation = useRef(0);
  const onChangedRef = useRef(onChanged);
  onChangedRef.current = onChanged;

  const applyView = useCallback((view: Awaited<ReturnType<typeof loadQwenTokenPlan>>, draftMode: "all" | "mode" | "none") => {
    const plan = view.token_plan;
    if (draftMode === "all") {
      setDraft({
        ...emptyQwenTokenPlan(),
        mode: plan?.mode ?? "none",
        plan: plan?.plan ?? "",
        total: plan?.mode === "personal_manual" ? String(plan.total_credits) : "",
        remaining: plan?.mode === "personal_manual" ? String(plan.remaining_credits ?? 0) : "",
        cycleStart: localDate(plan?.cycle_start),
        cycleEnd: localDate(plan?.cycle_end),
        seatID: plan?.seat_id ?? "",
      });
    } else if (draftMode === "mode") {
      setDraft((current) => ({ ...current, mode: plan?.mode ?? "none" }));
    }
    setCredits(view.credits);
    setBalanceError(view.error);
    setSavedSource(plan?.mode ?? "none");
  }, []);

  useEffect(() => {
    mounted.current = true;
    const current = ++operation.current;
    setBusy(true);
    loadQwenTokenPlan(id).then((view) => {
      if (mounted.current && current === operation.current) {
        applyView(view, "all");
        setLoaded(true);
      }
    }).catch((cause) => {
      if (mounted.current && current === operation.current) {
        setError(cause instanceof Error ? cause.message : "Could not load Token Plan credits");
      }
    }).finally(() => {
      if (mounted.current && current === operation.current) setBusy(false);
    });
    return () => {
      mounted.current = false;
      operation.current += 1;
    };
  }, [applyView, id]);

  const submit = useCallback(async (refresh = false) => {
    const current = ++operation.current;
    setBusy(true);
    setError("");
    try {
      const view = refresh
        ? await refreshQwenTokenPlan(id)
        : await saveQwenTokenPlan(id, qwenTokenPlanConfig(draft));
      if (!mounted.current || current !== operation.current) return;
      applyView(view, "none");
      setDraft((value) => ({ ...value, accessKeyID: "", accessKeySecret: "", securityToken: "" }));
      await onChangedRef.current?.();
    } catch (cause) {
      if (mounted.current && current === operation.current) {
        setError(cause instanceof Error ? cause.message : "Could not update Token Plan credits");
        if (refresh) {
          setCredits(null);
          setBalanceError("Automatic credit refresh failed.");
        }
      }
    } finally {
      if (mounted.current && current === operation.current) setBusy(false);
    }
  }, [applyView, draft, id]);

  const reloadAfterLogin = useCallback(async () => {
    const current = ++operation.current;
    try {
      const view = await loadQwenTokenPlan(id);
      if (!mounted.current || current !== operation.current) return;
      applyView(view, "mode");
      await onChangedRef.current?.();
    } catch (cause) {
      if (mounted.current && current === operation.current) {
        setError(cause instanceof Error ? cause.message : "Could not load Token Plan credits");
      }
    }
  }, [applyView, id]);

  return {
    draft,
    credits,
    balanceError,
    error,
    busy,
    loaded,
    savedSource,
    setDraft,
    submit,
    reloadAfterLogin,
  };
}
