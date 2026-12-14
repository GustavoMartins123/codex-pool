import { useCallback, useState } from "react";
import { setAccountPlanSharing } from "../api";

export type PlanSharingControlViewModel = {
  family: boolean;
  saving: boolean;
  error: string;
  toggle: () => Promise<void>;
};

export function usePlanSharingControlViewModel({
  accountID,
  sharing,
  onChanged,
}: {
  accountID: string;
  sharing?: string;
  onChanged: () => Promise<void>;
}): PlanSharingControlViewModel {
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const family = sharing === "family";

  const toggle = useCallback(async () => {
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
  }, [accountID, family, onChanged, saving]);

  return { family, saving, error, toggle };
}
