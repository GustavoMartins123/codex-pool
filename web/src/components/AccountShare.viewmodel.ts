import { useCallback, useEffect, useRef, useState } from "react";
import {
  createGrant,
  loadSharedWithMe,
  loadSharing,
  loadSharingPeople,
  revokeGrant,
  updateGrant,
  type Grant,
  type QuotaShare,
  type SharedWithMe,
  type SharingPerson,
  type SharingView,
} from "../governance-api";

export const DAY = 24 * 60 * 60 * 1000;
export const durations = [
  { label: "1 week", days: 7 },
  { label: "1 month", days: 30 },
  { label: "3 months", days: 90 },
  { label: "6 months", days: 180 },
  { label: "1 year", days: 364 },
] as const;
export const SLIDER_MIN = 5;
export const SLIDER_STEP = 5;

export const formatPercent = (value: number) => `${value.toLocaleString(undefined, { maximumFractionDigits: 1 })}%`;

export function shareSummary(share?: QuotaShare): string {
  if (!share) return "Shared with a request budget";
  const parts = [];
  if (Number(share.weekly_percent) > 0) parts.push(`${formatPercent(Number(share.weekly_percent))} of the weekly quota`);
  if (Number(share.five_hour_percent) > 0) parts.push(`${formatPercent(Number(share.five_hour_percent))} of each 5-hour window`);
  return parts.length ? `Up to ${parts.join(" and ")}` : "Per-machine limits only";
}

const liveGrant = (grant: Grant) => !grant.revoked_at && Date.parse(grant.expires_at) > Date.now();

function reservedByOthers(sharing: SharingView, key: "weekly_percent" | "five_hour_percent", except?: string): number {
  return sharing.grants
    .filter((grant) => liveGrant(grant) && grant.id !== except)
    .reduce((total, grant) => total + (Number(grant.quota_share?.[key]) || 0), 0);
}

const roundDown = (value: number) => Math.max(0, Math.floor(value / SLIDER_STEP) * SLIDER_STEP);

export type AccountShareDraft = {
  recipient: string;
  weekly: number;
  fiveHourOn: boolean;
  fiveHour: number;
  days: number;
};

export type AccountShareEditing = Grant | "new" | null;

export type AccountShareViewModel = {
  sharing: SharingView | null;
  people: SharingPerson[] | null;
  editing: AccountShareEditing;
  draft: AccountShareDraft;
  armed: string;
  busy: boolean;
  error: string;
  notice: string;
  live: Grant[];
  nameOf: (recipient: string) => string;
  available: SharingPerson[];
  weeklyMax: number;
  fiveHourMax: number;
  name: string;
  ownerKeeps: number;
  problems: string[];
  load: () => Promise<void>;
  open: (grant?: Grant) => void;
  updateDraft: (patch: Partial<AccountShareDraft>) => void;
  save: () => Promise<void>;
  stopSharing: (grant: Grant) => Promise<void>;
  cancelEditing: () => void;
  setArmed: (value: string) => void;
};

type AccountShareViewModelOptions = {
  provider: string;
  id: string;
  onChanged?: () => Promise<void>;
};

type Operation = { epoch: number; controller: AbortController };

