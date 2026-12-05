import { useCallback, useEffect, useId, useRef, useState } from "react";
import { createGrant, loadSharedWithMe, loadSharing, loadSharingPeople, revokeGrant, updateGrant, type Grant, type QuotaShare, type QuotaShareUsage, type SharedWithMe, type SharingPerson, type SharingView } from "../governance-api";

const DAY = 24 * 60 * 60 * 1000;
const durations = [
  { label: "1 week", days: 7 },
  { label: "1 month", days: 30 },
  { label: "3 months", days: 90 },
  { label: "6 months", days: 180 },
  { label: "1 year", days: 364 },
] as const;
const familyLabels: Record<string, string> = { gemini: "Gemini", argon: "Gemini Argon", "3p": "Claude / GPT" };
const SLIDER_MIN = 5;
const SLIDER_STEP = 5;

const liveGrant = (grant: Grant) => !grant.revoked_at && Date.parse(grant.expires_at) > Date.now();
const formatPercent = (value: number) => `${value.toLocaleString(undefined, { maximumFractionDigits: 1 })}%`;
const windowLabel = (row: QuotaShareUsage) => `${row.family ? `${familyLabels[row.family] ?? row.family} · ` : ""}${row.window === "weekly" ? "Weekly" : "5-hour"}`;

// shareSummary describes a quota share in one phrase.
export function shareSummary(share?: QuotaShare): string {
  if (!share) return "Shared with a request budget";
  const parts = [];
  if (Number(share.weekly_percent) > 0) parts.push(`${formatPercent(Number(share.weekly_percent))} of the weekly quota`);
  if (Number(share.five_hour_percent) > 0) parts.push(`${formatPercent(Number(share.five_hour_percent))} of each 5-hour window`);
  return parts.length ? `Up to ${parts.join(" and ")}` : "Per-machine limits only";
}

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

// reservedByOthers sums what the other live shares reserve of a window.
function reservedByOthers(sharing: SharingView, key: "weekly_percent" | "five_hour_percent", except?: string): number {
  return sharing.grants.filter((grant) => liveGrant(grant) && grant.id !== except).reduce((total, grant) => total + (Number(grant.quota_share?.[key]) || 0), 0);
}

const roundDown = (value: number) => Math.max(0, Math.floor(value / SLIDER_STEP) * SLIDER_STEP);

type Draft = { recipient: string; weekly: number; fiveHourOn: boolean; fiveHour: number; days: number };

