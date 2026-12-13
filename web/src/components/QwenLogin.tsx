import { useQwenLoginViewModel } from "./QwenLogin.viewmodel";

export function QwenLogin({ accountID, onLinked }: { accountID?: string; onLinked: () => Promise<void> }) {
  const {
    session,
    awaitingKey,
    callbackURL,
    linked,
    apiKey,
    busy,
    error,
    start,
    authorize,
    finish,
    setCallbackURL,
    setAPIKey,
  } = useQwenLoginViewModel(accountID, onLinked);

  return <div className="contribution-oauth">
    {linked && <p role="status">Alibaba Cloud account linked.</p>}
    {!session ? <button type="button" className="oauth-launch" disabled={busy} onClick={() => void start()}>{busy ? "Opening…" : accountID ? linked ? "Reconnect Alibaba Cloud" : "Sign in to Alibaba Cloud" : "Sign in to Qwen"}</button> : <>
      <a href={session.url} target="_blank" rel="noreferrer">Open Alibaba Cloud sign-in page</a>
      {awaitingKey ? <>
        <p>Alibaba Cloud is authorized. Enter your existing Token Plan API key to enable models. Alibaba only shows existing keys masked.</p>
        <label className="contribution-field"><span>Qwen Token Plan API key</span><input type="password" value={apiKey} onChange={event => setAPIKey(event.target.value)} onKeyDown={event => { if (event.key === "Enter") { event.preventDefault(); void finish(); } }} autoComplete="off" autoFocus /></label>
        <button type="button" className="gold-button" disabled={busy || !apiKey.trim()} onClick={() => void finish()}>{busy ? "Adding…" : "Add to pool"}</button>
      </> : <>
        <p id="qwen-callback-help">After authorizing Alibaba Cloud, copy the full URL from the address bar and paste it here. The local callback page may fail to load; its URL still contains your authorization code.</p>
        <label className="contribution-field"><span>Alibaba Cloud callback URL</span><input value={callbackURL} onChange={event => setCallbackURL(event.target.value)} onKeyDown={event => { if (event.key === "Enter") { event.preventDefault(); void authorize(); } }} aria-describedby="qwen-callback-help" autoComplete="off" spellCheck={false} autoFocus /></label>
        <button type="button" className="gold-button" disabled={busy || !callbackURL.trim()} onClick={() => void authorize()}>{busy ? "Authorizing…" : "Confirm Alibaba Cloud authorization"}</button>
      </>}
      <button type="button" disabled={busy} onClick={() => void start()}>Restart sign-in</button>
    </>}
    {error && <div className="access-error" role="alert">{error}</div>}
  </div>;
}
