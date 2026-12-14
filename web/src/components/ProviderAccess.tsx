import type { Policy } from "../governance-api";
import { accessProviders, useProviderAccessViewModel } from "./ProviderAccess.viewmodel";
export { accessProviders } from "./ProviderAccess.viewmodel";

export function ProviderAccess({ value, onChange }: { value: Policy["providers"]; onChange: (value: Policy["providers"]) => void }) {
  const { denied, selected, status, allowAll, blockAll, toggleProvider } = useProviderAccessViewModel({ value, onChange });
  return <fieldset className="provider-access"><legend>Provider access</legend>
    <p>Choose which providers this user can use. Account owners must also share the accounts and models. Other policy restrictions still apply.</p>
    <div className="row-actions">
      <button type="button" className="quiet-button" onClick={allowAll}>Allow all providers</button>
      <button type="button" className="quiet-button" onClick={blockAll}>Block all providers</button>
    </div>
    <div className="provider-access-options">{accessProviders.map(provider => <label key={provider}>
      <input type="checkbox" checked={selected(provider)} onChange={() => toggleProvider(provider)} />{provider === "codex" ? "Codex" : provider === "claude" ? "Claude" : provider.replaceAll("_", " ")}
    </label>)}</div>
    <small>{status}</small>
  </fieldset>;
}
