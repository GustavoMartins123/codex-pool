import type { ModelCompatibility as Verification } from "../types";
import { compatibilityChecks } from "../compatibility";

export type CompatibilityStatus = "passed" | "failed" | "not_tested" | "expired";

export type CompatibilityCheckView = {
  key: keyof typeof compatibilityChecks;
  label: string;
  status: CompatibilityStatus;
  name: string;
};

export type ModelCompatibilityViewModel = {
  expired: boolean;
  checks: CompatibilityCheckView[];
  testedAt: string;
  codexVersion: string;
  provenance: string;
};

export function buildModelCompatibilityViewModel(
  verification?: Verification,
  now = Date.now(),
): ModelCompatibilityViewModel {
  const expired = Boolean(verification && (
    verification.expired || now - Date.parse(verification.finished_at) > 7 * 86400_000
  ));
  const checks = (Object.entries(compatibilityChecks) as [keyof typeof compatibilityChecks, string][]).map(([key, label]) => {
    const check = verification?.checks[key];
    const status: CompatibilityStatus = !check || check.status === "not_tested"
      ? "not_tested"
      : expired
        ? "expired"
        : check.status;
    const name = { passed: "Passed", failed: "Failed", not_tested: "Not tested", expired: "Expired" }[status];
    return { key, label, status, name };
  });
  return {
    expired,
    checks,
    testedAt: verification ? new Date(verification.finished_at).toLocaleString() : "",
    codexVersion: verification?.codex_version === "unavailable"
      ? "Codex client unavailable"
      : verification?.codex_version ?? "",
    provenance: expired
      ? "Verification expired or the server changed. Run the checks again."
      : "Operator-attested results from synthetic checks in this pool. Individual accounts may differ.",
  };
}
