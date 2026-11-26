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
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestGetResetFirstInsights_RanksByRenewal(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")

	manager := coreauth.NewManager(nil, nil, nil)
	now := time.Now()
	mk := func(id string, utilization string, resetIn time.Duration) *coreauth.Auth {
		return &coreauth.Auth{
			ID:       id,
			FileName: id + ".json",
			Provider: "claude",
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
	for _, auth := range []*coreauth.Auth{soon, later} {
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("failed to register auth: %v", errRegister)
		}
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/routing/reset-first/insights", nil)
	h.GetResetFirstInsights(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d with body %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Window      string `json:"window"`
		Credentials []struct {
			AuthIndex string  `json:"auth_index"`
			Label     string  `json:"label"`
			Weight    int64   `json:"weight"`
			Share     float64 `json:"share"`
			Preferred bool    `json:"preferred"`
		} `json:"credentials"`
	}
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &payload); errUnmarshal != nil {
		t.Fatalf("invalid json: %v", errUnmarshal)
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
