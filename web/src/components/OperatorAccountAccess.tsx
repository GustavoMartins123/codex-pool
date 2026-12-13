import { useState, type FormEvent } from "react";
import {
  type OperatorAccount,
  type OperatorAccessEntry,
} from "../governance-api";
import {
  useMemberContributionPermissionViewModel,
  useOperatorAccountRowViewModel,
  useOperatorAccountsViewModel,
  useOwnedAccountOperatorAccessViewModel,
} from "./OperatorAccountAccess.viewmodel";

export function MemberContributionPermission({ principalID, allowed, onChanged }: { principalID: string; allowed: boolean; onChanged: () => Promise<void> }) {
  const { busy, enabled, error, change } = useMemberContributionPermissionViewModel({ principalID, allowed, onChanged });
  return <section className="mine-accounts operator-account-access"><label className="governance-consent"><input type="checkbox" checked={enabled} disabled={busy} onChange={event => void change(event.target.checked)} />Allow this member to add private provider accounts</label><p>Members can add their own accounts by default; uncheck to block this member. Registration permission does not share the member's accounts with anyone.</p>{error && <p role="alert">{error}</p>}</section>;
}

function OperatorAccountRow({ account, onSaved }: { account: OperatorAccount; onSaved: (value: OperatorAccount) => void }) {
  const { reason, setReason, busy, error, submit } = useOperatorAccountRowViewModel({ account, onSaved });
  const handleSubmit = (event: FormEvent) => {
    event.preventDefault();
    void submit();
  };
  return <article className="client-card"><strong>{account.provider}</strong><code>{account.id}</code><p>{account.enabled ? "Your activation is enabled" : "Your activation is disabled"}</p>{account.updated_at && <p>Last changed {new Date(account.updated_at).toLocaleString()}: {account.reason}</p>}<form onSubmit={handleSubmit}><label className="contribution-field"><span>Access change reason</span><input required maxLength={240} value={reason} disabled={busy} onChange={event => setReason(event.target.value)} /></label><button className="quiet-button" disabled={busy || !reason.trim()}>{busy ? "Saving access…" : account.enabled ? "Deactivate my access" : "Activate my access"}</button></form>{error && <p role="alert">{error}</p>}</article>;
}

export function OperatorAccounts({ ownerID }: { ownerID: string }) {
  const [open, setOpen] = useState(false);
  const { accounts, error, loading, load, updateAccount } = useOperatorAccountsViewModel(ownerID);
  return <section className="mine-accounts operator-account-access"><button className="quiet-button" aria-expanded={open} onClick={() => { setOpen(!open); if (!open) void load(); }}>My access to private accounts</button>{open && <><p>Access starts disabled for each account and operator. Activating allows you and your clients to use this account through the pool. It does not transfer ownership, account management or sharing permissions. Changes are recorded and visible to the owner.</p><p>Disabling blocks new requests and WebSocket messages through this activation. Requests already admitted may finish. Existing owner grants are separate permissions.</p><button className="quiet-button" disabled={loading} onClick={() => void load()}>Reload private accounts</button>{error && <p role="alert">{error}</p>}{loading && <p role="status">Loading private accounts…</p>}{accounts?.length === 0 && <p>No private accounts available for this user.</p>}{accounts?.map(account => <OperatorAccountRow key={account.provider + "/" + account.id + "/" + account.revision} account={account} onSaved={updateAccount} />)}</>}</section>;
}

export function OwnedAccountOperatorAccess({ provider, id }: { provider: string; id: string }) {
  const [open, setOpen] = useState(false);
  const { entries, error, loading, load } = useOwnedAccountOperatorAccessViewModel(provider, id);
  return <section><button className="quiet-button" aria-expanded={open} onClick={() => { setOpen(!open); if (!open) void load(); }}>Operator access</button>{open && <><p>Latest activation change per operator. Operators activate their own access; this does not transfer your credentials or account ownership.</p><button className="quiet-button" disabled={loading} onClick={() => void load()}>Refresh operator access</button>{loading && <p role="status">Loading operator access…</p>}{error && <p role="alert">{error}</p>}{entries?.length === 0 && <p>No operator has activated access.</p>}{entries?.map(entry => <article className="client-card" key={entry.operator_id}><strong>Operator {entry.operator_id}</strong><p>{entry.enabled ? "Activation enabled" : "Activation disabled"} · {new Date(entry.updated_at).toLocaleString()}</p><p>{entry.reason}</p></article>)}</>}</section>;
}
