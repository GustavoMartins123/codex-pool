import { useCallback, useState } from "react";
import { downloadUsageExport } from "../api";

export type UsageExportFormat = "csv" | "json";
export type UsageExportBusy = "" | UsageExportFormat;

export type UsageExportViewModel = {
  busy: UsageExportBusy;
  error: string;
  run: (format: UsageExportFormat) => Promise<void>;
};

export function useUsageExportViewModel({
  scope,
  hours,
  principal,
}: {
  scope: "console" | "me";
  hours: number;
  principal?: string;
}): UsageExportViewModel {
  const [busy, setBusy] = useState<UsageExportBusy>("");
  const [error, setError] = useState("");

  const run = useCallback(async (format: UsageExportFormat) => {
    if (busy) return;
    setBusy(format);
    setError("");
    try {
      await downloadUsageExport(scope, { hours, format, principal });
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : "Export failed");
    } finally {
      setBusy("");
    }
  }, [busy, hours, principal, scope]);

  return { busy, error, run };
}
