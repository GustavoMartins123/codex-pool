import { useCallback, useEffect, useId, useRef, useState } from "react";
import {
  emptyPolicy,
  loadPolicies,
  previewPolicy,
  savePolicy,
  type Policy,
  type PolicyDraft,
  type PolicyView,
} from "../governance-api";
import { loadModelCatalog } from "../api";
import type { ModelDescriptor } from "../types";
import { notifyPolicySaved, subscribePolicySaved } from "../policy-events";
import { validLimits } from "./PolicyFields";

export type PolicyTarget = "principal" | "client";
export type PolicyBusyState = "" | "load" | "preview" | "save";

export type PolicyEditorViewModel = {
  view: PolicyView | null;
  draft: Policy;
  client: string;
  target: PolicyTarget;
  model: string;
  provider: string;
  account: string;
  tokens: number;
  preview: PolicyView | null;
  busy: PolicyBusyState;
  error: string;
  notice: string;
  externalChange: boolean;
  models: ModelDescriptor[];
  modelsLoading: boolean;
  modelsError: string;
  editorID: string;
  savedPolicy: Policy | undefined;
  valid: boolean;
  validPreview: boolean;
  shown: PolicyView | null;
  reload: (credential?: string, scope?: PolicyTarget) => Promise<void>;
  retryModels: () => void;
  changeDraft: (policy: Policy) => void;
  setClient: (value: string) => void;
  setTarget: (value: PolicyTarget) => void;
  setModel: (value: string) => void;
  setProvider: (value: string) => void;
  setAccount: (value: string) => void;
  setTokens: (value: number) => void;
  previewRequest: () => Promise<void>;
  save: () => Promise<void>;
};

type PolicyEditorViewModelOptions = {
  principalID: string;
  initialClientID: string;
  initialTarget: PolicyTarget;
  onSaved?: () => void;
};

