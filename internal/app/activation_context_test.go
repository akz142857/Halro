package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/metadatajournal"
	"github.com/akz142857/Halro/internal/provider"
)

func activationTestRuntime(t *testing.T) (*Runtime, BootstrapResult, loggedInAdmin) {
	t.Helper()
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	if err := BootstrapAdmin(context.Background(), cfg, "admin", []byte(stepUpTestPassword)); err != nil {
		t.Fatal(err)
	}
	bootstrap, err := Bootstrap(context.Background(), cfg, BootstrapOptions{
		ProviderName: "OpenAI", ProviderType: domain.ProviderOpenAI,
		ProviderBaseURL: "https://api.openai.com", ProviderModel: "gpt-test", PublicModel: "chat",
		ProjectName: "Activation", BillingMode: domain.BillingModeFree,
	}, []byte("provider-secret"))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtime.Close() })
	return runtime, bootstrap, loginTestAdmin(t, runtime, "admin", stepUpTestPassword)
}

// The revoke commits, then the client disappears before the auth snapshot is
// rebuilt. Activation used to run on the request's context, so it read a
// canceled context, returned early, and left the previous snapshot in place:
// bbolt said the key was revoked while the data plane went on accepting it,
// until some later mutation happened to succeed or the process restarted.
//
// Decomposed the way the handler runs it — commit, then activate — because the
// window is between the write's context check and activation's, and driving it
// through the handler would only reproduce it by luck.
func TestRevokedKeyStopsAuthenticatingWhenTheAdminClientDisconnects(t *testing.T) {
	runtime, bootstrap, _ := activationTestRuntime(t)
	if _, err := runtime.auth.Authenticate(bootstrap.GatewayKey, runtime.now()); err != nil {
		t.Fatalf("the bootstrapped key does not authenticate to begin with: %v", err)
	}

	key, err := runtime.store.GetGatewayKey(context.Background(), bootstrap.KeyID)
	if err != nil {
		t.Fatal(err)
	}
	key.Enabled = false
	if _, err := runtime.store.PutGatewayKey(context.Background(), key, key.Revision, nil); err != nil {
		t.Fatal(err)
	}

	runtime.activateAuthSnapshot()
	if runtime.activation.status().Stale {
		t.Fatalf("activation gave up because the client had gone: %#v", runtime.activation.status())
	}
	if _, err := runtime.auth.Authenticate(bootstrap.GatewayKey, runtime.now()); err == nil {
		t.Fatal("a revoked gateway key still authenticates after activation")
	}
}

