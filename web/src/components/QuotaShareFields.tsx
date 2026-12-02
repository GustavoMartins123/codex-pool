import type { QuotaShare, QuotaShareClient, QuotaShareLimit, QuotaShareUsage } from "../governance-api";

const windows = [["weekly_percent", "Weekly share (%)", "weekly"], ["five_hour_percent", "5-hour share (%)", "5-hour"]] as const;
const familyLabels: Record<string, string> = { gemini: "Gemini", argon: "Gemini Argon", "3p": "Claude / GPT" };

const positive = (value: number | undefined) => Number(value) > 0;
const limitSet = (limit: QuotaShareLimit) => positive(limit.weekly_percent) || positive(limit.five_hour_percent);
const validPercent = (value: number | undefined) => value === undefined || Number.isFinite(value) && value >= 0 && value <= 100;

// normalizeQuotaShare drops unset windows and client limits, and returns
// undefined when nothing is shared, which removes the share from a grant.
export function normalizeQuotaShare(share: QuotaShare): QuotaShare | undefined {
  const pick = (limit: QuotaShareLimit): QuotaShareLimit => Object.fromEntries(windows.filter(([key]) => positive(limit[key])).map(([key]) => [key, limit[key]]));
  const clients = Object.fromEntries(Object.entries(share.clients ?? {}).filter(([, limit]) => limitSet(limit)).map(([id, limit]) => [id, pick(limit)]));
  const value: QuotaShare = { ...pick(share), ...(Object.keys(clients).length ? { clients } : {}) };
  return limitSet(value) || value.clients ? value : undefined;
}

export function quotaShareProblems(share: QuotaShare): string[] {
  const problems: string[] = [];
  const limits = [share, ...Object.values(share.clients ?? {})];
  if (!limits.every((limit) => windows.every(([key]) => validPercent(limit[key])))) problems.push("Use quota share percentages between 0 and 100.");
  for (const limit of Object.values(share.clients ?? {})) {
    if (windows.some(([key]) => positive(share[key]) && Number(limit[key]) > Number(share[key]))) { problems.push("Keep each machine limit within the recipient's share."); break; }
  }
  return problems;
}

function PercentInput({ label, value, onChange }: { label: string; value?: number; onChange: (value: number) => void }) {
  return <label>{label}<input type="number" min="0" max="100" step="0.1" value={value ?? 0} onChange={(event) => onChange(event.target.valueAsNumber)} /></label>;
}

// clients lists the recipient's machine tokens; it is undefined until the
// recipient holds a grant on the account, because only then may the
// account's sharing view name them.
export function QuotaShareFields({ value, onChange, clients }: { value: QuotaShare; onChange: (value: QuotaShare) => void; clients?: QuotaShareClient[] }) {
  const setClient = (id: string, limit: QuotaShareLimit) => onChange({ ...value, clients: { ...value.clients, [id]: limit } });
  return <fieldset className="quota-share-fields"><legend>Quota share</legend>
    <div className="governance-fields">{windows.map(([key, label]) => <PercentInput key={key} label={label} value={value[key]} onChange={(percent) => onChange({ ...value, [key]: percent })} />)}
      <small>Reserves this part of the account's own quota window for the recipient, measured against the whole window. Other recipients cannot spend it, and the owner keeps only what no share reserves. Zero leaves a window unshared.</small></div>
    {clients === undefined && <p>Limits for individual machine tokens become available once this recipient has access to the account.</p>}
    {clients && clients.length > 0 && <div className="governance-fields" aria-label="Machine quota limits">{clients.map((client) => windows.map(([key, , window]) => <PercentInput key={`${client.id}:${key}`} label={`${client.label || client.id}: ${window} limit (%)`} value={value.clients?.[client.id]?.[key]} onChange={(percent) => setClient(client.id, { ...value.clients?.[client.id], [key]: percent })} />))}
      <small>Optional caps for each of the recipient's machine tokens, inside the recipient's share. Zero leaves a machine limited only by the share.</small></div>}
  </fieldset>;
}

export function QuotaShareUsageList({ usage, clients }: { usage: QuotaShareUsage[]; clients: QuotaShareClient[] }) {
  if (!usage.length) return <p>Quota share: waiting for the account's next quota report.</p>;
  const name = (id: string) => clients.find((client) => client.id === id)?.label || id;
  return <ul className="quota-share-usage" aria-label="Quota share usage">{usage.map((row) => {
    const window = row.window === "weekly" ? "Weekly" : "5-hour";
    const family = row.family ? `${familyLabels[row.family] ?? row.family} ` : "";
    const limit = row.limit_percent ? ` of ${row.limit_percent}%` : "";
    return <li key={`${row.family ?? ""}:${row.window}`}>{family}{window}: {row.used_percent.toFixed(1)}%{limit} used; account at {row.account_used_percent.toFixed(1)}%{row.reset_at ? `; refills ${new Date(row.reset_at).toLocaleString()}` : ""}
      {row.clients && <ul>{Object.entries(row.clients).map(([id, used]) => <li key={id}>{name(id)}: {used.toFixed(1)}%</li>)}</ul>}</li>;
  })}</ul>;
}
