import { useCallback, useEffect, useId, useRef, useState, type RefObject } from "react";
import {
  createGrant,
  loadControls,
  loadShareableAccounts,
  loadSharing,
  revokeGrant,
  saveControls,
  setDelegation,
  updateGrant,
  type ControlView,
  type Controls,
  type Grant,
  type Limits,
  type QuotaShare,
  type SharingView,
} from "../governance-api";
import { loadModelCatalog } from "../api";
import type { ConsolePrincipal, ModelDescriptor } from "../types";
import { validLimits } from "./PolicyFields";
import { normalizeQuotaShare, quotaShareProblems } from "./QuotaShareFields";

export type SharingRecipients = { recipients?: ConsolePrincipal[]; recipientID?: string };
export type GovernanceTab = "controls" | "sharing";
export type ShareableAccount = { id: string; provider: string; owner_id: string };

export const activeGrant = (grant: Grant) => !grant.revoked_at && Date.parse(grant.expires_at) > Date.now();

type Operation = { epoch: number; controller: AbortController };
type MutationApply = (() => void) | void;

export type AccountGovernanceViewModel = {
  tab: GovernanceTab;
  control: ControlView | null;
  draft: Controls;
  reason: string;
  sharing: SharingView | null;
  recipient: string;
  editingID: string;
  models: string[];
  catalog: ModelDescriptor[];
  catalogLoading: boolean;
  catalogError: string;
  expires: string;
  budget: Limits;
  quotaShare: QuotaShare;
  grantReason: string;
  armed: string;
  busy: boolean;
  error: string;
  success: string;
  grantHelpID: string;
  grantForm: RefObject<HTMLFormElement | null>;
  recipientGrants: Grant[];
  editingGrant?: Grant;
  grantRequirements: string[];
  shareSupported: boolean;
  share?: QuotaShare;
  grantValid: boolean;
  selectTab: (value: GovernanceTab) => void;
  load: () => Promise<void>;
  retryModels: () => void;
  updateDraft: (patch: Partial<Controls>) => void;
  setReason: (value: string) => void;
  setRecipient: (value: string) => void;
  setEditingID: (value: string) => void;
  setModels: (value: string[]) => void;
  setExpires: (value: string) => void;
  setBudget: (value: Limits) => void;
  setQuotaShare: (value: QuotaShare) => void;
  setGrantReason: (value: string) => void;
  setArmed: (value: string) => void;
  editGrant: (grant: Grant) => void;
  cancelRevoke: () => void;
  saveControlsDraft: () => void;
  updateDelegation: (allowed: boolean) => void;
  submitGrant: () => void;
  revokeGrant: (grant: Grant) => void;
};

type AccountGovernanceViewModelOptions = {
  provider: string;
  id: string;
  sharingOnly: boolean;
  onChanged?: () => Promise<void>;
} & SharingRecipients;

function localExpiry(value: string) {
  const date = new Date(value);
  return new Date(date.getTime() - date.getTimezoneOffset() * 60000).toISOString().slice(0, 19);
}

