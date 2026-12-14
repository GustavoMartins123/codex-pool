import { useId } from "react";
import { type QuotaShareUsage } from "../governance-api";
import {
  durations,
  formatPercent,
  shareSummary,
  SLIDER_MIN,
  SLIDER_STEP,
  useAccountShareViewModel,
  useSharedWithMeViewModel,
} from "./AccountShare.viewmodel";

const familyLabels: Record<string, string> = { gemini: "Gemini", argon: "Gemini Argon", "3p": "Claude / GPT" };
const windowLabel = (row: QuotaShareUsage) => `${row.family ? `${familyLabels[row.family] ?? row.family} · ` : ""}${row.window === "weekly" ? "Weekly" : "5-hour"}`;

export { shareSummary } from "./AccountShare.viewmodel";

// ShareMeter draws one quota window: the account's total use behind the
// person's own use, with a mark at the person's limit.
export function ShareMeter({ row, who }: { row: QuotaShareUsage; who: string }) {
  const limit = Number(row.limit_percent) || 0;
  const used = Math.min(100, Math.max(0, row.used_percent));
  const account = Math.min(100, Math.max(0, row.account_used_percent));
  const exhausted = limit > 0 && used >= limit;
  return <div className={`share-meter${exhausted ? " exhausted" : ""}`}>
    <div className="share-meter-label"><span>{windowLabel(row)}</span><strong>{limit > 0 ? `${formatPercent(used)} of ${formatPercent(limit)}` : formatPercent(used)}</strong></div>
    <div className="share-meter-track" role="img" aria-label={`${windowLabel(row)}: ${who} used ${formatPercent(used)}${limit > 0 ? ` of ${formatPercent(limit)}` : ""}; the account is at ${formatPercent(account)}`}>
      <i className="share-meter-account" style={{ width: `${account}%` }} />
      <i className="share-meter-own" style={{ width: `${used}%` }} />
      {limit > 0 && <b className="share-meter-limit" style={{ left: `${Math.min(100, limit)}%` }} />}
    </div>
    <small>{exhausted ? `Limit reached. ` : ""}Account at {formatPercent(account)} in total{row.reset_at ? ` · refills ${new Date(row.reset_at).toLocaleString()}` : ""}</small>
  </div>;
}

function PercentSlider({ label, value, max, onChange, disabled }: { label: string; value: number; max: number; onChange: (value: number) => void; disabled?: boolean }) {
  const id = useId();
  const top = Math.max(SLIDER_MIN, max);
  return <div className="share-slider">
    <span><label htmlFor={id}>{label}</label><output htmlFor={id}>{formatPercent(value)}</output></span>
    <input id={id} type="range" min={SLIDER_MIN} max={top} step={SLIDER_STEP} value={Math.min(Math.max(value, SLIDER_MIN), top)} disabled={disabled} onChange={(event) => onChange(event.target.valueAsNumber)} />
  </div>;
}

