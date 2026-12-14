import { useUsageExportViewModel } from "./UsageExport.viewmodel";

export function UsageExport({ scope, hours, principal }: { scope: "console" | "me"; hours: number; principal?: string }) {
  const { busy, error, run } = useUsageExportViewModel({ scope, hours, principal });

  return <div className="usage-export">
    <button type="button" className="quiet-button" disabled={Boolean(busy)} onClick={() => run("csv")}>{busy === "csv" ? "Exporting…" : "Export CSV"}</button>
    <button type="button" className="quiet-button" disabled={Boolean(busy)} onClick={() => run("json")}>{busy === "json" ? "Exporting…" : "Export JSON"}</button>
    {error && <small role="alert">{error}</small>}
  </div>;
}
