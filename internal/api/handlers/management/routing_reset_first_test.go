package management

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestGetResetFirstInsights_RanksByRenewal(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")

	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&refreshRecordExecutor{provider: "claude"})
	manager.RegisterExecutor(&refreshRecordExecutor{provider: "codex"})
	const model = "claude-reset-first-preview"
	now := time.Now()
	mk := func(id string, utilization string, resetIn time.Duration) *coreauth.Auth {
		return &coreauth.Auth{
			ID:       id,
			FileName: id + ".json",
			Provider: "claude",
			Status:   coreauth.StatusActive,
			Quota: coreauth.QuotaState{
				ObservedAt: now,
				Signals: map[string]string{
					"Anthropic-Ratelimit-Unified-7d-Status":      "allowed",
					"Anthropic-Ratelimit-Unified-7d-Utilization": utilization,
					"Anthropic-Ratelimit-Unified-7d-Reset":       fmt.Sprintf("%d", now.Add(resetIn).Unix()),
				},
			},
		}
	}
	soon := mk("soon", "0.10", 2*24*time.Hour)
	later := mk("later", "0.10", 6*24*time.Hour)
	// These credentials would outrank the real pool if the preview used a global list.
	cooled := mk("cooled", "0", time.Hour)
	cooled.Unavailable = true
	cooled.NextRetryAfter = now.Add(time.Hour)
	cooled.Quota.Exceeded = true
	cooled.Quota.Reason = "credential_quota"
	cooled.Quota.NextRecoverAt = cooled.NextRetryAfter
	zero := mk("zero-weight", "0", time.Hour)
	zero.Attributes = map[string]string{coreauth.AttributeWeight: "0", "priority": "100"}
	otherProvider := mk("other-provider", "0", time.Hour)
	otherProvider.Provider = "codex"
	otherModel := mk("other-model", "0", time.Hour)
	soon.Attributes = map[string]string{"priority": "1"}
	later.Attributes = map[string]string{"priority": "1"}
	for _, auth := range []*coreauth.Auth{soon, later, cooled, zero, otherProvider, otherModel, mk("lower-tier", "0", time.Hour)} {
		registryModel := model
		if auth == otherModel {
			registryModel = model + "-other"
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: registryModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("failed to register auth: %v", errRegister)
		}
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{Routing: config.RoutingConfig{Strategy: "rf"}}, manager)
	const path = "/v8/management/routing/reset-first/insights"
	read := func(query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodGet, path+query, nil)
		h.GetResetFirstInsights(ctx)
		return rec
	}
	type preview struct {
		Strategy    string              `json:"strategy"`
		Active      bool                `json:"active"`
		Scoped      bool                `json:"scoped"`
		Window      string              `json:"window"`
		Credentials []resetFirstInsight `json:"credentials"`
	}
	decode := func(query string) preview {
		t.Helper()
		rec := read(query)
		var payload preview
		if rec.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d with body %s", rec.Code, rec.Body.String())
		}
		if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &payload); errUnmarshal != nil {
			t.Fatalf("invalid json: %v", errUnmarshal)
		}
		return payload
	}
	if rec := read("?provider=claude"); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing model accepted: %d", rec.Code)
	}
	overview := decode("")
	if overview.Scoped || len(overview.Credentials) != 7 {
		t.Fatalf("unexpected unscoped overview: %+v", overview)
	}
	for _, credential := range overview.Credentials {
		if credential.Preferred || credential.Weight != 0 || credential.Share != 0 {
			t.Fatalf("unscoped credential has a traffic share: %+v", credential)
		}
	}
	payload := decode("?provider=claude&model=" + model)
	if !payload.Scoped || !payload.Active || payload.Strategy != "reset-first" {
		t.Fatalf("unexpected routing configuration: %+v", payload)
	}
	if len(payload.Credentials) != 2 {
		t.Fatalf("expected 2 credentials, got %d", len(payload.Credentials))
	}
	if payload.Window != coreauth.ResetFirstWindowSevenDay {
		t.Fatalf("window = %q, want 7d", payload.Window)
	}
	// Results are sorted by weight descending, so the sooner-renewing credential is first.
	if payload.Credentials[0].Label != "soon" {
		t.Fatalf("expected soon to rank first, got %q", payload.Credentials[0].Label)
	}
	if payload.Credentials[0].Weight <= payload.Credentials[1].Weight {
		t.Fatalf("expected soon to outweigh later: %+v", payload.Credentials)
	}
	if !payload.Credentials[0].Preferred {
		t.Fatalf("expected soon to be preferred: %+v", payload.Credentials)
	}
	if payload.Credentials[0].Share <= payload.Credentials[1].Share {
		t.Fatalf("expected soon to hold the larger share: %+v", payload.Credentials)
	}
}

func TestGetResetFirstInsights_NoManager(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")

	h := NewHandlerWithoutConfigFilePath(&config.Config{}, nil)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/routing/reset-first/insights", nil)
	h.GetResetFirstInsights(ctx)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 without an auth manager, got %d", rec.Code)
	}
}
