import { useCallback, useEffect, useRef, useState } from "react";
import {
  loadOperatorAccess,
  loadOperatorAccounts,
  setContributionPermission,
  setOperatorAccountAccess,
  type OperatorAccount,
  type OperatorAccessEntry,
} from "../governance-api";

type MemberContributionPermissionOptions = {
  principalID: string;
  allowed: boolean;
  onChanged: () => Promise<void>;
};

export function useMemberContributionPermissionViewModel({
  principalID,
  allowed,
  onChanged,
}: MemberContributionPermissionOptions) {
  const [busy, setBusy] = useState(false);
  const [enabled, setEnabled] = useState(allowed);
  const [error, setError] = useState("");

  useEffect(() => setEnabled(allowed), [allowed]);

  const change = useCallback(async (next: boolean) => {
    setBusy(true);
    setError("");
    try {
      setEnabled(await setContributionPermission(principalID, next));
      await onChanged();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : "Unable to update account registration permission");
    } finally {
      setBusy(false);
    }
  }, [onChanged, principalID]);

  return { busy, enabled, error, change };
}

type OperatorAccountRowOptions = {
  account: OperatorAccount;
  onSaved: (value: OperatorAccount) => void;
};

export function useOperatorAccountRowViewModel({ account, onSaved }: OperatorAccountRowOptions) {
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const submit = useCallback(async () => {
    setBusy(true);
    setError("");
    try {
      onSaved(await setOperatorAccountAccess(account, !account.enabled, reason.trim()));
      setReason("");
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : "Unable to update your account access");
    } finally {
      setBusy(false);
    }
  }, [account, onSaved, reason]);

  return { reason, setReason, busy, error, submit };
}

export function useOperatorAccountsViewModel(ownerID: string) {
  const [accounts, setAccounts] = useState<OperatorAccount[] | null>(null);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);
  const version = useRef(0);

  useEffect(() => () => {
    version.current++;
  }, [ownerID]);

  const load = useCallback(async () => {
    const current = ++version.current;
    setLoading(true);
    setAccounts(null);
    setError("");
    try {
      const value = await loadOperatorAccounts(ownerID);
      if (current === version.current) setAccounts(value);
    } catch (cause) {
      if (current === version.current) {
        setError(cause instanceof Error ? cause.message : "Unable to load private accounts");
      }
    } finally {
      if (current === version.current) setLoading(false);
    }
  }, [ownerID]);

  const updateAccount = useCallback((value: OperatorAccount) => {
    setAccounts(current => current?.map(item =>
      item.provider === value.provider && item.id === value.id ? value : item,
    ) ?? null);
  }, []);

  return { accounts, error, loading, load, updateAccount };
}

export function useOwnedAccountOperatorAccessViewModel(provider: string, id: string) {
  const [entries, setEntries] = useState<OperatorAccessEntry[] | null>(null);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);
  const version = useRef(0);

  useEffect(() => () => {
    version.current++;
  }, [id, provider]);

  const load = useCallback(async () => {
    const current = ++version.current;
    setEntries(null);
    setLoading(true);
    setError("");
    try {
      const value = await loadOperatorAccess(provider, id);
      if (current === version.current) setEntries(value);
    } catch (cause) {
      if (current === version.current) {
        setError(cause instanceof Error ? cause.message : "Unable to load operator access");
      }
    } finally {
      if (current === version.current) setLoading(false);
    }
  }, [id, provider]);

  return { entries, error, loading, load };
}
