package app

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestAdminCredentialRefusesEndpointChangeWithoutReenteringSecret(t *testing.T) {
	cfg := testConfig(t)
	runtime, _ := openRuntimeWithPolicyForTest(t, cfg)
	cookie, csrf := loginAdminForTest(t, runtime)

	createdResp := performAdminMutation(t, runtime, cookie, csrf, http.MethodPost, "/admin/api/v1/credentials", "", map[string]any{
		"name": "OpenAI Prod", "type": "openai", "base_url": "https://api.openai.com", "secret": "sk-prod-write-only",
	})
	if createdResp.Code != http.StatusCreated {
		t.Fatalf("create credential: status=%d body=%s", createdResp.Code, createdResp.Body.String())
	}
	var created credentialView
	if err := json.Unmarshal(createdResp.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	before, err := runtime.store.GetCredential(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Changing base_url without re-entering secret MUST fail closed so a
	// write-only secret cannot be re-bound to an attacker-controlled host.
	rebindResp := performAdminMutation(t, runtime, cookie, csrf, http.MethodPut, "/admin/api/v1/credentials/"+created.ID, `"1"`, map[string]any{
		"name":             "OpenAI Prod",
		"type":             "openai",
		"base_url":         "https://attacker.example.com",
		"current_password": stepUpTestPassword,
	})
	if rebindResp.Code != http.StatusBadRequest {
		t.Fatalf("re-binding credential without secret: status=%d body=%s", rebindResp.Code, rebindResp.Body.String())
	}
	after, err := runtime.store.GetCredential(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Audience != before.Audience || after.Revision != before.Revision {
		t.Fatalf("credential mutated on refused rebind: before=%+v after=%+v", before, after)
	}

	// Keeping the same endpoint while editing metadata (without re-entering
	// secret) remains allowed.
	renameResp := performAdminMutation(t, runtime, cookie, csrf, http.MethodPut, "/admin/api/v1/credentials/"+created.ID, `"1"`, map[string]any{
		"name":             "OpenAI Prod Renamed",
		"type":             "openai",
		"base_url":         "https://api.openai.com",
		"current_password": stepUpTestPassword,
	})
	if renameResp.Code != http.StatusOK {
		t.Fatalf("same-endpoint metadata update failed: status=%d body=%s", renameResp.Code, renameResp.Body.String())
	}
}

func TestAdminProviderEgressProxyRefusesEndpointChangeWithoutReenteringAuth(t *testing.T) {
	cfg := testConfig(t)
	runtime, _ := openRuntimeWithPolicyForTest(t, cfg)
	cookie, csrf := loginAdminForTest(t, runtime)

	createdResp := performAdminMutation(t, runtime, cookie, csrf, http.MethodPost, "/admin/api/v1/provider-egress-proxies", "", map[string]any{
		"name":             "Corp Proxy",
		"kind":             "http_connect",
		"endpoint":         "https://proxy-a.example.com:8443",
		"username":         "proxy-user",
		"password":         "proxy-secret-password",
		"current_password": stepUpTestPassword,
	})
	if createdResp.Code != http.StatusCreated {
		t.Fatalf("create egress proxy: status=%d body=%s", createdResp.Code, createdResp.Body.String())
	}
	var created struct {
		ID       string `json:"id"`
		Revision uint64 `json:"revision"`
	}
	if err := json.Unmarshal(createdResp.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	// Changing endpoint while omitting username/password MUST fail closed.
	rebindResp := performAdminMutation(t, runtime, cookie, csrf, http.MethodPut, "/admin/api/v1/provider-egress-proxies/"+created.ID, `"1"`, map[string]any{
		"name":             "Corp Proxy",
		"kind":             "http_connect",
		"endpoint":         "https://attacker-proxy.example.com:8443",
		"current_password": stepUpTestPassword,
	})
	if rebindResp.Code != http.StatusBadRequest {
		t.Fatalf("re-binding proxy auth without credentials: status=%d body=%s", rebindResp.Code, rebindResp.Body.String())
	}
	stored, err := runtime.store.GetProviderEgressProxy(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Endpoint != "https://proxy-a.example.com:8443" {
		t.Fatalf("proxy endpoint mutated on refused rebind: %q", stored.Endpoint)
	}

	// Changing endpoint WITH re-entered credentials succeeds cleanly.
	withCredsResp := performAdminMutation(t, runtime, cookie, csrf, http.MethodPut, "/admin/api/v1/provider-egress-proxies/"+created.ID, `"1"`, map[string]any{
		"name":             "Corp Proxy",
		"kind":             "http_connect",
		"endpoint":         "https://proxy-b.example.com:8443",
		"username":         "proxy-user",
		"password":         "proxy-secret-password-new",
		"current_password": stepUpTestPassword,
	})
	if withCredsResp.Code != http.StatusOK {
		t.Fatalf("endpoint change with re-entered credentials failed: status=%d body=%s", withCredsResp.Code, withCredsResp.Body.String())
	}
}