export function useAccountShareViewModel({ provider, id, onChanged }: AccountShareViewModelOptions): AccountShareViewModel {
  const [sharing, setSharing] = useState<SharingView | null>(null);
  const [people, setPeople] = useState<SharingPerson[] | null>(null);
  const [editing, setEditing] = useState<AccountShareEditing>(null);
  const [draft, setDraft] = useState<AccountShareDraft>({ recipient: "", weekly: 50, fiveHourOn: false, fiveHour: 50, days: 90 });
  const [armed, setArmed] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const attempt = useRef<{ payload: string; id: string } | null>(null);
  const version = useRef(0);
  const activeOperation = useRef<Operation | null>(null);
  const mounted = useRef(true);
  const onChangedRef = useRef(onChanged);

  onChangedRef.current = onChanged;

  const beginOperation = useCallback((): Operation => {
    activeOperation.current?.controller.abort();
    const operation = { epoch: ++version.current, controller: new AbortController() };
    activeOperation.current = operation;
    return operation;
  }, []);

  const isCurrent = useCallback((operation: Operation) => (
    mounted.current && version.current === operation.epoch && !operation.controller.signal.aborted
  ), []);

  const cancelOperation = useCallback(() => {
    activeOperation.current?.controller.abort();
    activeOperation.current = null;
    version.current += 1;
  }, []);

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      cancelOperation();
    };
  }, [cancelOperation]);

  const load = useCallback(async () => {
    const operation = beginOperation();
    setError("");
    try {
      const [view, list] = await Promise.all([loadSharing(provider, id), loadSharingPeople()]);
      if (isCurrent(operation)) {
        setSharing(view);
        setPeople(list);
      }
    } catch (cause) {
      if (isCurrent(operation)) setError(cause instanceof Error ? cause.message : "Sharing unavailable");
    }
  }, [beginOperation, id, isCurrent, provider]);

  useEffect(() => {
    void load();
    return cancelOperation;
  }, [cancelOperation, load]);

  const live = sharing?.grants.filter(liveGrant) ?? [];
  const nameOf = useCallback((recipient: string) => (
    sharing?.recipient_names?.[recipient] || people?.find((person) => person.id === recipient)?.name || recipient
  ), [people, sharing]);
  const taken = new Set(live.map((grant) => grant.recipient_id));
  const available = (people ?? []).filter((person) => !taken.has(person.id));
  const exceptID = editing && editing !== "new" ? editing.id : undefined;
  const weeklyMax = sharing ? roundDown(100 - reservedByOthers(sharing, "weekly_percent", exceptID)) : 0;
  const fiveHourMax = sharing ? roundDown(100 - reservedByOthers(sharing, "five_hour_percent", exceptID)) : 0;
  const name = editing && editing !== "new" ? nameOf(editing.recipient_id) : available.find((person) => person.id === draft.recipient)?.name || "They";

  const open = useCallback((grant?: Grant) => {
    if (!sharing) return;
    setError("");
    setNotice("");
    setArmed("");
    attempt.current = null;
    if (grant) {
      const share = grant.quota_share ?? {};
      setDraft({
        recipient: grant.recipient_id,
        weekly: Number(share.weekly_percent) || Math.min(50, weeklyMax),
        fiveHourOn: Number(share.five_hour_percent) > 0,
        fiveHour: Number(share.five_hour_percent) || 50,
        days: 0,
      });
      setEditing(grant);
    } else {
      setDraft({
        recipient: "",
        weekly: Math.max(SLIDER_MIN, Math.min(50, roundDown(100 - reservedByOthers(sharing, "weekly_percent")))),
        fiveHourOn: false,
        fiveHour: 50,
        days: 90,
      });
      setEditing("new");
    }
  }, [sharing, weeklyMax]);

  const updateDraft = useCallback((patch: Partial<AccountShareDraft>) => {
    setDraft((current) => ({ ...current, ...patch }));
  }, []);

  const mutate = useCallback(async (operationFn: () => Promise<SharingView | void>, message: string) => {
    const operation = beginOperation();
    setBusy(true);
    setError("");
    setNotice("");
    try {
      const view = await operationFn();
      if (!isCurrent(operation)) return;
      const next = view ?? await loadSharing(provider, id);
      if (!isCurrent(operation)) return;
      setSharing(next);
      setNotice(message);
      setEditing(null);
      setArmed("");
      if (onChangedRef.current) await onChangedRef.current();
    } catch (cause) {
      if (isCurrent(operation)) setError(cause instanceof Error ? cause.message : "Sharing update failed");
    } finally {
      if (isCurrent(operation)) setBusy(false);
    }
  }, [beginOperation, id, isCurrent, provider]);

  const save = useCallback(async () => {
    if (!sharing || !editing) return;
    const quota_share: QuotaShare = {
      ...(editing !== "new" ? { clients: editing.quota_share?.clients } : {}),
      weekly_percent: draft.weekly,
      ...(draft.fiveHourOn ? { five_hour_percent: draft.fiveHour } : {}),
    };
    if (!quota_share.clients || Object.keys(quota_share.clients).length === 0) delete quota_share.clients;
    const reason = `Shares ${shareSummary(quota_share).replace(/^Up to /, "up to ")}`.slice(0, 240);
    if (editing !== "new") {
      const expires = draft.days > 0 ? new Date(Date.now() + draft.days * DAY).toISOString() : editing.expires_at;
      await mutate(() => updateGrant(provider, id, {
        revision: sharing.revision,
        id: editing.id,
        grant_revision: editing.revision,
        recipient_id: editing.recipient_id,
        models: editing.models,
        budget: editing.budget,
        quota_share,
        expires_at: expires,
        reason,
      }), `Limit for ${nameOf(editing.recipient_id)} saved`);
      return;
    }
    const value = {
      revision: sharing.revision,
      recipient_id: draft.recipient,
      models: ["*"],
      budget: {},
      quota_share,
      expires_at: new Date(Date.now() + draft.days * DAY).toISOString(),
      reason,
    };
    const payload = JSON.stringify({ ...value, expires_at: draft.days });
    if (attempt.current?.payload !== payload) attempt.current = { payload, id: crypto.randomUUID() };
    await mutate(() => createGrant(provider, id, { ...value, id: attempt.current!.id }), `Account shared with ${name}`);
  }, [draft, editing, id, mutate, name, nameOf, provider, sharing]);

  const stopSharing = useCallback(async (grant: Grant) => {
    await mutate(() => revokeGrant(grant.id, grant.revision), `Stopped sharing with ${nameOf(grant.recipient_id)}`);
  }, [mutate, nameOf]);

  const cancelEditing = useCallback(() => {
    setEditing(null);
    setError("");
  }, []);

  const ownerKeeps = sharing
    ? Math.max(0, 100 - reservedByOthers(sharing, "weekly_percent", exceptID) - draft.weekly)
    : 0;
  const problems: string[] = [];
  if (editing === "new" && !draft.recipient) problems.push("Choose who to share with.");
  if (weeklyMax < SLIDER_MIN) problems.push("Other shares already reserve the whole week. Lower one of them first.");
  else if (draft.weekly > weeklyMax) problems.push(`Other shares already reserve part of the week; choose at most ${formatPercent(weeklyMax)}.`);
  if (draft.fiveHourOn && fiveHourMax < SLIDER_MIN) problems.push("Other shares already reserve every 5-hour window. Lower one of them first.");
  else if (draft.fiveHourOn && draft.fiveHour > fiveHourMax) problems.push(`Other shares already reserve part of the 5-hour window; choose at most ${formatPercent(fiveHourMax)}.`);

  return {
    sharing,
    people,
    editing,
    draft,
    armed,
    busy,
    error,
    notice,
    live,
    nameOf,
    available,
    weeklyMax,
    fiveHourMax,
    name,
    ownerKeeps,
    problems,
    load,
    open,
    updateDraft,
    save,
    stopSharing,
    cancelEditing,
    setArmed,
  };
}

export type SharedWithMeViewModel = {
  shared: SharedWithMe[] | null;
  error: string;
};

export function useSharedWithMeViewModel(): SharedWithMeViewModel {
  const [shared, setShared] = useState<SharedWithMe[] | null>(null);
  const [error, setError] = useState("");
  const mounted = useRef(true);
  const version = useRef(0);
  const activeOperation = useRef<Operation | null>(null);

  const load = useCallback(async () => {
    activeOperation.current?.controller.abort();
    const operation = { epoch: ++version.current, controller: new AbortController() };
    activeOperation.current = operation;
    try {
      const value = await loadSharedWithMe();
      if (mounted.current && version.current === operation.epoch && !operation.controller.signal.aborted) setShared(value);
    } catch (cause) {
      if (mounted.current && version.current === operation.epoch && !operation.controller.signal.aborted) setError(cause instanceof Error ? cause.message : "Shared accounts unavailable");
    }
  }, []);

  useEffect(() => {
    mounted.current = true;
    void load();
    return () => {
      mounted.current = false;
      activeOperation.current?.controller.abort();
      version.current += 1;
    };
  }, [load]);

  return { shared, error };
}
