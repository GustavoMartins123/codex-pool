import { useEffect, useRef } from "react";
import { PolicyEditorForm } from "./PolicyEditor";
import { sourceLabel, useSharingPolicyCheckViewModel } from "./SharingPolicyCheck.viewmodel";

export function SharingPolicyCheck({ principalID, models, disabled }: { principalID: string; models: string[]; disabled: boolean }) {
  const { loading, error, blockers, editor, recheck, openEditor, closeEditor } = useSharingPolicyCheckViewModel(principalID, models);
  const editorRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!editor) return;
    editorRef.current?.focus({ preventScroll: true });
    editorRef.current?.scrollIntoView?.({ block: "start" });
  }, [editor]);
  return <section className="governance-panel" aria-label="Recipient model policies">
    <strong>Recipient model policies</strong>
    {loading ? <p role="status">Checking user and credential policies…</p> : error ? <p role="alert">Could not verify recipient access: {error}</p> : blockers.length ? <div role="alert">
      <p>Sharing these models does not authorize them through the policies below. Requests using a blocked model will return 403 until the blocking policy is updated.</p>
      <ul>{blockers.map((blocker) => <li key={`${blocker.client}:${blocker.source}`}><strong>{blocker.label} · {sourceLabel(blocker.source)}</strong>: {blocker.denied.join(", ")}. {blocker.target ? <button type="button" disabled={disabled} onClick={() => openEditor(blocker)}>Edit {blocker.target === "client" ? `${blocker.label} credential policy` : "user policy"}</button> : <span>Update this restriction in the server policy configuration.</span>}</li>)}</ul>
    </div> : models.length ? <p>The current user and active credential model policies allow the selected models.</p> : <p>Select granted models to check for policy conflicts.</p>}
    <button type="button" className="quiet-button" disabled={loading || disabled} onClick={recheck}>Recheck recipient policies</button>
    {editor && <div ref={editorRef} tabIndex={-1} role="region" aria-label="Recipient policy editor"><button type="button" disabled={disabled} onClick={closeEditor}>Close recipient policy editor</button><PolicyEditorForm key={`${principalID}:${editor.client}:${editor.target}`} principalID={principalID} initialClientID={editor.client} initialTarget={editor.target} /></div>}
  </section>;
}
