import type { AdminAccount } from "./types";

type ZAIAccountView = Partial<Pick<AdminAccount, "zai_auth" | "plan_level" | "needs_login" | "dead">>;

const AUTH_LABELS = {
  oauth_pat: "Z.ai sign-in · project access tokens",
  oauth: "Z.ai sign-in · legacy copied key",
  api_key: "Z.ai API key",
} as const;

export function zaiAccountSummary(account: ZAIAccountView): string | null {
  if (!account.zai_auth) return null;
  const level = account.plan_level?.trim();
  const plan = level ? ` · Coding Plan ${level.charAt(0).toUpperCase()}${level.slice(1)}` : "";
  return `${AUTH_LABELS[account.zai_auth]}${plan}`;
}

export function zaiCanRelogin(account: ZAIAccountView): boolean {
  return account.zai_auth === "oauth_pat" || account.zai_auth === "oauth";
}

export function zaiAccountHint(account: ZAIAccountView): string | null {
  if (account.needs_login) return "Z.ai refused this sign-in, so the account no longer serves requests. Use Relogin account and sign in with the same Z.ai account.";
  if (account.zai_auth === "oauth") return "Z.ai no longer hands out key secrets. Relogin once to switch this account to project access tokens.";
  return null;
}
