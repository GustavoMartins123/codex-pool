import { useEffect, useRef, useState } from "react";
import { authorizeQwenLogin, completeQwenLogin, startQwenLogin } from "../api";

export type QwenLoginSession = { id: string; url: string };

export type QwenLoginViewModel = {
  session: QwenLoginSession | null;
  awaitingKey: boolean;
  callbackURL: string;
  linked: boolean;
  apiKey: string;
  busy: boolean;
  error: string;
  start: () => Promise<void>;
  authorize: () => Promise<void>;
  finish: () => Promise<void>;
  setCallbackURL: (value: string) => void;
  setAPIKey: (value: string) => void;
};

export function useQwenLoginViewModel(
  accountID: string | undefined,
  onLinked: () => Promise<void>,
): QwenLoginViewModel {
  const [session, setSession] = useState<QwenLoginSession | null>(null);
  const [awaitingKey, setAwaitingKey] = useState(false);
  const [callbackURL, setCallbackURL] = useState("");
  const [linked, setLinked] = useState(false);
  const [apiKey, setAPIKey] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const mounted = useRef(true);
  const completed = useRef(false);

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  const start = async () => {
    const authorizationWindow = window.open("about:blank", "_blank");
    if (authorizationWindow) authorizationWindow.opener = null;
    setBusy(true);
    setError("");
    try {
      const result = await startQwenLogin(accountID);
      if (!mounted.current) {
        authorizationWindow?.close();
        return;
      }
      if (!result.oauth_url || !result.session_id) throw new Error("Qwen did not return a sign-in session");
      completed.current = false;
      setLinked(false);
      setAwaitingKey(false);
      setAPIKey("");
      setCallbackURL("");
      setSession({ id: result.session_id, url: result.oauth_url });
      authorizationWindow?.location.replace(result.oauth_url);
    } catch (cause) {
      authorizationWindow?.close();
      if (mounted.current) setError(cause instanceof Error ? cause.message : "Could not start Alibaba Cloud sign-in");
    } finally {
      if (mounted.current) setBusy(false);
    }
  };

  const authorize = async () => {
    if (!session || !callbackURL.trim() || busy || completed.current) return;
    setBusy(true);
    setError("");
    try {
      const result = await authorizeQwenLogin(session.id, callbackURL.trim());
      if (!mounted.current) return;
      if (result.status === "awaiting_key" && !accountID) {
        setAwaitingKey(true);
        setCallbackURL("");
      } else if (result.status === "complete") {
        completed.current = true;
        setLinked(true);
        setSession(null);
        setCallbackURL("");
        await onLinked();
      } else {
        setSession(null);
        throw new Error(result.error || "Alibaba Cloud authorization failed");
      }
    } catch (cause) {
      if (mounted.current) setError(cause instanceof Error ? cause.message : "Could not authorize Alibaba Cloud");
    } finally {
      if (mounted.current) setBusy(false);
    }
  };

  const finish = async () => {
    if (!session || !apiKey.trim() || busy || completed.current) return;
    setBusy(true);
    setError("");
    try {
      const result = await completeQwenLogin(session.id, apiKey.trim());
      if (!mounted.current) return;
      if (result.status !== "complete") {
        setSession(null);
        setAwaitingKey(false);
        throw new Error(result.error || "Could not link Qwen account");
      }
      completed.current = true;
      setAPIKey("");
      setLinked(true);
      setSession(null);
      setAwaitingKey(false);
      await onLinked();
    } catch (cause) {
      if (mounted.current) setError(cause instanceof Error ? cause.message : "Could not link Qwen account");
    } finally {
      if (mounted.current) setBusy(false);
    }
  };

  return {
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
  };
}