export function usePolicyEditorViewModel({
  principalID,
  initialClientID,
  initialTarget,
  onSaved,
}: PolicyEditorViewModelOptions): PolicyEditorViewModel {
  const [view, setView] = useState<PolicyView | null>(null);
  const [draft, setDraft] = useState<Policy>(emptyPolicy);
  const [client, setClientState] = useState(initialClientID);
  const [target, setTargetState] = useState<PolicyTarget>(initialTarget);
  const [model, setModelState] = useState("");
  const [provider, setProviderState] = useState("");
  const [account, setAccountState] = useState("");
  const [tokens, setTokensState] = useState(0);
  const [preview, setPreview] = useState<PolicyView | null>(null);
  const [busy, setBusy] = useState<PolicyBusyState>("");
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [externalChange, setExternalChange] = useState(false);
  const [models, setModels] = useState<ModelDescriptor[]>([]);
  const [modelsLoading, setModelsLoading] = useState(true);
  const [modelsError, setModelsError] = useState("");
  const [catalogAttempt, setCatalogAttempt] = useState(0);
  const version = useRef(0);
  const editorID = useId();

  const invalidate = useCallback(() => {
    version.current += 1;
    setPreview(null);
    setNotice("");
  }, []);

  const load = useCallback(async (credential = client, scope = target) => {
    const epoch = ++version.current;
    setBusy("load");
    setPreview(null);
    setNotice("");
    setError("");
    setView(null);
    try {
      const result = await loadPolicies(principalID, credential);
      if (epoch !== version.current) return;
      setView(result);
      const selected = result.clients.find((item) => item.id === credential);
      if (scope === "client" && !selected) {
        throw new Error("Selected credential is unavailable. Reload the principal policy.");
      }
      setDraft(scope === "client" ? selected!.policy : result.principal_policy);
      setExternalChange(false);
    } catch (cause) {
      if (epoch === version.current) {
        setError(cause instanceof Error ? cause.message : "Policy load failed");
      }
    } finally {
      if (epoch === version.current) setBusy("");
    }
  }, [client, principalID, target]);

  useEffect(() => {
    void load(initialClientID, initialTarget);
    return () => {
      version.current += 1;
    };
  }, [initialClientID, initialTarget, principalID]);

  const savedPolicy = target === "principal"
    ? view?.principal_policy
    : view?.clients.find((item) => item.id === client)?.policy;
  const latest = useRef({ load, dirty: false, busy });
  latest.current = {
    load,
    dirty: Boolean(savedPolicy && JSON.stringify(draft) !== JSON.stringify(savedPolicy)),
    busy,
  };

  useEffect(() => subscribePolicySaved((event) => {
    if (event.principalID !== principalID || event.editorID === editorID) return;
    if (latest.current.dirty || latest.current.busy === "save") {
      setExternalChange(true);
      setPreview(null);
      setNotice("");
      if (latest.current.busy === "preview") {
        version.current += 1;
        setBusy("");
      }
    } else {
      void latest.current.load();
    }
  }), [editorID, principalID]);

  useEffect(() => {
    const controller = new AbortController();
    setModelsLoading(true);
    setModelsError("");
    loadModelCatalog(controller.signal).then((catalog) => {
      if (!controller.signal.aborted) setModels(catalog.models);
    }).catch((cause) => {
      if (!controller.signal.aborted) {
        setModelsError(cause instanceof Error ? cause.message : "Could not load models");
      }
    }).finally(() => {
      if (!controller.signal.aborted) setModelsLoading(false);
    });
    return () => controller.abort();
  }, [catalogAttempt, principalID]);

  const payload = useCallback((save: boolean): PolicyDraft => ({
    revision: view!.revision,
    target,
    client_id: client,
    policy: draft,
    model: save ? "" : model,
    provider: save ? "" : provider,
    account_id: save ? "" : account,
    tokens: save ? 0 : tokens,
  }), [account, client, draft, model, provider, target, tokens, view]);

  const valid = view !== null
    && !externalChange
    && validLimits(draft.limits)
    && Number.isSafeInteger(draft.priority ?? 0)
    && (draft.priority ?? 0) >= 0
    && (draft.priority ?? 0) <= 100
    && (target !== "client" || client !== "");
  const validPreview = valid && Number.isSafeInteger(tokens) && tokens >= 0;

  const run = useCallback(async (save: boolean) => {
    if (!(save ? valid : validPreview)) return;
    const epoch = ++version.current;
    setBusy(save ? "save" : "preview");
    setError("");
    setNotice("");
    try {
      const result = await (save ? savePolicy : previewPolicy)(principalID, payload(save));
      if (epoch !== version.current) return;
      if (save) {
        setView(result);
        setPreview(null);
        setDraft(target === "principal"
          ? result.principal_policy
          : result.clients.find((item) => item.id === client)!.policy);
        setNotice("Policy saved");
        notifyPolicySaved({ principalID, editorID });
        onSaved?.();
      } else {
        setPreview(result);
      }
    } catch (cause) {
      if (epoch === version.current) {
        setPreview(null);
        setError(cause instanceof Error ? cause.message : "Policy request failed");
      }
    } finally {
      if (epoch === version.current) setBusy("");
    }
  }, [client, editorID, onSaved, payload, principalID, target, valid, validPreview]);

  const changeDraft = useCallback((policy: Policy) => {
    invalidate();
    setDraft(policy);
    if (busy === "preview") setBusy("");
  }, [busy, invalidate]);
  const setClient = useCallback((value: string) => setClientState(value), []);
  const setTarget = useCallback((value: PolicyTarget) => {
    invalidate();
    setTargetState(value);
    setDraft(value === "principal"
      ? view?.principal_policy ?? emptyPolicy()
      : view?.clients.find((item) => item.id === client)?.policy ?? emptyPolicy());
  }, [client, invalidate, view]);
  const setModel = useCallback((value: string) => {
    invalidate();
    setModelState(value);
    if (busy === "preview") setBusy("");
  }, [busy, invalidate]);
  const setProvider = useCallback((value: string) => {
    invalidate();
    setProviderState(value);
    if (busy === "preview") setBusy("");
  }, [busy, invalidate]);
  const setAccount = useCallback((value: string) => {
    invalidate();
    setAccountState(value);
    if (busy === "preview") setBusy("");
  }, [busy, invalidate]);
  const setTokens = useCallback((value: number) => {
    invalidate();
    setTokensState(value);
    if (busy === "preview") setBusy("");
  }, [busy, invalidate]);

  return {
    view,
    draft,
    client,
    target,
    model,
    provider,
    account,
    tokens,
    preview,
    busy,
    error,
    notice,
    externalChange,
    models,
    modelsLoading,
    modelsError,
    editorID,
    savedPolicy,
    valid,
    validPreview,
    shown: preview ?? view,
    reload: load,
    retryModels: () => setCatalogAttempt((attempt) => attempt + 1),
    changeDraft,
    setClient,
    setTarget,
    setModel,
    setProvider,
    setAccount,
    setTokens,
    previewRequest: () => run(false),
    save: () => run(true),
  };
}

