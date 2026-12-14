import { useEffect, useState } from "react";

export const ANTIGRAVITY_NOTICE_MS = 12_000;

const noticeKey = (version: string) => `antigravity-update-notice:${version}`;

export type AntigravityUpdateNoticeViewModel = {
  shown: string;
  dismiss: () => void;
};

export function useAntigravityUpdateNoticeViewModel(latest: string): AntigravityUpdateNoticeViewModel {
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

  return { shown, dismiss: () => setShown("") };
}
