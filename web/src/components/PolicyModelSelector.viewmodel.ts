import { useCallback, useState } from "react";
import type { ModelDescriptor } from "../types";

export type PolicyModelOption = {
  id: string;
  providers: string[];
  terms: string[];
  saved?: boolean;
};

export type PolicyModelSelectorViewModel = {
  query: string;
  provider: string;
  setQuery: (value: string) => void;
  setProvider: (value: string) => void;
  providers: string[];
  filtered: PolicyModelOption[];
  toggle: (id: string, checked: boolean) => void;
  clear: () => void;
};

export function usePolicyModelSelectorViewModel({
  values,
  models,
  includeAliases,
  onChange,
}: {
  values: string[];
  models: ModelDescriptor[];
  includeAliases: boolean;
  onChange: (values: string[]) => void;
}): PolicyModelSelectorViewModel {
  const [query, setQuery] = useState("");
  const [provider, setProvider] = useState("");
  const options = new Map<string, PolicyModelOption>();
  for (const model of models) {
    for (const id of [model.id, ...(includeAliases ? model.aliases ?? [] : [])]) {
      const option = options.get(id) ?? { id, providers: [], terms: [] };
      if (!option.providers.includes(model.provider)) option.providers.push(model.provider);
      option.terms.push(model.name ?? "", model.upstream_id ?? "", ...(model.aliases ?? []));
      options.set(id, option);
    }
  }
  for (const id of values) {
    if (!options.has(id)) options.set(id, { id, providers: [], terms: [], saved: true });
  }
  const providers = [...new Set(models.map((model) => model.provider))].sort();
  const search = query.trim().toLowerCase();
  const filtered = [...options.values()].filter((option) => (
    (!provider || option.providers.includes(provider) || option.saved)
    && [option.id, ...option.terms].some((term) => term.toLowerCase().includes(search))
  )).sort((a, b) => a.id.localeCompare(b.id));
  const toggle = useCallback((id: string, checked: boolean) => {
    onChange(checked ? [...values, id] : values.filter((value) => value !== id));
  }, [onChange, values]);
  const clear = useCallback(() => onChange([]), [onChange]);
  return { query, provider, setQuery, setProvider, providers, filtered, toggle, clear };
}