// AccountShare lets an account's owner share it with another person, capped
// at a part of the account's quota that only that person's own use counts
// toward.
export function AccountShare({ provider, id, onChanged }: { provider: string; id: string; onChanged?: () => Promise<void> }) {
  const [sharing, setSharing] = useState<SharingView | null>(null);
  const [people, setPeople] = useState<SharingPerson[] | null>(null);
  const [editing, setEditing] = useState<Grant | "new" | null>(null);
  const [draft, setDraft] = useState<Draft>({ recipient: "", weekly: 50, fiveHourOn: false, fiveHour: 50, days: 90 });
  const [armed, setArmed] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const attempt = useRef<{ payload: string; id: string } | null>(null);
  const version = useRef(0);

  const load = useCallback(async () => {
    const epoch = ++version.current;
    setError("");
    try {
      const [view, list] = await Promise.all([loadSharing(provider, id), loadSharingPeople()]);
      if (epoch === version.current) { setSharing(view); setPeople(list); }
    } catch (cause) {
      if (epoch === version.current) setError(cause instanceof Error ? cause.message : "Sharing unavailable");
    }
  }, [provider, id]);
  useEffect(() => { void load(); return () => { version.current++; }; }, [load]);

  if (!sharing) return <section className="account-share" aria-label="Share this account">{error ? <p role="alert" className="access-error">{error} <button className="quiet-button" onClick={() => void load()}>Retry</button></p> : <p>Loading sharing…</p>}</section>;
  if (sharing.quota_share_supported !== true) return null;

  const live = sharing.grants.filter(liveGrant);
  const nameOf = (recipient: string) => sharing.recipient_names?.[recipient] || people?.find((person) => person.id === recipient)?.name || recipient;
  const taken = new Set(live.map((grant) => grant.recipient_id));
  const available = (people ?? []).filter((person) => !taken.has(person.id));
  const exceptID = editing && editing !== "new" ? editing.id : undefined;
  const weeklyMax = roundDown(100 - reservedByOthers(sharing, "weekly_percent", exceptID));
  const fiveHourMax = roundDown(100 - reservedByOthers(sharing, "five_hour_percent", exceptID));
  const name = editing && editing !== "new" ? nameOf(editing.recipient_id) : available.find((person) => person.id === draft.recipient)?.name || "They";

  const open = (grant?: Grant) => {
    setError(""); setNotice(""); setArmed("");
    attempt.current = null;
    if (grant) {
      const share = grant.quota_share ?? {};
      setDraft({ recipient: grant.recipient_id, weekly: Number(share.weekly_percent) || Math.min(50, weeklyMax), fiveHourOn: Number(share.five_hour_percent) > 0, fiveHour: Number(share.five_hour_percent) || 50, days: 0 });
      setEditing(grant);
    } else {
      setDraft({ recipient: "", weekly: Math.max(SLIDER_MIN, Math.min(50, roundDown(100 - reservedByOthers(sharing, "weekly_percent")))), fiveHourOn: false, fiveHour: 50, days: 90 });
      setEditing("new");
    }
  };

  const mutate = async (operation: () => Promise<SharingView | void>, message: string) => {
    const epoch = ++version.current;
    setBusy(true); setError(""); setNotice("");
    try {
      const view = await operation();
      if (epoch !== version.current) return;
      setSharing(view ?? await loadSharing(provider, id));
      setNotice(message); setEditing(null); setArmed("");
      if (onChanged) await onChanged();
    } catch (cause) {
      if (epoch === version.current) setError(cause instanceof Error ? cause.message : "Sharing update failed");
    } finally {
      if (epoch === version.current) setBusy(false);
    }
  };

  const save = () => {
    if (!editing) return;
    const quota_share: QuotaShare = { ...(editing !== "new" ? { clients: editing.quota_share?.clients } : {}), weekly_percent: draft.weekly, ...(draft.fiveHourOn ? { five_hour_percent: draft.fiveHour } : {}) };
    if (!quota_share.clients || Object.keys(quota_share.clients).length === 0) delete quota_share.clients;
    const reason = `Shares ${shareSummary(quota_share).replace(/^Up to /, "up to ")}`.slice(0, 240);
    if (editing !== "new") {
      const expires = draft.days > 0 ? new Date(Date.now() + draft.days * DAY).toISOString() : editing.expires_at;
      void mutate(() => updateGrant(provider, id, { revision: sharing.revision, id: editing.id, grant_revision: editing.revision, recipient_id: editing.recipient_id, models: editing.models, budget: editing.budget, quota_share, expires_at: expires, reason }), `Limit for ${nameOf(editing.recipient_id)} saved`);
      return;
    }
    const value = { revision: sharing.revision, recipient_id: draft.recipient, models: ["*"], budget: {}, quota_share, expires_at: new Date(Date.now() + draft.days * DAY).toISOString(), reason };
    const payload = JSON.stringify({ ...value, expires_at: draft.days });
    if (attempt.current?.payload !== payload) attempt.current = { payload, id: crypto.randomUUID() };
    const grantID = attempt.current.id;
    void mutate(() => createGrant(provider, id, { ...value, id: grantID }), `Account shared with ${name}`);
  };

  const problems: string[] = [];
  if (editing === "new" && !draft.recipient) problems.push("Choose who to share with.");
  if (weeklyMax < SLIDER_MIN) problems.push("Other shares already reserve the whole week. Lower one of them first.");
  else if (draft.weekly > weeklyMax) problems.push(`Other shares already reserve part of the week; choose at most ${formatPercent(weeklyMax)}.`);
  if (draft.fiveHourOn && fiveHourMax < SLIDER_MIN) problems.push("Other shares already reserve every 5-hour window. Lower one of them first.");
  else if (draft.fiveHourOn && draft.fiveHour > fiveHourMax) problems.push(`Other shares already reserve part of the 5-hour window; choose at most ${formatPercent(fiveHourMax)}.`);
  const ownerKeeps = Math.max(0, 100 - reservedByOthers(sharing, "weekly_percent", exceptID) - draft.weekly);

  return <section className="account-share" aria-labelledby={`share-${provider}-${id}`}>
    <header className="section-heading">
      <div><h3 id={`share-${provider}-${id}`}>Share this account</h3><p>Give someone part of this account's quota. Only their own use counts toward their limit, never yours or anyone else's.</p></div>
      {!editing && <button className="quiet-button" disabled={busy || available.length === 0} title={available.length === 0 ? "Everyone in the pool already has access to this account" : undefined} onClick={() => open()}>Share with someone</button>}
    </header>
    {error && <p role="alert" className="access-error">{error}</p>}
    {notice && <p role="status">{notice}</p>}

    {editing && <form className="share-editor" aria-label={editing === "new" ? "Share this account" : `Change the limit for ${nameOf(editing.recipient_id)}`} onSubmit={(event) => { event.preventDefault(); if (!problems.length) save(); }}>
      <fieldset disabled={busy}>
        {editing === "new"
          ? <label className="share-person">Share with<select required value={draft.recipient} onChange={(event) => setDraft({ ...draft, recipient: event.target.value })}><option value="">Choose a person</option>{available.map((person) => <option key={person.id} value={person.id}>{person.name}</option>)}</select></label>
          : <p className="share-person"><strong>{nameOf(editing.recipient_id)}</strong></p>}
        <PercentSlider label="Weekly limit" value={draft.weekly} max={weeklyMax} onChange={(weekly) => setDraft({ ...draft, weekly })} />
        <label className="share-check"><input type="checkbox" checked={draft.fiveHourOn} onChange={(event) => setDraft({ ...draft, fiveHourOn: event.target.checked })} />Also limit each 5-hour window</label>
        {draft.fiveHourOn && <PercentSlider label="5-hour limit" value={draft.fiveHour} max={fiveHourMax} onChange={(fiveHour) => setDraft({ ...draft, fiveHour })} />}
        <label className="share-duration">{editing === "new" ? "Share for" : "Renew"}<select value={draft.days} onChange={(event) => setDraft({ ...draft, days: Number(event.target.value) })}>
          {editing !== "new" && <option value={0}>Keep current end ({new Date(editing.expires_at).toLocaleDateString()})</option>}
          {durations.map((item) => <option key={item.days} value={item.days}>{editing === "new" ? item.label : `For ${item.label} from today`}</option>)}
        </select></label>
        <p className="share-explainer">{name} can use up to {formatPercent(draft.weekly)} of the weekly quota{draft.fiveHourOn ? ` and ${formatPercent(draft.fiveHour)} of each 5-hour window` : ""}. Only {name === "They" ? "their" : `${name}'s`} own use counts: if the account is at 70% and they used 40%, they can keep going until they reach {formatPercent(draft.weekly)}. Their part stays reserved for them, so you and everyone else keep {formatPercent(ownerKeeps)} of the week.{provider === "antigravity" ? " Gemini and Claude / GPT models are limited separately." : ""}</p>
        {problems.map((problem) => <p key={problem} className="access-error">{problem}</p>)}
        <div className="row-actions">
          <button className="gold-button" disabled={problems.length > 0}>{busy ? "Saving…" : editing === "new" ? "Share" : "Save limit"}</button>
          <button type="button" className="quiet-button" onClick={() => { setEditing(null); setError(""); }}>Cancel</button>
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
              ? <><button className="danger-action" disabled={busy} onClick={() => void mutate(() => revokeGrant(grant.id, grant.revision), `Stopped sharing with ${who}`)}>Confirm stop sharing</button><button className="quiet-button" disabled={busy} onClick={() => setArmed("")}>Keep sharing</button></>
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
  const [shared, setShared] = useState<SharedWithMe[] | null>(null);
  const [error, setError] = useState("");
  useEffect(() => {
    let active = true;
    loadSharedWithMe().then((value) => { if (active) setShared(value); }).catch((cause) => { if (active) setError(cause instanceof Error ? cause.message : "Shared accounts unavailable"); });
    return () => { active = false; };
  }, []);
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
