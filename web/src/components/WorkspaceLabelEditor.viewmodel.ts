import { useCallback, useState } from "react";
import { saveWorkspaceLabel } from "../api";

export type WorkspaceLabel = { name: string; color: string };

export type WorkspaceLabelEditorViewModel = {
  draftName: string;
  draftColor: string;
  saving: boolean;
  error: string | null;
  setDraftName: (value: string) => void;
  setDraftColor: (value: string) => void;
  submit: () => Promise<void>;
  clear: () => Promise<void>;
};

export function useWorkspaceLabelEditorViewModel({
  workspaceID,
  name,
  color,
  onSaved,
  onCancel,
}: {
  workspaceID: string;
  name?: string;
  color?: string;
  onSaved: () => Promise<void>;
  onCancel?: () => void;
}): WorkspaceLabelEditorViewModel {
  const [draftName, setDraftName] = useState(name ?? "");
  const [draftColor, setDraftColor] = useState(color ?? "");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const save = useCallback(async (label: WorkspaceLabel) => {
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
  }, [onCancel, onSaved, workspaceID]);

  const submit = useCallback(
    () => save({ name: draftName.trim(), color: draftColor }),
    [draftColor, draftName, save],
  );
  const clear = useCallback(() => save({ name: "", color: "" }), [save]);

  return { draftName, draftColor, saving, error, setDraftName, setDraftColor, submit, clear };
}
