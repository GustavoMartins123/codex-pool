import type { ModelDescriptor } from "../types";
import { providerDisplay } from "../ui";
import { usePolicyModelSelectorViewModel } from "./PolicyModelSelector.viewmodel";

export function PolicyModelSelector({ label, values, models, loading, includeAliases = true, onChange }: {
  label: "Allowed models" | "Denied models" | "Granted models";
  values: string[];
  models: ModelDescriptor[];
  loading: boolean;
  includeAliases?: boolean;
  onChange: (values: string[]) => void;
}) {
  const { query, provider, setQuery, setProvider, providers, filtered, toggle, clear } =
    usePolicyModelSelectorViewModel({ values, models, includeAliases, onChange });

  return <fieldset className="policy-model-selector" aria-label={label}>
    <legend>{label}</legend>
    <p>{values.length ? `${values.length} selected` : label === "Granted models" ? "Select the models this user may use on this account." : label === "Allowed models" ? "No model allowlist. All models are allowed by this policy." : "No models denied by this policy."}</p>
    <div className="policy-model-filters">
      <label>Search {label.toLowerCase()}<input type="search" value={query} onChange={(event) => setQuery(event.target.value)} placeholder="Model name or alias" /></label>
      <label>Filter {label.toLowerCase()} by provider<select value={provider} onChange={(event) => setProvider(event.target.value)}><option value="">All providers</option>{providers.map((id) => <option key={id} value={id}>{providerDisplay(id).label}</option>)}</select></label>
    </div>
    {loading && <p role="status">Loading models…</p>}
    <div className="policy-model-options">
      {filtered.map((option) => <label key={option.id} className="policy-model-option">
        <input type="checkbox" aria-label={option.id} checked={values.includes(option.id)} onChange={(event) => toggle(option.id, event.target.checked)} />
        <span><strong>{option.id}</strong><small>{option.saved ? "Saved selector" : option.providers.map((id) => providerDisplay(id).label).join(" · ")}</small></span>
      </label>)}
      {!loading && !filtered.length && <p>No models match this filter.</p>}
    </div>
    <button type="button" className="quiet-button" disabled={!values.length} onClick={clear}>Clear {label.toLowerCase()}</button>
  </fieldset>;
}
