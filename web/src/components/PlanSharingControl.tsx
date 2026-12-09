import { useState } from "react";
import { setAccountPlanSharing } from "../api";

// PlanSharingControl records whether an Antigravity account's plan comes from
// a Google One family subscription that another member pays for. Google
// reports the family's plan for every member and does not say who pays.
export function PlanSharingControl({ accountID, sharing, onChanged }: { accountID: string; sharing?: string; onChanged: () => Promise<void> }) {
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const family = sharing === "family";
  const toggle = async () => {
    if (saving) return;
    setSaving(true);
    setError("");
    try {
      await setAccountPlanSharing(accountID, family ? "" : "family");
      await onChanged();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : "Unable to save the plan sharing. Try again.");
    } finally {
      setSaving(false);
    }
  };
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
