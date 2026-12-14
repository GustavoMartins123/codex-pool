import { type CSSProperties, type FormEvent } from "react";
import { WORKSPACE_COLORS, WORKSPACE_COLOR_NAMES } from "../workspaceGroups";
import { classNames } from "../ui";
import { useWorkspaceLabelEditorViewModel } from "./WorkspaceLabelEditor.viewmodel";

export function WorkspaceLabelEditor({ workspaceID, name, color, onSaved, onCancel }: {
  workspaceID: string;
  name?: string;
  color?: string;
  onSaved: () => Promise<void>;
  onCancel?: () => void;
}) {
  const { draftName, draftColor, saving, error, setDraftName, setDraftColor, submit, clear } =
    useWorkspaceLabelEditorViewModel({ workspaceID, name, color, onSaved, onCancel });
  const handleSubmit = (event: FormEvent) => {
    event.preventDefault();
    void submit();
  };

  return (
    <form className="workspace-editor" onSubmit={handleSubmit} aria-label="Workspace label">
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
        {(name || color) && <button type="button" disabled={saving} onClick={() => void clear()}>Clear</button>}
        {onCancel && <button type="button" disabled={saving} onClick={onCancel}>Cancel</button>}
      </div>
      {error && <small className="workspace-editor-error" role="alert">{error}</small>}
    </form>
  );
}
