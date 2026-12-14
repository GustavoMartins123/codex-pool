import type { AntigravityClientStatus } from "../types";
import {
  ANTIGRAVITY_NOTICE_MS,
  useAntigravityUpdateNoticeViewModel,
} from "./AntigravityUpdateNotice.viewmodel";

export { ANTIGRAVITY_NOTICE_MS } from "./AntigravityUpdateNotice.viewmodel";

// AntigravityUpdateNotice tells the operator, once per release and browser
// session, that the Antigravity CLI published a version newer than the one the
// pool advertises upstream. It dismisses itself after ANTIGRAVITY_NOTICE_MS.
export function AntigravityUpdateNotice({ client }: { client?: AntigravityClientStatus | null }) {
  const latest = client?.update_available ? client.latest_version ?? "" : "";
  const { shown, dismiss } = useAntigravityUpdateNoticeViewModel(latest);

  if (!shown || !client) return null;
  return (
    <div className="signal-toast" role="status" aria-live="polite">
      <strong>Antigravity CLI {shown} is out</strong>
      <span>
        Requests still identify as {client.pinned_version}
        {client.pinned_cl ? ` (cl ${client.pinned_cl})` : ""}. Move the pinned version and changelist together.
      </span>
      <button type="button" onClick={dismiss}>Dismiss</button>
    </div>
  );
}
