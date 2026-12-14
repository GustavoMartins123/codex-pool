import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { loadPolicies, type PolicyView, type Selector } from "../governance-api";
import { subscribePolicySaved } from "../policy-events";

export type SharingPolicyEditor = { client: string; target: "principal" | "client" };
export type SharingPolicyView = { label: string; client: string; view: PolicyView };
export type SharingPolicyBlocker = {
  label: string;
  client: string;
  source: string;
  denied: string[];
  target: "principal" | "client" | null;
};

function allows(selector: Selector, model: string) {
  const normalize = (value: string) => value.trim().toLowerCase().replace(/^antigravity\//, "");
  const matches = (values?: string[]) => values?.some((value) => normalize(value) === "*" || normalize(value) === normalize(model));
  return !matches(selector.deny) && (!selector.allow?.length || matches(selector.allow));
}

export function sourceLabel(source: string) {
  if (source === "global") return "Global policy";
  if (source.startsWith("role:")) return `${source.slice(5)} role policy`;
  if (source.startsWith("principal:")) return "User policy";
  if (source.startsWith("credential:")) return "Credential policy";
  if (source.startsWith("configuration:")) return "Configured credential policy";
  return source;
}

export type SharingPolicyCheckViewModel = {
  views: SharingPolicyView[];
  loading: boolean;
  error: string;
  blockers: SharingPolicyBlocker[];
  editor: SharingPolicyEditor | null;
  recheck: () => void;
  openEditor: (blocker: SharingPolicyBlocker) => void;
  closeEditor: () => void;
};

export function useSharingPolicyCheckViewModel(principalID: string, models: string[]): SharingPolicyCheckViewModel {
  const selectedModels = models;
  const [views, setViews] = useState<SharingPolicyView[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);
  const [editor, setEditor] = useState<SharingPolicyEditor | null>(null);
  const version = useRef(0);

  useEffect(() => subscribePolicySaved((event) => {
    if (event.principalID === principalID) setAttempt((value) => value + 1);
  }), [principalID]);

  useEffect(() => {
    const current = ++version.current;
    setLoading(true);
    setError("");
    setViews([]);
    void (async () => {
      try {
        const principal = await loadPolicies(principalID);
        if (current !== version.current) return;
        const clients = principal.clients.filter((client) => client.status === "active");
        const credentials = await Promise.all(clients.map(async (client) => ({
          label: client.label,
          client: client.id,
          view: await loadPolicies(principalID, client.id),
        })));
        if (current === version.current) setViews([{ label: "User", client: "", view: principal }, ...credentials]);
      } catch (cause) {
        if (current === version.current) setError(cause instanceof Error ? cause.message : "Could not check recipient policies");
      } finally {
        if (current === version.current) setLoading(false);
      }
    })();
    return () => { version.current++; };
  }, [attempt, principalID]);

  const blockers = useMemo(() => views.flatMap(({ label, client, view }) => view.sources.flatMap((source) => {
    if (client && !source.source.startsWith("credential:") && !source.source.startsWith("configuration:")) return [];
    const denied = selectedModels.filter((model) => !allows(source.policy.models, model));
    if (!denied.length) return [];
    const target: SharingPolicyEditor["target"] | null = source.source.startsWith("principal:")
      ? "principal"
      : source.source.startsWith("credential:") ? "client" : null;
    return [{ label, client, source: source.source, denied, target }];
  })), [selectedModels, views]);

  const recheck = useCallback(() => setAttempt((value) => value + 1), []);
  const openEditor = useCallback((blocker: SharingPolicyBlocker) => {
    if (blocker.target) setEditor({ client: blocker.target === "client" ? blocker.client : "", target: blocker.target });
  }, []);
  const closeEditor = useCallback(() => setEditor(null), []);

  return { views, loading, error, blockers, editor, recheck, openEditor, closeEditor };
}
