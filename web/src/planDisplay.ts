type PlanFields = { plan_type?: string; plan_name?: string; plan_sharing?: string } | null | undefined;

// planLabel names the plan the way the provider does ("Google AI Ultra") and
// falls back to the plan id the pool stores.
export function planLabel(account: PlanFields): string {
  return account?.plan_name?.trim() || account?.plan_type?.trim() || "unknown plan";
}

// familyPlan marks an account whose plan comes from someone else's Google One
// family subscription. Google reports the family's plan for every member, so
// the operator records which accounts hold it that way.
export function familyPlan(account: PlanFields): boolean {
  return account?.plan_sharing === "family";
}