export function useAccountGovernanceViewModel({
  provider,
  id,
  sharingOnly,
  onChanged,
  recipients,
  recipientID = "",
}: AccountGovernanceViewModelOptions): AccountGovernanceViewModel {
  const [tab, setTab] = useState<GovernanceTab>(sharingOnly ? "sharing" : "controls");
  const [control, setControl] = useState<ControlView | null>(null);
  const [draft, setDraft] = useState<Controls>({ state: "enabled", max_concurrent: 0 });
  const [sharing, setSharing] = useState<SharingView | null>(null);
  const [reason, setReasonState] = useState("");
  const [recipient, setRecipientState] = useState(recipientID);
  const [editingID, setEditingIDState] = useState("");
  const [models, setModelsState] = useState<string[]>([]);
  const [catalog, setCatalog] = useState<ModelDescriptor[]>([]);
  const [catalogLoading, setCatalogLoading] = useState(false);
  const [catalogError, setCatalogError] = useState("");
  const [catalogAttempt, setCatalogAttempt] = useState(0);
  const [expires, setExpiresState] = useState("");
  const [budget, setBudgetState] = useState<Limits>({ daily_requests: 100 });
  const [quotaShare, setQuotaShareState] = useState<QuotaShare>({});
  const [grantReason, setGrantReasonState] = useState("");
  const [armed, setArmed] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [success, setSuccess] = useState("");
  const version = useRef(0);
  const activeOperation = useRef<Operation | null>(null);
  const catalogOperation = useRef<AbortController | null>(null);
  const grantAttempt = useRef<{ payload: string; id: string } | null>(null);
  const mounted = useRef(true);
  const onChangedRef = useRef(onChanged);
  const grantHelpID = useId();
  const grantForm = useRef<HTMLFormElement>(null);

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
      catalogOperation.current?.abort();
    };
  }, [cancelOperation]);

  const load = useCallback(async () => {
    const operation = beginOperation();
    setBusy(true);
    setError("");
    setSuccess("");
    setControl(null);
    setSharing(null);
    try {
      if (tab === "controls") {
        const result = await loadControls(provider, id);
        if (isCurrent(operation)) {
          setControl(result);
          setDraft(result.controls);
        }
      } else {
        const result = await loadSharing(provider, id);
        if (isCurrent(operation)) setSharing(result);
      }
    } catch (cause) {
      if (isCurrent(operation)) setError(cause instanceof Error ? cause.message : "Account load failed");
    } finally {
      if (isCurrent(operation)) setBusy(false);
    }
  }, [beginOperation, id, isCurrent, provider, tab]);

  useEffect(() => {
    void load();
    return cancelOperation;
  }, [cancelOperation, load]);

  useEffect(() => {
    if (tab !== "sharing") return;
    const controller = new AbortController();
    catalogOperation.current?.abort();
    catalogOperation.current = controller;
    setCatalogLoading(true);
    setCatalogError("");
    setCatalog([]);
    loadModelCatalog(controller.signal).then((value) => {
      if (!controller.signal.aborted) setCatalog(value.models.filter((model) => model.provider === provider));
    }).catch((cause) => {
      if (!controller.signal.aborted) setCatalogError(cause instanceof Error ? cause.message : "Could not load models");
    }).finally(() => {
      if (!controller.signal.aborted) setCatalogLoading(false);
    });
    return () => controller.abort();
  }, [catalogAttempt, id, provider, tab]);

  const recipientGrants = sharing?.grants.filter((grant) => grant.recipient_id === recipient.trim() && activeGrant(grant)) ?? [];
  const editingGrant = recipientGrants.find((grant) => grant.id === editingID) ?? recipientGrants[0];

  const restoreGrant = useCallback((grant?: Grant) => {
    setModelsState(grant ? [...grant.models] : []);
    setBudgetState(grant ? { ...grant.budget } : { daily_requests: 100 });
    setQuotaShareState(grant?.quota_share ? JSON.parse(JSON.stringify(grant.quota_share)) as QuotaShare : {});
    setExpiresState(grant ? localExpiry(grant.expires_at) : "");
    setGrantReasonState(grant?.reason ?? "");
    grantAttempt.current = null;
  }, []);

  const editGrant = useCallback((grant: Grant) => {
    setRecipientState(grant.recipient_id);
    setEditingIDState(grant.id);
    restoreGrant(grant);
    setError("");
    setSuccess("");
    setArmed("");
    grantForm.current?.focus({ preventScroll: true });
    grantForm.current?.scrollIntoView?.({ block: "start" });
  }, [restoreGrant]);

  useEffect(() => {
    if (!sharing) return;
    restoreGrant(editingGrant);
  }, [editingGrant?.id, recipient, restoreGrant, sharing]);

  const mutate = useCallback(async (operationFn: () => Promise<MutationApply>, message: string) => {
    const operation = beginOperation();
    setBusy(true);
    setError("");
    setSuccess("");
    try {
      const apply = await operationFn();
      if (!isCurrent(operation)) return;
      apply?.();
      setSuccess(message);
      if (onChangedRef.current) await onChangedRef.current();
    } catch (cause) {
      if (isCurrent(operation)) setError(cause instanceof Error ? cause.message : "Account update failed");
    } finally {
      if (isCurrent(operation)) setBusy(false);
    }
  }, [beginOperation, isCurrent]);

  const updateDraft = useCallback((patch: Partial<Controls>) => {
    setDraft((current) => ({ ...current, ...patch }));
  }, []);
  const setReason = useCallback((value: string) => setReasonState(value), []);
  const setRecipient = useCallback((value: string) => setRecipientState(value), []);
  const setEditingID = useCallback((value: string) => setEditingIDState(value), []);
  const setModels = useCallback((value: string[]) => setModelsState(value), []);
  const setExpires = useCallback((value: string) => setExpiresState(value), []);
  const setBudget = useCallback((value: Limits) => setBudgetState(value), []);
  const setQuotaShare = useCallback((value: QuotaShare) => setQuotaShareState(value), []);
  const setGrantReason = useCallback((value: string) => setGrantReasonState(value), []);
  const selectTab = useCallback((value: GovernanceTab) => setTab(value), []);
  const retryModels = useCallback(() => setCatalogAttempt((value) => value + 1), []);
  const cancelRevoke = useCallback(() => setArmed(""), []);

  const saveControlsDraft = useCallback(() => {
    if (!control) return;
    void mutate(async () => {
      const result = await saveControls(provider, id, control.revision, draft, reason);
      return () => {
        setControl(result);
        setDraft(result.controls);
        setReasonState("");
      };
    }, "Account controls saved");
  }, [control, draft, id, mutate, provider, reason]);

  const updateDelegation = useCallback((allowed: boolean) => {
    if (!sharing) return;
    void mutate(async () => {
      const result = await setDelegation(provider, id, sharing.revision, allowed);
      return () => setSharing(result);
    }, "Delegation consent updated");
  }, [id, mutate, provider, sharing]);

  const shareSupported = sharing?.quota_share_supported === true;
  const share = shareSupported ? normalizeQuotaShare(quotaShare) : undefined;
  const grantRequirements: string[] = [];
  if (!recipient.trim()) grantRequirements.push(recipients ? "Select a recipient user." : "Enter a recipient principal ID.");
  else if (recipients && !recipients.some((item) => item.id === recipient && item.status === "active" && (!item.expires_at || Date.parse(item.expires_at) > Date.now()))) grantRequirements.push("Select an active recipient user.");
  if (!models.length) grantRequirements.push("Select at least one granted model.");
  if (!Number.isFinite(Date.parse(expires)) || Date.parse(expires) <= Date.now()) grantRequirements.push("Set Expires at to a future date and time.");
  if (!grantReason.trim()) grantRequirements.push("Enter a grant reason.");
  if (!Object.values(budget).every((value) => Number.isSafeInteger(value) && value >= 0)) grantRequirements.push("Use nonnegative whole numbers for all budget limits.");
  if ((Number(budget.daily_tokens) > 0 || Number(budget.monthly_tokens) > 0) && !(Number(budget.token_reservation) > 0)) grantRequirements.push("Set a positive token reservation for the token budget.");
  if (shareSupported) grantRequirements.push(...quotaShareProblems(quotaShare));
  if (!share && ![budget.daily_requests, budget.monthly_requests, budget.daily_tokens, budget.monthly_tokens].some((value) => Number(value) > 0)) grantRequirements.push(shareSupported ? "Set a positive daily or monthly request or token budget, or a quota share." : "Set a positive daily or monthly request or token budget.");
  const grantValid = sharing !== null && grantRequirements.length === 0 && validLimits(budget);

  const submitGrant = useCallback(() => {
    if (!sharing || !grantValid) return;
    const value = { revision: sharing.revision, recipient_id: recipient.trim(), models, budget, quota_share: share, expires_at: new Date(expires).toISOString(), reason: grantReason.trim() };
    if (editingGrant) {
      void mutate(async () => {
        const result = await updateGrant(provider, id, { ...value, id: editingGrant.id, grant_revision: editingGrant.revision });
        return () => setSharing(result);
      }, "Account access updated");
      return;
    }
    const payload = JSON.stringify(value);
    if (grantAttempt.current?.payload !== payload) grantAttempt.current = { payload, id: crypto.randomUUID() };
    const grantID = grantAttempt.current.id;
    void mutate(async () => {
      const result = await createGrant(provider, id, { ...value, id: grantID });
      return () => {
        setSharing(result);
        grantAttempt.current = null;
        setRecipientState("");
        setModelsState([]);
        setQuotaShareState({});
        setExpiresState("");
        setGrantReasonState("");
      };
    }, "Account grant created");
  }, [budget, editingGrant, expires, grantReason, grantValid, id, models, mutate, provider, recipient, share, sharing]);

  const revokeGrantFromAccount = useCallback((grant: Grant) => {
    void mutate(async () => {
      await revokeGrant(grant.id, grant.revision);
      const result = await loadSharing(provider, id);
      return () => {
        setSharing(result);
        setArmed("");
      };
    }, "Grant revoked; new requests are blocked");
  }, [id, mutate, provider]);

  return {
    tab,
    control,
    draft,
    reason,
    sharing,
    recipient,
    editingID,
    models,
    catalog,
    catalogLoading,
    catalogError,
    expires,
    budget,
    quotaShare,
    grantReason,
    armed,
    busy,
    error,
    success,
    grantHelpID,
    grantForm,
    recipientGrants,
    editingGrant,
    grantRequirements,
    shareSupported,
    share,
    grantValid,
    selectTab,
    load,
    retryModels,
    updateDraft,
    setReason,
    setRecipient,
    setEditingID,
    setModels,
    setExpires,
    setBudget,
    setQuotaShare,
    setGrantReason,
    setArmed,
    editGrant,
    cancelRevoke,
    saveControlsDraft,
    updateDelegation,
    submitGrant,
    revokeGrant: revokeGrantFromAccount,
  };
}

