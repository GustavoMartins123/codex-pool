import { usePlanSharingControlViewModel } from "./PlanSharingControl.viewmodel";

// PlanSharingControl records whether an Antigravity account's plan comes from
// a Google One family subscription that another member pays for. Google
// reports the family's plan for every member and does not say who pays.
export function PlanSharingControl({ accountID, sharing, onChanged }: { accountID: string; sharing?: string; onChanged: () => Promise<void> }) {
  const { family, saving, error, toggle } = usePlanSharingControlViewModel({ accountID, sharing, onChanged });
  return (
    <section className="inspector-plan-sharing" aria-label="Plan sharing">
      <label>
        <input type="checkbox" checked={family} disabled={saving} onChange={() => { void toggle(); }} />
        <span>Family plan</span>
      </label>
      <small>Google reports a Google One family's plan for every member. Mark this account when another family member pays for its plan.</small>
      {error && <p className="signal-error" role="alert">{error}</p>}
    </section>
  );
}
