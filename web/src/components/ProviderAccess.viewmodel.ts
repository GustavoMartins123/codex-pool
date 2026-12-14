import { useCallback, useMemo } from "react";
import type { Policy } from "../governance-api";

export const accessProviders = ["codex", "claude", "gemini", "antigravity", "kimi", "minimax", "zai", "xiaomi", "grok", "adverserial", "opencode_go", "qwen", "aistudio"];

export type ProviderAccessViewModel = {
  denied: string[];
  selected: (provider: string) => boolean;
  status: string;
  allowAll: () => void;
  blockAll: () => void;
  toggleProvider: (provider: string) => void;
};

export function useProviderAccessViewModel({ value, onChange }: { value: Policy["providers"]; onChange: (value: Policy["providers"]) => void }): ProviderAccessViewModel {
  const denied = value.deny ?? [];
  const allowed = value.allow ?? [];
  const all = !denied.includes("*") && (allowed.length === 0 || allowed.includes("*"));
  const selected = useCallback((provider: string) => !denied.includes("*") && !denied.includes(provider) && (all || allowed.includes(provider)), [all, allowed, denied]);
  const allowAll = useCallback(() => onChange({ allow: ["*"], deny: [] }), [onChange]);
  const blockAll = useCallback(() => onChange({ allow: [], deny: ["*"] }), [onChange]);
  const toggleProvider = useCallback((provider: string) => {
    const next = accessProviders.filter((item) => item === provider ? !selected(item) : selected(item));
    onChange(next.length ? { allow: next, deny: denied.filter((item) => item !== "*" && item !== provider) } : { allow: [], deny: ["*"] });
  }, [denied, onChange, selected]);
  const status = useMemo(() => denied.includes("*") ? "No providers allowed." : all && denied.length === 0 ? "All providers allowed." : "Only checked providers are allowed. Save the policy to apply changes.", [all, denied]);
  return { denied, selected, status, allowAll, blockAll, toggleProvider };
}
