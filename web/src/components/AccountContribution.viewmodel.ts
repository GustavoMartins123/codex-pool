import {
  antigravityOAuthStatus,
  contributeAPIKey,
  contributeGrok,
  exchangeAccountOAuth,
  exchangeAntigravityOAuth,
  exchangeAntigravityRelogin,
  exchangeClaudeRelogin,
  exchangeCodexRelogin,
  startAccountOAuth,
  startAntigravityOAuth,
  startAntigravityRelogin,
  startClaudeRelogin,
  startCodexRelogin,
  startZAILogin,
  startZAIRelogin,
  zaiLoginStatus,
  zaiReloginStatus,
} from "../api";
import { useEffect, useRef, useState } from "react";

export type ContributableProvider =
  | "codex"
  | "claude"
  | "antigravity"
  | "kimi"
  | "minimax"
  | "zai"
  | "zai_key"
  | "xiaomi"
  | "grok"
  | "opencode_go"
  | "qwen"
  | "qwen_key"
  | "aistudio";

export type ContributionProvider = {
  id: ContributableProvider;
  label: string;
  mode: "oauth" | "key" | "json";
};

export const CONTRIBUTION_PROVIDERS: ContributionProvider[] = [
  { id: "codex", label: "Codex", mode: "oauth" },
  { id: "claude", label: "Claude", mode: "oauth" },
  { id: "antigravity", label: "Google Antigravity", mode: "oauth" },
  { id: "kimi", label: "Kimi", mode: "key" },
  { id: "minimax", label: "MiniMax", mode: "key" },
  { id: "zai", label: "Z.ai", mode: "oauth" },
  { id: "zai_key", label: "Z.ai API key", mode: "key" },
  { id: "xiaomi", label: "Xiaomi", mode: "key" },
  { id: "grok", label: "Grok", mode: "json" },
  { id: "opencode_go", label: "OpenCode Go", mode: "key" },
  { id: "qwen", label: "Qwen", mode: "oauth" },
  { id: "qwen_key", label: "Qwen API key", mode: "key" },
  { id: "aistudio", label: "Google AI Studio", mode: "key" },
];

export type AccountContributionOAuth = {
  verifier?: string;
  sessionID?: string;
  state?: string;
  url: string;
};

export type AccountContributionViewModel = {
  provider: ContributableProvider;
  credential: string;
  oauth: AccountContributionOAuth | null;
  busy: boolean;
  error: string;
  selected: ContributionProvider;
  choose: (provider: ContributableProvider) => void;
  setCredential: (value: string) => void;
  startOAuth: () => Promise<void>;
  submit: () => Promise<void>;
};

type AccountContributionViewModelOptions = {
  onAdded: () => Promise<void>;
  reloginAccountID?: string;
  reloginProvider: "codex" | "claude" | "antigravity" | "zai";
};

function oauthCode(value: string, expectedState: string | undefined, provider: ContributableProvider) {
  const text = value.trim();
  if (!text) throw new Error("Authorization code is required");
  if (/^https?:/.test(text)) {
    const callback = new URL(text);
    const code = callback.searchParams.get("code");
    if (!code || !expectedState || callback.searchParams.get("state") !== expectedState) {
      throw new Error("Callback does not match this sign-in session");
    }
    return code;
  }
  if (provider === "claude" && text.includes("#")) {
    const separator = text.indexOf("#");
    if (!text.slice(0, separator) || !expectedState || text.slice(separator + 1) !== expectedState) {
      throw new Error("Authorization code does not match this sign-in session. Copy the code from the Claude page opened here.");
    }
  }
  return text;
}