// Same for a project: disabling it must take every one of its keys out of
// service whether or not the Admin client waited for the reply.
func TestDisabledProjectStopsAuthorizingWhenTheAdminClientDisconnects(t *testing.T) {
	runtime, bootstrap, _ := activationTestRuntime(t)
	project, err := runtime.store.GetProject(context.Background(), bootstrap.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	project.Enabled = false
	if _, err := runtime.store.PutProject(context.Background(), project, project.Revision, nil); err != nil {
		t.Fatal(err)
	}

	runtime.activateAuthSnapshot()
	if runtime.activation.status().Stale {
		t.Fatalf("activation gave up because the client had gone: %#v", runtime.activation.status())
	}
	if _, err := runtime.auth.Authenticate(bootstrap.GatewayKey, runtime.now()); err == nil {
		t.Fatal("a key belonging to a disabled project still authenticates")
	}
}

// The topology half is enforced by activateTopology accepting no context at all,
// so no handler can hand it the client's. This pins the consequence it buys: a
// route tombstoned in the store is out of the routing candidates once activation
// has run, and activation runs on the runtime's own context.
func TestDeletedRouteStopsRoutingOnRuntimeOwnedActivation(t *testing.T) {
	runtime, bootstrap, _ := activationTestRuntime(t)
	if targets := runtime.providers.ResolveCandidatesForEvidence("chat", provider.OperationChat, domain.EvidenceDeclared); len(targets) != 1 {
		t.Fatalf("expected the bootstrapped route to be routable: %+v", targets)
	}

	route, err := runtime.store.GetRoute(context.Background(), bootstrap.RouteID)
	if err != nil {
		t.Fatal(err)
	}
	now := runtime.now().UTC()
	route.Enabled, route.DeletedAt = false, &now
	if _, err := runtime.store.PutRoute(context.Background(), route, route.Revision, nil); err != nil {
		t.Fatal(err)
	}

	if err := runtime.activateTopology(); err != nil {
		t.Fatalf("activateTopology: %v", err)
	}
	if targets := runtime.providers.ResolveCandidatesForEvidence("chat", provider.OperationChat, domain.EvidenceDeclared); len(targets) != 0 {
		t.Fatalf("a deleted route is still a routing candidate: %+v", targets)
	}
}

func TestRouteDisableActivatesAfterReplicationWaitIsCanceled(t *testing.T) {
	runtime, bootstrap, session := activationTestRuntime(t)
	route, err := runtime.store.GetRoute(context.Background(), bootstrap.RouteID)
	if err != nil {
		t.Fatal(err)
	}
	if targets := runtime.providers.ResolveCandidatesForEvidence("chat", provider.OperationChat, domain.EvidenceDeclared); len(targets) != 1 {
		t.Fatalf("expected the bootstrapped route to be routable: %+v", targets)
	}
	type mutationContextKey struct{}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), mutationContextKey{}, true))
	defer cancel()
	if err := runtime.store.SetMetadataJournalAfterDurable(func(metadatajournal.DurableBatch) (uint64, error) {
		return 1, nil
	}, func(waitCtx context.Context, _ uint64) error {
		if waitCtx.Value(mutationContextKey{}) != nil {
			cancel()
		}
		return waitCtx.Err()
	}); err != nil {
		t.Fatal(err)
	}

	request := adminMutationRequest(t, http.MethodPut, "/admin/api/v1/routes/"+route.ID, session, routeInput{
		PublicModel: route.PublicModel, DeploymentID: route.DeploymentID,
		Priority: route.Priority, Strategy: route.Strategy, Enabled: false,
	}).WithContext(ctx)
	request.Header.Set("If-Match", revisionETag(route.Revision))
	response := httptest.NewRecorder()
	runtime.adminRouter().ServeHTTP(response, request)
	if ctx.Err() == nil || response.Code != http.StatusServiceUnavailable {
		t.Fatalf("route update = %d, context = %v, response = %s", response.Code, ctx.Err(), response.Body.String())
	}
	stored, err := runtime.store.GetRoute(context.Background(), route.ID)
	if err != nil || stored.Enabled {
		t.Fatalf("stored route = %+v, %v", stored, err)
	}
	if targets := runtime.providers.ResolveCandidatesForEvidence("chat", provider.OperationChat, domain.EvidenceDeclared); len(targets) != 0 {
		t.Fatalf("disabled route is still active: %+v", targets)
	}
}

// Named for what it can actually fail on: that disabling a Provider or a
// Deployment removes its routing candidates on the next activation. The
// context independence in the older name is not testable here and does not
// need to be — activateTopologyAfterCommit takes no context parameter, so an
// Admin client's cancellation cannot reach activation by construction (see the
// note on activateTopology above). The canceled context is kept only to show
// the commit path it does belong to.
func TestDisablingAProviderOrDeploymentRemovesItsRoutingCandidates(t *testing.T) {
	for _, test := range []struct {
		name   string
		commit func(*testing.T, *Runtime, BootstrapResult, context.Context)
	}{
		{name: "provider", commit: func(t *testing.T, runtime *Runtime, bootstrap BootstrapResult, ctx context.Context) {
			provider, err := runtime.store.GetProvider(ctx, bootstrap.ProviderID)
			if err != nil {
				t.Fatal(err)
			}
			provider.Enabled = false
			if _, err := runtime.store.PutProvider(ctx, provider, provider.Revision, nil); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "deployment", commit: func(t *testing.T, runtime *Runtime, bootstrap BootstrapResult, ctx context.Context) {
			deployment, err := runtime.store.GetDeployment(ctx, bootstrap.DeploymentID)
			if err != nil {
				t.Fatal(err)
			}
			deployment.Enabled = false
			if _, err := runtime.store.PutDeployment(ctx, deployment, deployment.Revision, nil); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime, bootstrap, _ := activationTestRuntime(t)
			if targets := runtime.providers.ResolveCandidatesForEvidence("chat", provider.OperationChat, domain.EvidenceDeclared); len(targets) != 1 {
				t.Fatalf("precondition candidates=%#v", targets)
			}
			requestContext, cancel := context.WithCancel(context.Background())
			test.commit(t, runtime, bootstrap, requestContext)
			cancel()
			runtime.activateTopologyAfterCommit()
			if targets := runtime.providers.ResolveCandidatesForEvidence("chat", provider.OperationChat, domain.EvidenceDeclared); len(targets) != 0 {
				t.Fatalf("%s disconnect left route active: %#v", test.name, targets)
			}
			if runtime.activation.status().Stale {
				t.Fatalf("%s activation failed and left the runtime stale", test.name)
			}
		})
	}
}