export function useAccountGovernancePanelViewModel() {
  const [open, setOpen] = useState(false);
  const toggle = useCallback(() => setOpen((value) => !value), []);
  return { open, toggle };
}

export type OperatorSharingViewModel = {
  accounts: ShareableAccount[];
  selected: string;
  open: boolean;
  error: string;
  account?: ShareableAccount;
  toggle: () => void;
  setSelected: (value: string) => void;
};

export function useOperatorSharingViewModel(): OperatorSharingViewModel {
  const [accounts, setAccounts] = useState<ShareableAccount[]>([]);
  const [selected, setSelectedState] = useState("");
  const [open, setOpen] = useState(false);
  const [error, setError] = useState("");
  const version = useRef(0);
  const mounted = useRef(true);
  const operation = useRef<AbortController | null>(null);

  const toggle = useCallback(() => setOpen((value) => !value), []);
  const setSelected = useCallback((value: string) => setSelectedState(value), []);

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      operation.current?.abort();
      version.current += 1;
    };
  }, []);

  useEffect(() => {
    if (!open) return;
    operation.current?.abort();
    const controller = new AbortController();
    const epoch = ++version.current;
    operation.current = controller;
    loadShareableAccounts().then((value) => {
      if (mounted.current && !controller.signal.aborted && version.current === epoch) {
        setAccounts(value);
        setError("");
      }
    }).catch((cause) => {
      if (mounted.current && !controller.signal.aborted && version.current === epoch) setError(cause instanceof Error ? cause.message : "Sharing unavailable");
    });
    return () => controller.abort();
  }, [open]);

  const account = accounts.find((item) => `${item.provider}:${item.id}` === selected);
  return { accounts, selected, open, error, account, toggle, setSelected };
}
