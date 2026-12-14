import { type FormEvent } from "react";
import { QwenLogin } from "./QwenLogin";
import {
  CONTRIBUTION_PROVIDERS,
  useAccountContributionViewModel,
  type ContributableProvider,
} from "./AccountContribution.viewmodel";

export function AccountContribution({
  onClose,
  onAdded,
  reloginAccountID,
  reloginProvider = "codex",
}: {
  onClose: () => void;
  onAdded: () => Promise<void>;
  reloginAccountID?: string;
  reloginProvider?: "codex" | "claude" | "antigravity" | "zai";
}) {
  const {
    provider,
    credential,
    oauth,
    busy,
    error,
    selected,
    choose,
    setCredential,
    startOAuth,
    submit,
  } = useAccountContributionViewModel({ onAdded, reloginAccountID, reloginProvider });

  const handleSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    void submit();
  };

  return (
    <div className="operator-backdrop" role="presentation" onMouseDown={(event) => { if (event.target === event.currentTarget) onClose(); }}>
      <form className="operator-dialog contribution-dialog" onSubmit={handleSubmit} role="dialog" aria-modal="true" aria-labelledby="contribution-title">
        <h2 id="contribution-title">{reloginAccountID ? reloginProvider === "antigravity" ? "Relogin / revalidate account" : "Relogin account" : "Add a pool account"}</h2>
        <p>{reloginAccountID
          ? reloginProvider === "zai"
            ? "Sign in with the same Z.ai account. The pool account stays the same and switches to project access tokens; no key is stored."
            : "Sign in with the same upstream account to replace its credentials. The pool account stays the same."
          : "This account is private by default. Operators can explicitly activate their own access. Changes are recorded; you can inspect the latest activation for each operator."}</p>
        {!reloginAccountID && <div className="contribution-providers" aria-label="Provider">
          {CONTRIBUTION_PROVIDERS.map((candidate) => <button type="button" key={candidate.id} className={provider === candidate.id ? "active" : ""} disabled={busy} aria-pressed={provider === candidate.id} onClick={() => choose(candidate.id as ContributableProvider)}>{candidate.label}</button>)}
        </div>}
        {provider === "qwen" ? <QwenLogin onLinked={onAdded} /> : selected.mode === "oauth" ? (
          <div className="contribution-oauth">
            {!oauth ? (
              <button type="button" className="oauth-launch" disabled={busy} onClick={() => void startOAuth()}>{busy ? "Opening…" : `Sign in to ${selected.label}`}</button>
            ) : (
              <>
                <a href={oauth.url} target="_blank" rel="noreferrer">Open sign-in page</a>
                {provider === "claude" && <p id="claude-code-help">After signing in, copy the full authentication code shown by Claude (including the # and everything after it) and paste it here.</p>}
                {provider === "zai" ? <p>Finish signing in on the Z.ai page. Your Coding Plan will be checked automatically.</p> : <label className="contribution-field"><span>{provider === "claude" ? "Claude authentication code" : "Authorization code or callback URL"}</span><input value={credential} onChange={(event) => setCredential(event.target.value)} aria-describedby={provider === "claude" ? "claude-code-help" : undefined} placeholder={provider === "claude" ? "code#state" : undefined} autoFocus autoComplete="off" spellCheck={false} required /></label>}
              </>
            )}
          </div>
        ) : selected.mode === "json" ? (
          <label className="contribution-field"><span>Grok auth JSON</span><textarea value={credential} onChange={(event) => setCredential(event.target.value)} autoFocus spellCheck={false} required /></label>
        ) : (
          <label className="contribution-field"><span>{provider === "zai_key" || provider === "qwen_key" ? selected.label : `${selected.label} API key`}</span><input type="password" value={credential} onChange={(event) => setCredential(event.target.value)} autoFocus autoComplete="off" required /></label>
        )}
        {error && <div className="access-error" role="alert">{error}</div>}
        <div><button type="button" onClick={onClose}>Cancel</button>{(selected.mode !== "oauth" || oauth) && provider !== "zai" && provider !== "qwen" && <button className="gold-button" disabled={busy}>{busy ? reloginAccountID ? "Saving…" : "Adding…" : reloginAccountID ? "Save credentials" : "Add to pool"}</button>}</div>
      </form>
    </div>
  );
}
