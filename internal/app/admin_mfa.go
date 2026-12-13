package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/akz142857/Halro/internal/adminauth"
	"github.com/akz142857/Halro/internal/audit"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/id"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/go-chi/chi/v5"
)

type adminMFAPublicAuthenticator struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Type       string     `json:"type"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Revision   uint64     `json:"revision"`
}

func newAdminMFAAuditIntent(username, action, targetType, targetID string) (domain.AdminMFAAuditIntent, error) {
	eventID, err := id.New("aud")
	if err != nil {
		return domain.AdminMFAAuditIntent{}, err
	}
	return domain.AdminMFAAuditIntent{EventID: eventID, OccurredAt: time.Now().UTC(), ActorID: username, Action: action, TargetType: targetType, TargetID: targetID}, nil
}

func (r *Runtime) deliverAdminMFAAuditIntent(ctx context.Context, intent domain.AdminMFAAuditIntent) error {
	if _, err := r.audit.Append(ctx, audit.Event{EventID: intent.EventID, OccurredAt: intent.OccurredAt, ActorType: "admin_user", ActorID: intent.ActorID, Action: intent.Action, TargetType: intent.TargetType, TargetID: intent.TargetID, Outcome: "success"}); err != nil {
		return err
	}
	if err := checkpointAudit(r.store, r.audit.Summary()); err != nil {
		return err
	}
	return r.store.ClearPendingAdminMFAAudit(ctx, intent.ActorID, intent.EventID)
}

func (r *Runtime) drainAdminMFAAuditIntents(ctx context.Context) error {
	intents, err := r.store.ListPendingAdminMFAAudits(ctx)
	if err != nil {
		return err
	}
	for _, intent := range intents {
		if err = r.deliverAdminMFAAuditIntent(ctx, intent); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runtime) activeAdminMFA(ctx context.Context, username string) ([]domain.AdminMFAAuthenticator, error) {
	all, err := r.store.ListAdminMFAAuthenticators(ctx, username)
	if err != nil {
		return nil, err
	}
	active := make([]domain.AdminMFAAuthenticator, 0, len(all))
	for _, a := range all {
		if a.Status == domain.AdminMFAStatusActive {
			active = append(active, a)
		}
	}
	return active, nil
}

func (r *Runtime) getAdminMFA(w http.ResponseWriter, req *http.Request) {
	admin := req.Context().Value(adminContextKey{}).(adminRequestContext)
	active, err := r.activeAdminMFA(req.Context(), admin.session.Username)
	if err != nil {
		adminStoreError(w)
		return
	}
	items := make([]adminMFAPublicAuthenticator, 0, len(active))
	for _, a := range active {
		items = append(items, adminMFAPublicAuthenticator{a.ID, a.Name, a.Type, a.CreatedAt, a.LastUsedAt, a.Revision})
	}
	remaining, err := r.store.CountUnusedAdminMFARecoveryCodes(req.Context(), admin.session.Username)
	if err != nil {
		adminStoreError(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled": len(items) > 0, "policy": r.config.Admin.MFAPolicy,
		"required":       r.config.Admin.MFARequiredForRole(admin.role),
		"authenticators": items, "recovery_codes_remaining": remaining,
	})
}

func (r *Runtime) createAdminMFAAuthenticator(w http.ResponseWriter, req *http.Request) {
	admin := req.Context().Value(adminContextKey{}).(adminRequestContext)
	var input struct {
		Name            string `json:"name"`
		CurrentPassword string `json:"current_password"`
		Code            string `json:"code"`
	}
	if decodeAdminJSON(req, &input) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request"})
		return
	}
	user, err := r.store.GetAdminUser(req.Context(), admin.session.Username)
	password := []byte(input.CurrentPassword)
	active, activeErr := r.activeAdminMFA(req.Context(), admin.session.Username)
	if activeErr != nil {
		adminStoreError(w)
		return
	}
	ok, answered := r.guardAdminCredentialCheck(w, admin.session.Username, "mfa_authenticator_create", func() bool {
		if err != nil || !adminauth.VerifyPassword(user, password) {
			return false
		}
		if len(active) == 0 {
			return true
		}
		_, verified := r.verifyAnyTOTP(req.Context(), active, input.Code, time.Now())
		return verified
	})
	if !ok {
		if !answered {
			writeJSON(w, 401, map[string]string{"error": "invalid credentials"})
		}
		return
	}
	if len(active) >= 5 {
		writeJSON(w, 409, map[string]string{"error": "authenticator limit reached"})
		return
	}
	all, err := r.store.ListAdminMFAAuthenticators(req.Context(), user.Username)
	if err != nil {
		adminStoreError(w)
		return
	}
	for _, previous := range all {
		if previous.Status == domain.AdminMFAStatusPending {
			previous.Status = domain.AdminMFAStatusRevoked
			clear(previous.SecretCiphertext)
			previous.SecretCiphertext = nil
			if _, err := r.store.PutAdminMFAAuthenticator(req.Context(), previous, previous.Revision); err != nil {
				adminStoreError(w)
				return
			}
		}
	}
	authID, err := id.New("mfa")
	if err != nil {
		adminStoreError(w)
		return
	}
	secret, err := adminauth.NewTOTPSecret()
	if err != nil {
		adminStoreError(w)
		return
	}
	defer clear(secret)
	ciphertext, err := r.vault.EncryptAdminMFA(authID, user.Username, secret)
	if err != nil {
		adminStoreError(w)
		return
	}
	now := time.Now().UTC()
	expiry := now.Add(10 * time.Minute)
	value := domain.AdminMFAAuthenticator{ID: authID, Username: user.Username, Name: strings.TrimSpace(input.Name), Type: domain.AdminMFATypeTOTP, SecretCiphertext: ciphertext, Status: domain.AdminMFAStatusPending, CreatedAt: now, ExpiresAt: &expiry}
	stored, err := r.store.PutAdminMFAAuthenticator(req.Context(), value, 0)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid authenticator"})
		return
	}
	if err = r.appendAdminAudit("admin_user", user.Username, "admin.mfa.enrollment.started", "admin_mfa_authenticator", authID, "success", ""); err != nil {
		adminStoreError(w)
		return
	}
	writeJSON(w, 201, map[string]any{"id": stored.ID, "name": stored.Name, "secret": adminauth.TOTPSecretBase32(secret), "otpauth_uri": adminauth.TOTPUri("Halro", user.Username, secret), "expires_at": expiry, "revision": stored.Revision})
}

func (r *Runtime) confirmAdminMFAAuthenticator(w http.ResponseWriter, req *http.Request) {
	admin := req.Context().Value(adminContextKey{}).(adminRequestContext)
	var input struct {
		Code string `json:"code"`
	}
	if decodeAdminJSON(req, &input) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request"})
		return
	}
	a, err := r.store.GetAdminMFAAuthenticator(req.Context(), admin.session.Username, chi.URLParam(req, "id"))
	if err != nil || a.Status != domain.AdminMFAStatusPending || a.ExpiresAt == nil || !time.Now().Before(*a.ExpiresAt) {
		writeJSON(w, 404, map[string]string{"error": "authenticator not found"})
		return
	}
	secret, err := r.vault.DecryptAdminMFA(a.ID, a.Username, a.SecretCiphertext)
	if err != nil {
		adminStoreError(w)
		return
	}
	defer clear(secret)
	step, ok := adminauth.VerifyTOTP(secret, input.Code, time.Now(), 0)
	if !ok {
		writeJSON(w, 401, map[string]string{"error": "invalid credentials"})
		return
	}
	now := time.Now().UTC()
	recovery, records, err := newRecoveryCodes(a.Username, 1)
	if err != nil {
		adminStoreError(w)
		return
	}
	intent, err := newAdminMFAAuditIntent(a.Username, "admin.mfa.authenticator.added", "admin_mfa_authenticator", a.ID)
	if err != nil {
		adminStoreError(w)
		return
	}
	rotatedUser, first, err := r.store.ConfirmAdminMFAEnrollment(req.Context(), a.Username, a.ID, step, now, 5, records, intent)
	if err != nil {
		adminStoreError(w)
		return
	}
	if !first {
		recovery = nil
	}
	if err := r.installRotatedAdminSession(req.Context(), w, rotatedUser); err != nil {
		adminStoreError(w)
		return
	}
	if err = r.deliverAdminMFAAuditIntent(req.Context(), intent); err != nil {
		adminStoreError(w)
		return
	}
	writeJSON(w, 200, map[string]any{"status": "enabled", "recovery_codes": recovery})
}

func (r *Runtime) completeAdminMFATOTP(w http.ResponseWriter, req *http.Request) {
	var in struct {
		ChallengeToken string `json:"challenge_token"`
		Code           string `json:"code"`
	}
	if decodeAdminJSON(req, &in) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request"})
		return
	}
	r.completeMFA(w, req, in.ChallengeToken, in.Code, false)
}
func (r *Runtime) completeAdminMFARecovery(w http.ResponseWriter, req *http.Request) {
	var in struct {
		ChallengeToken string `json:"challenge_token"`
		RecoveryCode   string `json:"recovery_code"`
	}
	if decodeAdminJSON(req, &in) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request"})
		return
	}
	r.completeMFA(w, req, in.ChallengeToken, in.RecoveryCode, true)
}

func (r *Runtime) cancelAdminMFAChallenge(w http.ResponseWriter, req *http.Request) {
	if !r.adminSameOrigin(req) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "origin rejected"})
		return
	}
	var input struct {
		ChallengeToken string `json:"challenge_token"`
	}
	if decodeAdminJSON(req, &input) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	hash, err := adminauth.HashChallengeToken(input.ChallengeToken)
	if err == nil {
		if err := r.store.DeleteAdminMFAChallenge(req.Context(), hash); err != nil {
			adminStoreError(w)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

func (r *Runtime) completeMFA(w http.ResponseWriter, req *http.Request, token, code string, recovery bool) {
	allowed, _ := r.allowAdminLogin(req.RemoteAddr, r.clockNow())
	if !allowed || !r.adminSameOrigin(req) {
		writeJSON(w, 403, map[string]string{"error": "authentication failed"})
		return
	}
	hash, err := adminauth.HashChallengeToken(token)
	if err != nil {
		writeJSON(w, 401, map[string]string{"error": "invalid credentials"})
		return
	}
	challenge, err := r.store.ClaimAdminMFAChallenge(req.Context(), hash, time.Now())
	if err != nil {
		writeJSON(w, 401, map[string]string{"error": "invalid credentials"})
		return
	}
	user, err := r.store.GetAdminUser(req.Context(), challenge.Username)
	if err != nil || user.SessionGeneration != challenge.SessionGeneration {
		_ = r.store.DeleteAdminMFAChallenge(context.Background(), hash)
		writeJSON(w, 401, map[string]string{"error": "invalid credentials"})
		return
	}
	recoveryRemaining := 0
	// The second factor gets the same per-account budget and the same audit
	// trail the password already has. Without them the challenge is the one
	// credential in the system that can be guessed without leaving a trace:
	// the per-challenge attempt counter is no bound at all when challenges are
	// free to mint, and the only other limit is per source address, so a
	// guesser spread across addresses was neither slowed nor recorded. Password
	// failures were audited from the start; this is the factor that guards the
	// account once the password is already known.
	guarded, answered := r.guardAdminCredentialCheck(w, user.Username, "mfa_login", func() bool {
		if recovery {
			remaining, err := r.store.ConsumeAdminMFARecoveryCode(req.Context(), user.Username, adminauth.RecoveryCodeHash(code), time.Now())
			recoveryRemaining = remaining
			return err == nil
		}
		active, _ := r.activeAdminMFA(req.Context(), user.Username)
		_, verified := r.verifyAnyTOTP(req.Context(), active, code, time.Now())
		return verified
	})
	if !guarded {
		_ = r.store.FailAdminMFAChallenge(context.Background(), hash)
		if !answered {
			writeJSON(w, 401, map[string]string{"error": "invalid credentials"})
		}
		return
	}
	if err = r.store.CompleteAdminMFAChallenge(req.Context(), hash); err != nil {
		adminStoreError(w)
		return
	}
	created, err := r.adminSessions.Create(req.Context(), user, time.Now())
	if err != nil {
		adminStoreError(w)
		return
	}
	action := "admin.mfa.login.success"
	if recovery {
		action = "admin.mfa.recovery_code.used"
	}
	if err = r.appendAdminAudit("admin_user", user.Username, action, "admin_session", "", "success", ""); err != nil {
		_ = r.adminSessions.Revoke(context.Background(), created.Token)
		adminStoreError(w)
		return
	}
	r.setAdminCookie(w, created.Token, created.Session.AbsoluteExpiresAt)
	writeJSON(w, 200, map[string]any{"username": user.Username, "role": user.Role, "csrf_token": created.CSRFToken, "locale": domain.NormalizeLocalePreference(user.Locale), "appearance": domain.NormalizeAppearance(user.Appearance), "absolute_expires_at": created.Session.AbsoluteExpiresAt, "idle_expires_at": created.Session.IdleExpiresAt, "recovery_codes_remaining": recoveryRemaining})
}

func (r *Runtime) cancelPendingAdminMFAAuthenticator(w http.ResponseWriter, req *http.Request) {
	admin := req.Context().Value(adminContextKey{}).(adminRequestContext)
	a, err := r.store.GetAdminMFAAuthenticator(req.Context(), admin.session.Username, chi.URLParam(req, "id"))
	if err != nil || a.Status != domain.AdminMFAStatusPending {
		writeJSON(w, 404, map[string]string{"error": "authenticator not found"})
		return
	}
	a.Status, a.SecretCiphertext = domain.AdminMFAStatusRevoked, nil
	if _, err = r.store.PutAdminMFAAuthenticator(req.Context(), a, a.Revision); err != nil {
		adminStoreError(w)
		return
	}
	if err = r.appendAdminAudit("admin_user", a.Username, "admin.mfa.enrollment.cancelled", "admin_mfa_authenticator", a.ID, "success", ""); err != nil {
		adminStoreError(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

func (r *Runtime) verifyAnyTOTP(ctx context.Context, active []domain.AdminMFAAuthenticator, code string, now time.Time) (string, bool) {
	r.adminLoginMu.Lock()
	defer r.adminLoginMu.Unlock()
	watermarks, err := readTOTPWatermarks(r.config)
	if err != nil {
		return "", false
	}
	for _, a := range active {
		secret, err := r.vault.DecryptAdminMFA(a.ID, a.Username, a.SecretCiphertext)
		if err != nil {
			continue
		}
		floor := max(a.LastAcceptedTimeStep, watermarks[a.ID])
		step, ok := adminauth.VerifyTOTP(secret, code, now, floor)
		clear(secret)
		if ok && r.store.AcceptAdminMFATimeStep(ctx, a.Username, a.ID, step, now) == nil {
			if watermarks[a.ID] > 0 || r.replication != nil {
				watermarks[a.ID] = step
				_ = writeTOTPWatermarks(r.config, watermarks)
			}
			return a.ID, true
		}
	}
	return "", false
}

func (r *Runtime) replaceRecoveryCodes(ctx context.Context, username string, generation uint64) ([]string, error) {
	displays, records, err := newRecoveryCodes(username, generation)
	if err != nil {
		return nil, err
	}
	return displays, r.store.ReplaceAdminMFARecoveryCodes(ctx, username, records)
}

func newRecoveryCodes(username string, generation uint64) ([]string, []domain.AdminMFARecoveryCode, error) {
	displays := make([]string, 10)
	records := make([]domain.AdminMFARecoveryCode, 10)
	now := time.Now().UTC()
	for i := range records {
		display, hash, err := adminauth.NewRecoveryCode()
		if err != nil {
			return nil, nil, err
		}
		codeID, err := id.New("mrc")
		if err != nil {
			return nil, nil, err
		}
		displays[i] = display
		records[i] = domain.AdminMFARecoveryCode{ID: codeID, Username: username, CodeHash: hash, CreatedAt: now, Generation: generation}
	}
	return displays, records, nil
}

func (r *Runtime) rotateAdminIdentity(ctx context.Context, w http.ResponseWriter, username string) error {
	user, err := r.store.RotateAdminIdentity(ctx, username)
	if err != nil {
		return err
	}
	return r.installRotatedAdminSession(ctx, w, user)
}

func (r *Runtime) installRotatedAdminSession(ctx context.Context, w http.ResponseWriter, user domain.AdminUser) error {
	created, err := r.adminSessions.Create(ctx, user, time.Now())
	if err != nil {
		return err
	}
	r.setAdminCookie(w, created.Token, created.Session.AbsoluteExpiresAt)
	return nil
}

func (r *Runtime) renameAdminMFAAuthenticator(w http.ResponseWriter, req *http.Request) {
	admin := req.Context().Value(adminContextKey{}).(adminRequestContext)
	var in struct {
		Name string `json:"name"`
	}
	if decodeAdminJSON(req, &in) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request"})
		return
	}
	a, err := r.store.GetAdminMFAAuthenticator(req.Context(), admin.session.Username, chi.URLParam(req, "id"))
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": "authenticator not found"})
		return
	}
	a.Name = strings.TrimSpace(in.Name)
	if _, err = r.store.PutAdminMFAAuthenticator(req.Context(), a, a.Revision); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid authenticator"})
		return
	}
	if err = r.appendAdminAudit("admin_user", a.Username, "admin.mfa.authenticator.renamed", "admin_mfa_authenticator", a.ID, "success", ""); err != nil {
		adminStoreError(w)
		return
	}
	writeJSON(w, 200, map[string]string{"status": "renamed"})
}

func (r *Runtime) deleteAdminMFAAuthenticator(w http.ResponseWriter, req *http.Request) {
	admin := req.Context().Value(adminContextKey{}).(adminRequestContext)
	var in struct {
		CurrentPassword string `json:"current_password"`
		Code            string `json:"code"`
	}
	if decodeAdminJSON(req, &in) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request"})
		return
	}
	user, err := r.store.GetAdminUser(req.Context(), admin.session.Username)
	p := []byte(in.CurrentPassword)
	active, activeErr := r.activeAdminMFA(req.Context(), admin.session.Username)
	if activeErr != nil {
		adminStoreError(w)
		return
	}
	target := chi.URLParam(req, "id")
	others := make([]domain.AdminMFAAuthenticator, 0)
	for _, a := range active {
		if a.ID != target {
			others = append(others, a)
		}
	}
	mfaRequired := err == nil && r.config.Admin.MFARequiredForRole(user.Role)
	if len(others) == 0 && mfaRequired {
		ok, answered := r.guardAdminCredentialCheck(w, admin.session.Username, "mfa_authenticator_delete", func() bool {
			return err == nil && adminauth.VerifyPassword(user, p)
		})
		if !ok {
			if !answered {
				writeJSON(w, 401, map[string]string{"error": "invalid credentials"})
			}
			return
		}
		writeJSON(w, 409, map[string]string{"error": "MFA is required"})
		return
	}
	verificationSet := active
	if len(others) > 0 {
		verificationSet = others
	}
	ok, answered := r.guardAdminCredentialCheck(w, admin.session.Username, "mfa_authenticator_delete", func() bool {
		if err != nil || !adminauth.VerifyPassword(user, p) {
			return false
		}
		_, verified := r.verifyAnyTOTP(req.Context(), verificationSet, in.Code, time.Now())
		return verified
	})
	if !ok {
		if !answered {
			writeJSON(w, 401, map[string]string{"error": "invalid credentials"})
		}
		return
	}
	_, err = r.store.GetAdminMFAAuthenticator(req.Context(), user.Username, target)
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": "authenticator not found"})
		return
	}
	intent, err := newAdminMFAAuditIntent(user.Username, "admin.mfa.authenticator.revoked", "admin_mfa_authenticator", target)
	if err != nil {
		adminStoreError(w)
		return
	}
	rotatedUser, err := r.store.RevokeAdminMFAAuthenticatorAndRotate(req.Context(), user.Username, target, mfaRequired, len(others) == 0, intent)
	if err != nil {
		adminStoreError(w)
		return
	}
	if err = r.installRotatedAdminSession(req.Context(), w, rotatedUser); err != nil {
		adminStoreError(w)
		return
	}
	if err = r.deliverAdminMFAAuditIntent(req.Context(), intent); err != nil {
		adminStoreError(w)
		return
	}
	writeJSON(w, 200, map[string]string{"status": "revoked"})
}

func (r *Runtime) regenerateAdminMFARecoveryCodes(w http.ResponseWriter, req *http.Request) {
	admin := req.Context().Value(adminContextKey{}).(adminRequestContext)
	var in struct {
		CurrentPassword string `json:"current_password"`
		Code            string `json:"code"`
	}
	if decodeAdminJSON(req, &in) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request"})
		return
	}
	user, err := r.store.GetAdminUser(req.Context(), admin.session.Username)
	p := []byte(in.CurrentPassword)
	active, activeErr := r.activeAdminMFA(req.Context(), admin.session.Username)
	if activeErr != nil {
		adminStoreError(w)
		return
	}
	ok, answered := r.guardAdminCredentialCheck(w, admin.session.Username, "mfa_recovery_codes_regenerate", func() bool {
		if err != nil || !adminauth.VerifyPassword(user, p) {
			return false
		}
		_, verified := r.verifyAnyTOTP(req.Context(), active, in.Code, time.Now())
		return verified
	})
	if !ok {
		if !answered {
			writeJSON(w, 401, map[string]string{"error": "invalid credentials"})
		}
		return
	}
	codes, records, err := newRecoveryCodes(user.Username, uint64(time.Now().UnixNano()))
	if err != nil {
		adminStoreError(w)
		return
	}
	intent, err := newAdminMFAAuditIntent(user.Username, "admin.mfa.recovery_codes.regenerated", "admin_user", user.Username)
	if err != nil {
		adminStoreError(w)
		return
	}
	rotatedUser, err := r.store.ReplaceAdminMFARecoveryCodesAndRotate(req.Context(), user.Username, records, intent)
	if err != nil {
		adminStoreError(w)
		return
	}
	if err = r.installRotatedAdminSession(req.Context(), w, rotatedUser); err != nil {
		adminStoreError(w)
		return
	}
	if err = r.deliverAdminMFAAuditIntent(req.Context(), intent); err != nil {
		adminStoreError(w)
		return
	}
	writeJSON(w, 200, map[string]any{"recovery_codes": codes})
}

func (r *Runtime) disableAdminMFA(w http.ResponseWriter, req *http.Request) {
	admin := req.Context().Value(adminContextKey{}).(adminRequestContext)
	if r.config.Admin.MFARequiredForRole(admin.role) {
		writeJSON(w, 409, map[string]string{"error": "MFA is required"})
		return
	}
	var in struct {
		CurrentPassword string `json:"current_password"`
		Code            string `json:"code"`
	}
	if decodeAdminJSON(req, &in) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request"})
		return
	}
	user, err := r.store.GetAdminUser(req.Context(), admin.session.Username)
	p := []byte(in.CurrentPassword)
	active, activeErr := r.activeAdminMFA(req.Context(), admin.session.Username)
	if activeErr != nil {
		adminStoreError(w)
		return
	}
	// Hold the same reservation through the atomic recovery-code check.
	// A correct password alone does not complete this verification.
	release := r.reserveCredentialCheck(w, admin.session.Username, "too many failed credential attempts")
	if release == nil {
		return
	}
	if err != nil || !adminauth.VerifyPassword(user, p) {
		r.auditStepUp(admin.session.Username, "failure", "mfa_disable")
		writeJSON(w, 401, map[string]string{"error": "invalid credentials"})
		return
	}
	var recoveryHash *[32]byte
	if _, ok := r.verifyAnyTOTP(req.Context(), active, in.Code, time.Now()); !ok {
		hash := adminauth.RecoveryCodeHash(in.Code)
		recoveryHash = &hash
	}
	intent, err := newAdminMFAAuditIntent(user.Username, "admin.mfa.disabled", "admin_user", user.Username)
	if err != nil {
		release()
		adminStoreError(w)
		return
	}
	rotatedUser, err := r.store.DisableAdminMFAAndRotate(req.Context(), user.Username, recoveryHash, intent)
	if err != nil {
		if errors.Is(err, boltstore.ErrNotFound) {
			r.auditStepUp(user.Username, "failure", "mfa_disable")
			writeJSON(w, 401, map[string]string{"error": "invalid credentials"})
			return
		}
		release()
		adminStoreError(w)
		return
	}
	release()
	if err = r.installRotatedAdminSession(req.Context(), w, rotatedUser); err != nil {
		adminStoreError(w)
		return
	}
	if err = r.deliverAdminMFAAuditIntent(req.Context(), intent); err != nil {
		adminStoreError(w)
		return
	}
	writeJSON(w, 200, map[string]string{"status": "disabled"})
}