export function useAccountContributionViewModel({
  onAdded,
  reloginAccountID,
  reloginProvider,
}: AccountContributionViewModelOptions): AccountContributionViewModel {
  const [provider, setProvider] = useState<ContributableProvider>(reloginAccountID ? reloginProvider : "codex");
  const [credential, setCredentialState] = useState("");
  const [oauth, setOAuth] = useState<AccountContributionOAuth | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const mounted = useRef(true);
  const oauthCompleted = useRef(false);
  const activeOperation = useRef<AbortController | null>(null);
  const onAddedRef = useRef(onAdded);

  onAddedRef.current = onAdded;

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      activeOperation.current?.abort();
    };
  }, []);

  const isActive = (operation?: AbortController) => {
    return mounted.current && (!operation || !operation.signal.aborted);
  };

  const beginOperation = () => {
    activeOperation.current?.abort();
    const operation = new AbortController();
    activeOperation.current = operation;
    return operation;
  };

  useEffect(() => {
    if (provider !== "antigravity" || !oauth?.sessionID) return;
    const polling = new AbortController();
    let checking = false;
    const timer = window.setInterval(async () => {
      if (checking || !isActive(polling)) return;
      checking = true;
      try {
        const status = await antigravityOAuthStatus(oauth.sessionID!);
        if (!isActive(polling)) return;
        if (status.status === "complete") {
          window.clearInterval(timer);
          if (oauthCompleted.current) return;
          oauthCompleted.current = true;
          await onAddedRef.current();
        } else if (status.status === "error") {
          window.clearInterval(timer);
          setError(status.error || "Google sign-in failed");
        }
      } catch (cause) {
        if (isActive(polling)) {
          window.clearInterval(timer);
          setError(cause instanceof Error ? cause.message : "Google sign-in status failed");
        }
      } finally {
        checking = false;
      }
    }, 1200);
    return () => {
      polling.abort();
      window.clearInterval(timer);
    };
  }, [oauth?.sessionID, provider]);

  useEffect(() => {
    if (provider !== "zai" || !oauth?.sessionID) return;
    const polling = new AbortController();
    let checking = false;
    const timer = window.setInterval(async () => {
      if (checking || !isActive(polling)) return;
      checking = true;
      try {
        const result = reloginAccountID
          ? await zaiReloginStatus(oauth.sessionID!)
          : await zaiLoginStatus(oauth.sessionID!);
        if (!isActive(polling)) return;
        if (result.status === "complete") {
          window.clearInterval(timer);
          if (oauthCompleted.current) return;
          oauthCompleted.current = true;
          await onAddedRef.current();
        } else if (result.status === "error") {
          window.clearInterval(timer);
          setError(result.error || "Z.ai login failed");
        }
      } catch (cause) {
        if (isActive(polling)) {
          window.clearInterval(timer);
          setError(cause instanceof Error ? cause.message : "Z.ai login status failed");
        }
      } finally {
        checking = false;
      }
    }, 2000);
    return () => {
      polling.abort();
      window.clearInterval(timer);
    };
  }, [oauth?.sessionID, provider, reloginAccountID]);

  const choose = (next: ContributableProvider) => {
    if (activeOperation.current && !activeOperation.current.signal.aborted) {
      activeOperation.current.abort();
      activeOperation.current = null;
      setBusy(false);
    }
    oauthCompleted.current = false;
    setProvider(next);
    setCredentialState("");
    setOAuth(null);
    setError("");
  };

  const startOAuth = async () => {
    if (activeOperation.current && !activeOperation.current.signal.aborted) return;
    const authorizationWindow = window.open("about:blank", "_blank");
    if (authorizationWindow && provider !== "antigravity") authorizationWindow.opener = null;
    const operation = beginOperation();
    setBusy(true);
    setError("");
    try {
      const result = provider === "zai"
        ? reloginAccountID
          ? await startZAIRelogin(reloginAccountID)
          : await startZAILogin()
        : provider === "antigravity"
          ? reloginAccountID
            ? await startAntigravityRelogin(reloginAccountID)
            : await startAntigravityOAuth()
          : reloginAccountID
            ? provider === "claude"
              ? await startClaudeRelogin(reloginAccountID)
              : await startCodexRelogin(reloginAccountID)
            : await startAccountOAuth(provider as "codex" | "claude");
      if (!isActive(operation)) {
        authorizationWindow?.close();
        return;
      }
      if (!result.oauth_url || (provider !== "zai" && !result.state) || ((provider === "antigravity" || provider === "zai") ? !result.session_id : !result.verifier)) {
        throw new Error("Provider did not return an OAuth session");
      }
      oauthCompleted.current = false;
      setOAuth({ verifier: result.verifier, sessionID: result.session_id, state: result.state, url: result.oauth_url });
      authorizationWindow?.location.replace(result.oauth_url);
    } catch (cause) {
      authorizationWindow?.close();
      if (isActive(operation)) setError(cause instanceof Error ? cause.message : "Could not start OAuth");
    } finally {
      if (activeOperation.current === operation) {
        activeOperation.current = null;
        if (isActive(operation)) setBusy(false);
      }
    }
  };

  const submit = async () => {
    if (provider === "qwen" || (activeOperation.current && !activeOperation.current.signal.aborted)) return;
    const selected = CONTRIBUTION_PROVIDERS.find((candidate) => candidate.id === provider)!;
    if (selected.mode === "oauth" && !oauth) {
      await startOAuth();
      return;
    }
    const operation = beginOperation();
    setBusy(true);
    setError("");
    try {
      if (selected.mode === "oauth") {
        if (provider === "zai") {
          throw new Error("Finish Z.ai sign-in in the opened page");
        } else if (provider === "antigravity") {
          if (!oauth?.sessionID || !credential.trim()) throw new Error("Paste the authorization code or callback URL");
          if (reloginAccountID) {
            await exchangeAntigravityRelogin(oauth.sessionID, credential, oauth.state!);
          } else {
            await exchangeAntigravityOAuth(oauth.sessionID, credential, oauth.state!);
          }
        } else {
          const code = oauthCode(credential, oauth?.state, provider);
          if (!code || !oauth?.verifier) throw new Error("Paste the authorization code or callback URL");
          if (reloginAccountID) {
            if (provider === "claude") {
              await exchangeClaudeRelogin(code, oauth.verifier);
            } else {
              await exchangeCodexRelogin(code, oauth.verifier);
            }
          } else {
            await exchangeAccountOAuth(provider as "codex" | "claude", code, oauth.verifier);
          }
        }
      } else if (selected.mode === "json") {
        await contributeGrok(credential);
      } else {
        await contributeAPIKey(provider === "zai_key" ? "zai" : provider === "qwen_key" ? "qwen" : provider as "kimi" | "minimax" | "xiaomi" | "opencode_go" | "aistudio", credential);
      }
      if (!isActive(operation)) return;
      setCredentialState("");
      await onAddedRef.current();
    } catch (cause) {
      if (isActive(operation)) setError(cause instanceof Error ? cause.message : "Account contribution failed");
    } finally {
      if (activeOperation.current === operation) {
        activeOperation.current = null;
        if (isActive(operation)) setBusy(false);
      }
    }
  };

  const selected = CONTRIBUTION_PROVIDERS.find((candidate) => candidate.id === provider)!;
  return {
    provider,
    credential,
    oauth,
    busy,
    error,
    selected,
    choose,
    setCredential: setCredentialState,
    startOAuth,
    submit,
  };
}
