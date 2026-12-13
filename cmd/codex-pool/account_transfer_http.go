package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"codex-pool-proxy/internal/httpwire"
)

func (h *proxyHandler) handleAccountsExport(w http.ResponseWriter, r *http.Request) {
	if h.passport == nil || h.pool == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "account authority unavailable")
		return
	}
	file := h.exportAccounts(providerContributionActor(r))
	envelope, err := sealAccountsExport(file, h.passportConfig.jwtSecret)
	if err != nil || file.Signature == "" {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, errExportSigningUnavailable.Error())
		return
	}
	h.recordAdminAudit(r, "accounts.export", "", fmt.Sprintf("%d accounts", len(file.Accounts)))
	noStore(w)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="codex-pool-accounts.json"`)
	json.NewEncoder(w).Encode(envelope)
}

func (h *proxyHandler) handleAccountsImport(w http.ResponseWriter, r *http.Request) {
	if h.passport == nil || h.pool == nil || h.cfg == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "account authority unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var envelope accountsExportEnvelope
	if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	file, err := openAccountsExport(envelope, h.passportConfig.jwtSecret)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errExportSigningUnavailable) {
			status = http.StatusServiceUnavailable
		}
		httpwire.RespondJSONError(w, status, err.Error())
		return
	}
	if file.Format != accountsExportFormat || file.Version != accountsExportVersion {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "the account export holds a list this pool does not know")
		return
	}
	if len(file.Accounts) > maxImportedAccounts {
		httpwire.RespondJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("an import holds at most %d accounts", maxImportedAccounts))
		return
	}
	if err := verifyAccountsExport(file, h.passportConfig.jwtSecret); err != nil {
		httpwire.RespondJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	result, err := h.importAccounts(providerContributionActor(r), file.Accounts)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := h.reloadAccounts(); err != nil {
		httpwire.RespondJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.recordAdminAudit(r, "accounts.import", "", fmt.Sprintf("%d imported, %d skipped, %d invalid", len(result.Imported), len(result.Skipped), len(result.Invalid)))
	httpwire.RespondJSON(w, result)
}
