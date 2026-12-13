import { type Controls } from "../governance-api";
import { BudgetFields } from "./PolicyFields";
import { PolicyModelSelector } from "./PolicyModelSelector";
import { SharingPolicyCheck } from "./SharingPolicyCheck";
import { QuotaShareFields, QuotaShareUsageList } from "./QuotaShareFields";
import { activeGrant, useAccountGovernancePanelViewModel, useAccountGovernanceViewModel, useOperatorSharingViewModel, type SharingRecipients } from "./AccountGovernance.viewmodel";
export function AccountGovernance({ provider, id, sharingOnly = false, onChanged }: { provider: string; id: string; sharingOnly?: boolean; onChanged?: () => Promise<void> }) {
  const { open, toggle } = useAccountGovernancePanelViewModel();
  return <section className="governance-panel"><button className="quiet-button" aria-expanded={open} onClick={toggle}>{sharingOnly ? "Manage sharing" : "Controls and sharing"}</button>{open && <AccountGovernanceForm key={provider + ":" + id} provider={provider} id={id} sharingOnly={sharingOnly} onChanged={onChanged} />}</section>;
}
export function AccountGovernanceForm({ provider, id, sharingOnly = false, onChanged, recipients, recipientID = "" }: { provider: string; id: string; sharingOnly?: boolean; onChanged?: () => Promise<void> } & SharingRecipients) {
  const {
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
    revokeGrant,
  } = useAccountGovernanceViewModel({ provider, id, sharingOnly, onChanged, recipients, recipientID });  return <div className="governance-form">
    {!sharingOnly && <div className="row-actions"><button disabled={busy} aria-pressed={tab === "controls"} onClick={() => selectTab("controls")}>Account controls</button><button disabled={busy} aria-pressed={tab === "sharing"} onClick={() => selectTab("sharing")}>Sharing</button></div>}
    {error && <p role="alert" className="access-error">{error}</p>}{success && <p role="status">{success}</p>}
    <button className="quiet-button" disabled={busy} onClick={() => void load()}>Reload account settings</button>
    {busy && !control && !sharing && <p>Loading account settings...</p>}
    {tab === "controls" && control && <form onSubmit={(event) => { event.preventDefault(); saveControlsDraft(); }}><p>Revision {control.revision}; {control.inflight} active requests.</p><fieldset disabled={busy}><legend>Persistent account controls</legend><div className="governance-fields"><label>Account mode<select value={draft.state} onChange={(event) => updateDraft({ state: event.target.value as Controls["state"] })}><option value="enabled">Enabled</option><option value="disabled">Disabled</option><option value="maintenance">Maintenance</option><option value="draining">Draining</option></select></label><label>Account concurrency<input type="number" min="0" max="10000" step="1" value={draft.max_concurrent} onChange={(event) => updateDraft({ max_concurrent: event.target.valueAsNumber })} /></label><label>Change reason<input required maxLength={240} value={reason} onChange={(event) => setReason(event.target.value)} /></label></div><p>Draining keeps existing conversation pins. Maintenance and disabled block new requests. Zero concurrency means unlimited.</p><button className="gold-button" disabled={!reason.trim() || !Number.isSafeInteger(draft.max_concurrent) || draft.max_concurrent < 0 || draft.max_concurrent > 10000}>Save account controls</button></fieldset></form>}
    {tab === "sharing" && sharing && <><p>Revision {sharing.revision}. Sharing never transfers credentials or ownership.</p>{sharing.owner && <label className="governance-consent"><input type="checkbox" checked={sharing.operator_may_delegate} disabled={busy} onChange={(event) => updateDelegation(event.target.checked)} />Allow operators to create grants for this account</label>}
      {editingGrant && <aside aria-label="Current account access"><p>Editing saved account access. Saving replaces this grant's models, limits and expiry; accumulated usage is preserved.</p><p>Current shared models: {editingGrant.models.join(", ")}. Expires {new Date(editingGrant.expires_at).toLocaleString()}.</p></aside>}
      {recipients && recipient.trim() && <SharingPolicyCheck key={recipient.trim()} principalID={recipient.trim()} models={models} disabled={busy} />}
      {recipientGrants.length > 1 && <label>Existing account access<select disabled={busy} value={editingGrant?.id ?? ""} onChange={(event) => setEditingID(event.target.value)}>{recipientGrants.map((grant) => <option key={grant.id} value={grant.id}>{grant.models.join(", ")} · {grant.reason}</option>)}</select></label>}
      <form ref={grantForm} tabIndex={-1} aria-label="Account access editor" onSubmit={(event) => { event.preventDefault(); submitGrant(); }}><fieldset disabled={busy}><legend>{editingGrant ? "Edit account grant" : "Create account grant"}</legend><div className="governance-fields">{recipients ? <label>Recipient user<select required value={recipient} onChange={(event) => setRecipient(event.target.value)}><option value="">Select a user</option>{recipients.filter((item) => item.status === "active" && (!item.expires_at || Date.parse(item.expires_at) > Date.now())).map((item) => <option key={item.id} value={item.id}>{item.display_name || item.username || item.email || item.note || item.id} · {item.email || item.kind}</option>)}</select></label> : <label>Recipient principal ID<input required value={recipient} onChange={(event) => setRecipient(event.target.value)} /></label>}<label>Expires at<input type="datetime-local" step="1" required value={expires} onChange={(event) => setExpires(event.target.value)} /></label><label>Grant reason<input required maxLength={240} value={grantReason} onChange={(event) => setGrantReason(event.target.value)} /></label></div>{!recipients && <p>To select a user by name, use Members → Share provider accounts.</p>}{catalogError && <p role="alert">{catalogError} <button type="button" onClick={retryModels}>Retry models</button></p>}<PolicyModelSelector label="Granted models" values={models} models={catalog} loading={catalogLoading} includeAliases={false} onChange={setModels} /><BudgetFields value={budget} onChange={setBudget} />{shareSupported && <QuotaShareFields value={quotaShare} onChange={setQuotaShare} clients={sharing.recipient_clients?.[recipient.trim()]} />}<div className="grant-save-actions">
        <div id={grantHelpID} className="grant-save-help" aria-live="polite">
          {grantRequirements.length > 0 ? <><p>To save account access:</p><ul>{grantRequirements.map((requirement) => <li key={requirement}>{requirement}</li>)}</ul></> : <p>Ready to save this account grant. User and credential policies also apply to the selected models.</p>}
        </div>
        <button type="submit" className="gold-button" disabled={busy || !grantValid} aria-describedby={grantHelpID}>{busy ? "Saving account access…" : "Save account access"}</button>
      </div></fieldset></form>
      <div aria-label="Account grants">{sharing.grants.length === 0 ? <p>No grants.</p> : sharing.grants.map((grant) => <article className="client-card" key={grant.id}><strong>{recipients?.find((item) => item.id === grant.recipient_id)?.display_name || grant.recipient_id}</strong><p>{grant.models.join(", ")} · expires {new Date(grant.expires_at).toLocaleString()}</p><p>{grant.reason}</p>{grant.quota_share && activeGrant(grant) && <QuotaShareUsageList usage={sharing.quota_usage?.[grant.id] ?? []} clients={sharing.recipient_clients?.[grant.recipient_id] ?? []} />}<details><summary>Grant budget</summary><pre>{JSON.stringify(grant.budget, null, 2)}</pre></details>{grant.revoked_at ? <span>Revoked</span> : Date.parse(grant.expires_at) <= Date.now() ? <span>Expired</span> : armed === grant.id ? <div className="row-actions"><button className="danger-action" disabled={busy} onClick={() => revokeGrant(grant)}>Confirm revoke</button><button disabled={busy} onClick={cancelRevoke}>Cancel revoke</button></div> : <div className="row-actions"><button disabled={busy} onClick={() => editGrant(grant)}>Edit account access</button><button className="danger-action" disabled={busy} onClick={() => setArmed(grant.id)}>Revoke grant</button></div>}</article>)}</div>
    </>}
  </div>;
}
export function OperatorSharing({ recipients, recipientID }: SharingRecipients) {
  const { accounts, selected, open, error, account, toggle, setSelected } = useOperatorSharingViewModel();
  return <section className="governance-panel"><button className="quiet-button" aria-expanded={open} onClick={toggle}>Share provider accounts</button>{open && <><p>Choose an account, a user and the models to share. Setup tokens and policies do not grant account access.</p>{error && <p role="alert">{error}</p>}<label>Shareable account<select value={selected} onChange={(event) => setSelected(event.target.value)}><option value="">Select an account</option>{accounts.map((item) => <option key={item.provider + ":" + item.id} value={item.provider + ":" + item.id}>{item.provider} · {item.id} · {item.owner_id || "Operator managed"}</option>)}</select></label>{account && <AccountGovernanceForm key={selected + ":" + (recipientID ?? "")} provider={account.provider} id={account.id} sharingOnly recipients={recipients} recipientID={recipientID} />}</>}</section>;
}
