import { useState } from "react";
import { PolicyFields } from "./PolicyFields";
import { usePolicyEditorViewModel, type PolicyTarget } from "./PolicyEditor.viewmodel";

export function PolicyEditor({ principalID }: { principalID: string }) {
  const [open, setOpen] = useState(false);
  return <section className="governance-panel"><button className="quiet-button" aria-expanded={open} onClick={() => setOpen(!open)}>Effective policy</button>{open && <PolicyEditorForm key={principalID} principalID={principalID} />}</section>;
}

export function PolicyEditorForm({ principalID, initialClientID = "", initialTarget = "principal", onSaved }: { principalID: string; initialClientID?: string; initialTarget?: PolicyTarget; onSaved?: () => void }) {
  const {
    view, draft, client, target, model, provider, account, tokens, preview, busy,
    error, notice, externalChange, models, modelsLoading, modelsError, valid,
    validPreview, shown, reload, retryModels, changeDraft, setClient, setTarget,
    setModel, setProvider, setAccount, setTokens, previewRequest, save,
  } = usePolicyEditorViewModel({ principalID, initialClientID, initialTarget, onSaved });

  return <div className="governance-form">
    {error && <p role="alert" className="access-error">{error}</p>}
    {externalChange && <p role="alert">This policy was saved in another editor. Your unsaved changes are preserved. Use Reload policy to review the current saved values before saving.</p>}
    <button className="quiet-button" disabled={Boolean(busy)} onClick={() => void reload()}>Reload policy</button>
    {!view ? <p>{busy === "load" ? "Loading policy..." : "Policy unavailable."}</p> : <>
      <p>Revision {view.revision}. Restrictions from every source apply together.</p>
      <p>Editing the saved {target === "principal" ? "user" : "credential"} policy. Models selected in account sharing are saved separately.</p>
      <div className="governance-fields"><label>Edit scope<select disabled={Boolean(busy)} value={target} onChange={(event) => setTarget(event.target.value as PolicyTarget)}><option value="principal">Principal</option><option value="client" disabled={!client}>Credential</option></select></label><label>{target === "client" ? "Credential to edit" : "Credential for preview"}<select value={client} disabled={Boolean(busy)} onChange={(event) => { const credential = event.target.value; const scope = credential ? target : "principal"; setClient(credential); setTarget(scope); void reload(credential, scope); }}><option value="">Principal only</option>{view.clients.map((item) => <option key={item.id} value={item.id}>{item.label} ({item.status})</option>)}</select></label></div>
      {modelsError && <div><p role="alert">Could not load the model catalog: {modelsError}. Saved selections are preserved.</p><button type="button" className="quiet-button" disabled={busy === "save"} onClick={retryModels}>Retry models</button></div>}
      <PolicyFields value={draft} onChange={changeDraft} disabled={busy === "save" || busy === "load"} models={models} modelsLoading={modelsLoading} />
      <label>Sample account ID (optional)<input disabled={busy === "save"} value={account} onChange={(event) => setAccount(event.target.value)} /></label>
      {!valid && !externalChange && <p role="alert">Use nonnegative integers. Token budgets require a reservation.</p>}
      {!validPreview && valid && <p role="alert">Estimated tokens must be a nonnegative integer.</p>}
      <fieldset disabled={busy === "save"}><legend>Preview a request</legend><div className="governance-fields"><label>Sample model<input value={model} onChange={(event) => setModel(event.target.value)} /></label><label>Sample provider<input value={provider} onChange={(event) => setProvider(event.target.value)} /></label><label>Estimated tokens<input type="number" min="0" step="1" value={tokens} onChange={(event) => setTokens(event.target.valueAsNumber)} /></label></div></fieldset>
      <div className="row-actions"><button disabled={!validPreview || Boolean(busy)} onClick={() => void previewRequest()}>Preview policy</button><button className="gold-button" disabled={!valid || Boolean(busy)} onClick={() => void save()}>{busy === "save" ? "Saving…" : "Save policy"}</button></div>
      {notice && <p role="status">{notice}</p>}
      {preview && <p role="status">{preview.allowed ? "Sample request allowed" : "Sample request denied"}{preview.reasons.length > 0 && `: ${preview.reasons.join("; ")}`}</p>}
      {shown && <><details><summary>Effective restrictions</summary><pre>{JSON.stringify(shown.effective, null, 2)}</pre></details><details><summary>Policy sources</summary>{shown.sources.map((source) => <div key={source.source}><strong>{source.source}</strong><pre>{JSON.stringify(source.policy, null, 2)}</pre></div>)}</details><div aria-label="Policy budget usage">{shown.usage.map((usage) => <p key={usage.scope}>{usage.scope}: {usage.inflight} in flight; today {usage.day.requests} requests, {usage.day.tokens} tokens, {usage.day.reserved_tokens ?? 0} reserved; month {usage.month.requests} requests, {usage.month.tokens} tokens, {usage.month.reserved_tokens ?? 0} reserved.</p>)}</div></>}
    </>}
  </div>;
}
