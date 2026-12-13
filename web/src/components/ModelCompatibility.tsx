import type { ModelCompatibility as Verification } from "../types";
import { buildModelCompatibilityViewModel } from "./ModelCompatibility.viewmodel";

export function ModelCompatibility({ verification }: { verification?: Verification }) {
  const { checks, testedAt, codexVersion, provenance } = buildModelCompatibilityViewModel(verification);
  return <section className="model-compatibility" aria-label="Verified compatibility">
    <strong>Verified compatibility</strong>
    <div className="compatibility-checks">{checks.map(({ key, label, status, name }) => <span key={key} className={`compatibility-check ${status}`}><span>{label}</span><b>{name}</b></span>)}</div>
    {verification ? <small>Tested {testedAt} · {codexVersion}<br />{provenance}</small>
      : <small>No test results registered for this model.</small>}
  </section>;
}
