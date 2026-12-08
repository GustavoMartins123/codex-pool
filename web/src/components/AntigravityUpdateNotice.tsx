import { useEffect, useState } from "react";
import type { AntigravityClientStatus } from "../types";

export const ANTIGRAVITY_NOTICE_MS = 12_000;

const noticeKey = (version: string) => `antigravity-update-notice:${version}`;

// AntigravityUpdateNotice tells the operator, once per release and browser
// session, that the Antigravity CLI published a version newer than the one the
// pool advertises upstream. It dismisses itself after ANTIGRAVITY_NOTICE_MS.
export function AntigravityUpdateNotice({ client }: { client?: AntigravityClientStatus | null }) {
  const latest = client?.update_available ? client.latest_version ?? "" : "";
  const [shown, setShown] = useState("");

  useEffect(() => {
    if (!latest) return;
    try {
      if (sessionStorage.getItem(noticeKey(latest))) return;
      sessionStorage.setItem(noticeKey(latest), "shown");
    } catch {
      // Without session storage the notice shows on each load.
    }
    setShown(latest);
  }, [latest]);

  useEffect(() => {
    if (!shown) return;
    const timer = window.setTimeout(() => setShown(""), ANTIGRAVITY_NOTICE_MS);
    return () => window.clearTimeout(timer);
  }, [shown]);

  if (!shown || !client) return null;
  return (
    <div className="signal-toast" role="status" aria-live="polite">
      <strong>Antigravity CLI {shown} is out</strong>
      <span>
        Requests still identify as {client.pinned_version}
        {client.pinned_cl ? ` (cl ${client.pinned_cl})` : ""}. Move the pinned version and changelist together.
      </span>
      <button type="button" onClick={() => setShown("")}>Dismiss</button>
    </div>
  );
}
