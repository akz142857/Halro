package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestMintingAGatewayKeyRequiresStepUp is the criterion correction. Step-up was
// scoped to deletions, which left the single most valuable thing a stolen
// session could do wide open: a Gateway Key is returned in plaintext once,
// stays valid after the Admin session that minted it is revoked, and spends the
// project's budget. That is a strictly better outcome for a thief than any of
// the deletions the gate already covered.
func TestMintingAGatewayKeyRequiresStepUp(t *testing.T) {
	runtime, session := stepUpTestRuntime(t)
	project := createStepUpProject(t, runtime, session)

	mint := func(body map[string]string) *httptest.ResponseRecorder {
		request := adminMutationRequest(t, http.MethodPost,
			"/admin/api/v1/projects/"+project+"/keys", session, body)
		request.Header.Set("Idempotency-Key", "idem-"+body["name"])
		response := httptest.NewRecorder()
		runtime.adminRouter().ServeHTTP(response, request)
		return response
	}

	if status := mint(map[string]string{"name": "no-proof"}).Code; status != http.StatusUnauthorized {
		t.Fatalf("minting without step-up status=%d, want 401", status)
	}
	if status := mint(map[string]string{"name": "wrong", "current_password": "not the admin password"}).Code; status != http.StatusUnauthorized {
		t.Fatalf("minting with a wrong password status=%d, want 401", status)
	}
	response := mint(map[string]string{"name": "proven", "current_password": stepUpTestPassword})
	if response.Code != http.StatusCreated {
		t.Fatalf("minting with the correct password status=%d body=%s", response.Code, response.Body.String())
	}
	// The plaintext still comes back exactly once, so the gate did not cost the
	// property the whole flow exists for.
	var created struct {
		Key string `json:"key"`
	}
	if json.Unmarshal(response.Body.Bytes(), &created) != nil || created.Key == "" {
		t.Fatalf("expected a one-time plaintext key, body=%s", response.Body.String())
	}
}

// TestUnblockingAProjectRequiresStepUp covers the other half of the criterion:
// not only what destroys state, but what switches off a protection currently in
// force. Token Guard blocked a caller for a reason; lifting that is a security
// decision, and a stolen session should not be able to make it alone.
func TestUnblockingAProjectRequiresStepUp(t *testing.T) {
	runtime, session := stepUpTestRuntime(t)
	project := createStepUpProject(t, runtime, session)

	unblock := func(body map[string]string) int {
		request := adminMutationRequest(t, http.MethodPost,
			"/admin/api/v1/projects/"+project+"/unblock", session, body)
		response := httptest.NewRecorder()
		runtime.adminRouter().ServeHTTP(response, request)
		return response.Code
	}

	if status := unblock(map[string]string{}); status != http.StatusUnauthorized {
		t.Fatalf("unblocking without step-up status=%d, want 401", status)
	}
	if status := unblock(map[string]string{"current_password": stepUpTestPassword}); status != http.StatusOK {
		t.Fatalf("unblocking with the correct password status=%d, want 200", status)
	}
}

// Regression for 261202-F-04: updating a Project (which can strip Redaction or
// Token Guard bindings, wipe AllowedCIDRs, or raise budgets to unlimited) and
// updating a Gateway Key (which can re-enable disabled keys, extend expiry, or
// escalate scopes) must both enforce step-up re-authentication.
func TestUpdatingProjectAndGatewayKeyRequiresStepUp(t *testing.T) {
	t.Run("update_project", func(t *testing.T) {
		runtime, session := stepUpTestRuntime(t)
		project := createStepUpProject(t, runtime, session)

		update := func(body map[string]any) *httptest.ResponseRecorder {
			request := adminMutationRequest(t, http.MethodPut,
				"/admin/api/v1/projects/"+project, session, body)
			request.Header.Set("If-Match", `"1"`)
			response := httptest.NewRecorder()
			runtime.adminRouter().ServeHTTP(response, request)
			return response
		}
		payload := map[string]any{
			"name":                    "Project Edited",
			"enabled":                 true,
			"allowed_models":          []string{},
			"rpm":                     0,
			"tpm":                     0,
			"max_concurrency":         0,
			"daily_budget_micros_usd": 0,
		}
		res := update(payload)
		if res.Code != http.StatusUnauthorized {
			t.Fatalf("project update without step-up status=%d body=%s, want 401", res.Code, res.Body.String())
		}
		var errBody struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(res.Body.Bytes(), &errBody) != nil || errBody.Code != "recent_reauth_required" {
			t.Fatalf("expected recent_reauth_required, got body=%s", res.Body.String())
		}

		payload["current_password"] = "wrong password"
		if res := update(payload); res.Code != http.StatusUnauthorized {
			t.Fatalf("project update with wrong password status=%d, want 401", res.Code)
		}

		payload["current_password"] = stepUpTestPassword
		if res := update(payload); res.Code != http.StatusOK {
			t.Fatalf("project update with valid step-up status=%d body=%s, want 200", res.Code, res.Body.String())
		}
	})

	t.Run("update_gateway_key", func(t *testing.T) {
		runtime, session := stepUpTestRuntime(t)
		project := createStepUpProject(t, runtime, session)

		// Mint key with step-up, then start a fresh non-elevated session so the
		// key update cannot inherit the mint's elevation window.
		mintReq := adminMutationRequest(t, http.MethodPost,
			"/admin/api/v1/projects/"+project+"/keys", session,
			map[string]any{"name": "k1", "current_password": stepUpTestPassword})
		mintReq.Header.Set("Idempotency-Key", "idem-key-stepup")
		mintRes := httptest.NewRecorder()
		runtime.adminRouter().ServeHTTP(mintRes, mintReq)
		if mintRes.Code != http.StatusCreated {
			t.Fatalf("mint key status=%d body=%s", mintRes.Code, mintRes.Body.String())
		}
		var created struct {
			Metadata struct {
				ID string `json:"id"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(mintRes.Body.Bytes(), &created); err != nil || created.Metadata.ID == "" {
			t.Fatalf("decode minted key: %v body=%s", err, mintRes.Body.String())
		}

		freshSession := loginTestAdmin(t, runtime, "admin", stepUpTestPassword)
		updateKey := func(body map[string]any) *httptest.ResponseRecorder {
			request := adminMutationRequest(t, http.MethodPut,
				"/admin/api/v1/projects/"+project+"/keys/"+created.Metadata.ID, freshSession, body)
			request.Header.Set("If-Match", `"1"`)
			response := httptest.NewRecorder()
			runtime.adminRouter().ServeHTTP(response, request)
			return response
		}

		res := updateKey(map[string]any{"name": "k1", "enabled": true, "scopes": []string{"inference", "discovery"}})
		if res.Code != http.StatusUnauthorized {
			t.Fatalf("key update without step-up status=%d body=%s, want 401", res.Code, res.Body.String())
		}
		var errBody struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(res.Body.Bytes(), &errBody) != nil || errBody.Code != "recent_reauth_required" {
			t.Fatalf("expected recent_reauth_required, got body=%s", res.Body.String())
		}

		res = updateKey(map[string]any{
			"name": "k1", "enabled": true, "scopes": []string{"inference", "discovery"},
			"current_password": stepUpTestPassword,
		})
		if res.Code != http.StatusOK {
			t.Fatalf("key update with valid step-up status=%d body=%s, want 200", res.Code, res.Body.String())
		}
	})
}
