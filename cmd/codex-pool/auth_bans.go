package main

import "codex-pool-proxy/internal/bruteforce"

// newPassportBanStore adapts the Passport-owned database to the ban storage
// contract. The persistence and keying rules live in internal/bruteforce.
func newPassportBanStore(passport *PassportStore, namespace string) bruteforce.BanStore {
	return bruteforce.NewBoltBanStore(passport.db, passport.analyticsSalt, namespace)
}
