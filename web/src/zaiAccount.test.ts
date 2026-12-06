import { expect, it } from "vitest";
import { zaiAccountHint, zaiAccountSummary, zaiCanRelogin } from "./zaiAccount";

it("names each kind of Z.ai account with its plan", () => {
  expect(zaiAccountSummary({ zai_auth: "oauth_pat", plan_level: "pro" })).toBe("Z.ai sign-in · project access tokens · Coding Plan Pro");
  expect(zaiAccountSummary({ zai_auth: "oauth" })).toBe("Z.ai sign-in · legacy copied key");
  expect(zaiAccountSummary({ zai_auth: "api_key", plan_level: "lite" })).toBe("Z.ai API key · Coding Plan Lite");
  expect(zaiAccountSummary({})).toBeNull();
});

it("offers relogin only to accounts linked by sign-in", () => {
  expect(zaiCanRelogin({ zai_auth: "oauth_pat" })).toBe(true);
  expect(zaiCanRelogin({ zai_auth: "oauth" })).toBe(true);
  expect(zaiCanRelogin({ zai_auth: "api_key" })).toBe(false);
});

it("explains a refused sign-in and the legacy migration", () => {
  expect(zaiAccountHint({ zai_auth: "oauth_pat", needs_login: true, dead: true })).toContain("Relogin account");
  expect(zaiAccountHint({ zai_auth: "oauth" })).toContain("project access tokens");
  expect(zaiAccountHint({ zai_auth: "oauth_pat" })).toBeNull();
  expect(zaiAccountHint({ zai_auth: "api_key" })).toBeNull();
});