// AccountShare lets an account's owner share it with another person, capped
// at a part of the account's quota that only that person's own use counts
// toward.
export function AccountShare({ provider, id, onChanged }: { provider: string; id: string; onChanged?: () => Promise<void> }) {
  const {
    sharing,
    editing,
    draft,
    armed,
    busy,
    error,
    notice,
    live,
    nameOf,
    available,
    weeklyMax,
    fiveHourMax,
    name,
    ownerKeeps,
    problems,
    load,
    open,
    updateDraft,
    save,
    stopSharing,
    cancelEditing,
    setArmed,
  } = useAccountShareViewModel({ provider, id, onChanged });

  if (!sharing) return <section className="account-share" aria-label="Share this account">{error ? <p role="alert" className="access-error">{error} <button className="quiet-button" onClick={() => void load()}>Retry</button></p> : <p>Loading sharing…</p>}</section>;
  if (sharing.quota_share_supported !== true) return null;

  return <section className="account-share" aria-labelledby={`share-${provider}-${id}`}>
    <header className="section-heading">
      <div><h3 id={`share-${provider}-${id}`}>Share this account</h3><p>Give someone part of this account's quota. Only their own use counts toward their limit, never yours or anyone else's.</p></div>
      {!editing && <button className="quiet-button" disabled={busy || available.length === 0} title={available.length === 0 ? "Everyone in the pool already has access to this account" : undefined} onClick={() => open()}>Share with someone</button>}
    </header>
    {error && <p role="alert" className="access-error">{error}</p>}
    {notice && <p role="status">{notice}</p>}

    {editing && <form className="share-editor" aria-label={editing === "new" ? "Share this account" : `Change the limit for ${nameOf(editing.recipient_id)}`} onSubmit={(event) => { event.preventDefault(); if (!problems.length) void save(); }}>
      <fieldset disabled={busy}>
        {editing === "new"
          ? <label className="share-person">Share with<select required value={draft.recipient} onChange={(event) => updateDraft({ recipient: event.target.value })}><option value="">Choose a person</option>{available.map((person) => <option key={person.id} value={person.id}>{person.name}</option>)}</select></label>
          : <p className="share-person"><strong>{nameOf(editing.recipient_id)}</strong></p>}
        <PercentSlider label="Weekly limit" value={draft.weekly} max={weeklyMax} onChange={(weekly) => updateDraft({ weekly })} />
        <label className="share-check"><input type="checkbox" checked={draft.fiveHourOn} onChange={(event) => updateDraft({ fiveHourOn: event.target.checked })} />Also limit each 5-hour window</label>
        {draft.fiveHourOn && <PercentSlider label="5-hour limit" value={draft.fiveHour} max={fiveHourMax} onChange={(fiveHour) => updateDraft({ fiveHour })} />}
        <label className="share-duration">{editing === "new" ? "Share for" : "Renew"}<select value={draft.days} onChange={(event) => updateDraft({ days: Number(event.target.value) })}>
          {editing !== "new" && <option value={0}>Keep current end ({new Date(editing.expires_at).toLocaleDateString()})</option>}
          {durations.map((item) => <option key={item.days} value={item.days}>{editing === "new" ? item.label : `For ${item.label} from today`}</option>)}
        </select></label>
        <p className="share-explainer">{name} can use up to {formatPercent(draft.weekly)} of the weekly quota{draft.fiveHourOn ? ` and ${formatPercent(draft.fiveHour)} of each 5-hour window` : ""}. Only {name === "They" ? "their" : `${name}'s`} own use counts: if the account is at 70% and they used 40%, they can keep going until they reach {formatPercent(draft.weekly)}. Their part stays reserved for them, so you and everyone else keep {formatPercent(ownerKeeps)} of the week.{provider === "antigravity" ? " Gemini and Claude / GPT models are limited separately." : ""}</p>
        {problems.map((problem) => <p key={problem} className="access-error">{problem}</p>)}
        <div className="row-actions">
          <button className="gold-button" disabled={problems.length > 0}>{busy ? "Saving…" : editing === "new" ? "Share" : "Save limit"}</button>
          <button type="button" className="quiet-button" onClick={cancelEditing}>Cancel</button>
        </div>
      </fieldset>
    </form>}

    {live.length === 0 && !editing && <p className="share-empty">Not shared with anyone.</p>}
    {live.length > 0 && <div className="share-list" aria-label="People with access">
      {live.map((grant) => {
        const who = nameOf(grant.recipient_id);
        const usage = sharing.quota_usage?.[grant.id] ?? [];
        return <article className="share-card" key={grant.id} aria-label={`Shared with ${who}`}>
          <header><strong>{who}</strong><span>{shareSummary(grant.quota_share)} · until {new Date(grant.expires_at).toLocaleDateString()}</span></header>
          {grant.quota_share && (usage.length ? usage.map((row) => <ShareMeter key={`${row.family ?? ""}:${row.window}`} row={row} who={who} />) : <p className="share-waiting">Waiting for the account's next quota report.</p>)}
          {!grant.quota_share && <p>This access uses a request budget instead of a quota limit. Manage it under Controls and sharing.</p>}
          <div className="row-actions">
            {grant.quota_share && <button className="quiet-button" disabled={busy || editing !== null} onClick={() => open(grant)}>Change limit</button>}
            {armed === grant.id
              ? <><button className="danger-action" disabled={busy} onClick={() => void stopSharing(grant)}>Confirm stop sharing</button><button className="quiet-button" disabled={busy} onClick={() => setArmed("")}>Keep sharing</button></>
              : <button className="danger-action" disabled={busy} onClick={() => setArmed(grant.id)}>Stop sharing</button>}
          </div>
        </article>;
      })}
    </div>}
  </section>;
}

// SharedWithMe lists the accounts other people share with the signed-in
// person and how much of each limit they have used. With provider and id it
// shows only that account.
export function SharedWithMe({ provider, id }: { provider?: string; id?: string }) {
  const { shared, error } = useSharedWithMeViewModel();
  const single = provider !== undefined;
  const shown = shared?.filter((item) => !single || item.provider === provider && item.account_id === id) ?? [];
  if (single && shown.length === 0) return null;
  if (!single && !error && shared !== null && shown.length === 0) return null;
  return <section className="shared-with-me" aria-labelledby={single ? undefined : "shared-with-me-heading"} aria-label={single ? "Your share of this account" : undefined}>
    {!single && <header className="section-heading"><div><h2 id="shared-with-me-heading">Shared with you</h2><p>Accounts other people share with you. Only your own use counts toward each limit.</p></div></header>}
    {error && <p role="alert" className="access-error">{error}</p>}
    {shared === null && !error && !single && <p>Loading shared accounts…</p>}
    {shown.map((item) => <article className="share-card" key={item.grant_id} aria-label={`${item.owner_name}'s ${item.provider} account`}>
      <header><strong>{single ? "Your share" : `${item.owner_name} · ${item.provider}${item.plan_type ? ` ${item.plan_type}` : ""}`}</strong><span>{shareSummary(item.quota_share)} · until {new Date(item.expires_at).toLocaleDateString()}</span></header>
      {item.quota_share && (item.usage.length ? item.usage.map((row) => <ShareMeter key={`${row.family ?? ""}:${row.window}`} row={row} who="You" />) : <p className="share-waiting">Waiting for the account's next quota report.</p>)}
    </article>)}
  </section>;
}
