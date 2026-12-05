import { type CSSProperties, type FormEvent, useState } from "react";
import { saveWorkspaceLabel } from "../api";
import { WORKSPACE_COLORS, WORKSPACE_COLOR_NAMES } from "../workspaceGroups";
import { classNames } from "../ui";

export function WorkspaceLabelEditor({ workspaceID, name, color, onSaved, onCancel }: {
  workspaceID: string;
  name?: string;
  color?: string;
  onSaved: () => Promise<void>;
  onCancel?: () => void;
}) {
  const [draftName, setDraftName] = useState(name ?? "");
  const [draftColor, setDraftColor] = useState(color ?? "");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const save = async (label: { name: string; color: string }) => {
    setSaving(true);
    setError(null);
    try {
      await saveWorkspaceLabel(workspaceID, label);
      // The label is stored; a failed list refresh must not read as a failed save.
      await onSaved().catch(() => {});
      onCancel?.();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : "Could not save the workspace label");
    } finally {
      setSaving(false);
    }
  };
  const submit = (event: FormEvent) => {
    event.preventDefault();
    void save({ name: draftName.trim(), color: draftColor });
  };

  return (
    <form className="workspace-editor" onSubmit={submit} aria-label="Workspace label">
      <label>
        <span>Workspace name</span>
        <input value={draftName} maxLength={40} onChange={(event) => setDraftName(event.target.value)} placeholder="e.g. Team Alpha" disabled={saving} />
      </label>
      <div className="workspace-swatches" role="radiogroup" aria-label="Workspace color">
        <button type="button" role="radio" aria-checked={draftColor === ""} aria-label="No color" className={classNames("workspace-swatch none", draftColor === "" && "active")} onClick={() => setDraftColor("")} disabled={saving} />
        {WORKSPACE_COLOR_NAMES.map((token) => (
          <button
            key={token}
            type="button"
            role="radio"
            aria-checked={draftColor === token}
            aria-label={token}
            title={token}
            className={classNames("workspace-swatch", draftColor === token && "active")}
            style={{ "--swatch": WORKSPACE_COLORS[token] } as CSSProperties}
            onClick={() => setDraftColor(token)}
            disabled={saving}
          />
        ))}
      </div>
      <div className="workspace-editor-actions">
        <button type="submit" disabled={saving}>{saving ? "Saving…" : "Save"}</button>
        {(name || color) && <button type="button" disabled={saving} onClick={() => void save({ name: "", color: "" })}>Clear</button>}
        {onCancel && <button type="button" disabled={saving} onClick={onCancel}>Cancel</button>}
      </div>
      {error && <small className="workspace-editor-error" role="alert">{error}</small>}
    </form>
  );
}
