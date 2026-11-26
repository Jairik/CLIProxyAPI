package cliproxy

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestNormalizedRoutingRuntimeStateResetFirst(t *testing.T) {
	cfg := &config.Config{}
	cfg.Routing.Strategy = "reset-first"
	cfg.Routing.ResetFirst.Window = "7d"
	cfg.Routing.ResetFirst.MinWeight = 2

	state := normalizedRoutingRuntimeState(cfg)
	if state.strategy != "reset-first" {
		t.Fatalf("strategy = %q, want reset-first", state.strategy)
	}
	if state.resetFirst.Window != coreauth.ResetFirstWindowSevenDay {
		t.Fatalf("window = %q, want 7d", state.resetFirst.Window)
	}
	if state.resetFirst.MinWeight != 2 {
		t.Fatalf("min weight = %d, want 2", state.resetFirst.MinWeight)
	}
}

func TestNormalizedRoutingRuntimeStateResetFirstAlias(t *testing.T) {
	for _, raw := range []string{"reset-first", "resetfirst", "rf", " RESET-FIRST "} {
		cfg := &config.Config{}
		cfg.Routing.Strategy = raw
		if got := normalizedRoutingRuntimeState(cfg).strategy; got != "reset-first" {
			t.Fatalf("strategy %q normalized to %q, want reset-first", raw, got)
		}
	}
}

func TestNewRoutingSelectorResetFirst(t *testing.T) {
	cfg := &config.Config{}
	cfg.Routing.Strategy = "reset-first"
	state := normalizedRoutingRuntimeState(cfg)

	selector := newRoutingSelector(state)
	if _, ok := selector.(*coreauth.ResetFirstSelector); !ok {
		t.Fatalf("selector type = %T, want *auth.ResetFirstSelector", selector)
	}
}

func TestNewRoutingSelectorResetFirstWithAffinity(t *testing.T) {
	cfg := &config.Config{}
	cfg.Routing.Strategy = "reset-first"
	cfg.Routing.SessionAffinity = true
	state := normalizedRoutingRuntimeState(cfg)

	selector := newRoutingSelector(state)
	if _, ok := selector.(*coreauth.SessionAffinitySelector); !ok {
		t.Fatalf("selector type = %T, want *auth.SessionAffinitySelector", selector)
	}
	// Plain reset-first is a custom selector, which makes the manager route through
	// Selector.Pick rather than the built-in scheduler fast path.
	plain := newRoutingSelector(normalizedRoutingRuntimeState(&config.Config{Routing: config.RoutingConfig{Strategy: "reset-first"}}))
	if _, ok := plain.(*coreauth.ResetFirstSelector); !ok {
		t.Fatalf("selector type = %T, want *auth.ResetFirstSelector", plain)
	}
}

func TestNewRoutingSelectorResetFirstDefaultsToSevenDay(t *testing.T) {
	cfg := &config.Config{}
	cfg.Routing.Strategy = "reset-first"
	cfg.Routing.ResetFirst.Window = "bogus"
	state := normalizedRoutingRuntimeState(cfg)
	if state.resetFirst.Window != coreauth.ResetFirstWindowSevenDay {
		t.Fatalf("window = %q, want default 7d", state.resetFirst.Window)
	}
}

// Keep existing sessions pinned and use new settings for subsequent bindings.
func TestResetFirstTuningKeepsAffinity(t *testing.T) {
	for _, strategy := range []string{"reset-first", "round-robin"} {
		t.Run(strategy, func(t *testing.T) {
			cfg := &config.Config{Routing: config.RoutingConfig{Strategy: strategy, SessionAffinity: true}}
			svc := &Service{coreManager: coreauth.NewManager(nil, nil, nil)}
			svc.applyRoutingSelector(cfg)
			selector := svc.coreManager.Selector().(*coreauth.SessionAffinitySelector)
			t.Cleanup(selector.Stop)
			now := time.Now()
			auths := []*coreauth.Auth{
				{ID: "a", Provider: "claude", Quota: resetFirstTestWindows(now, "0.1", "0.95")},
				{ID: "b", Provider: "claude", Quota: resetFirstTestWindows(now, "0.95", "0.1")},
			}
			pick := func(session string) string {
				t.Helper()
				opts := cliproxyexecutor.Options{Headers: http.Header{"Session_id": {session}}}
				auth, errPick := selector.Pick(t.Context(), "claude", "model", opts, auths)
				if errPick != nil || auth == nil {
					t.Fatalf("expected a selection, got %v, %v", auth, errPick)
				}
				return auth.ID
			}
			if got := pick("existing"); got != "a" {
				t.Fatalf("expected initial binding to a, got %q", got)
			}
			cfg.Routing.ResetFirst.Window = "5h"
			cfg.Routing.ResetFirst.MinWeight = 2
			svc.applyRoutingSelector(cfg)
			if svc.coreManager.Selector() != selector {
				t.Fatal("tuning replaced the affinity selector")
			}
			if got := pick("existing"); got != "a" {
				t.Fatalf("existing session changed credential to %q", got)
			}
			if strategy == "reset-first" {
				if got := pick("new"); got != "b" {
					t.Fatalf("new session did not use the five-hour window: got %q", got)
				}
			}
		})
	}
}

// Build two quota windows whose relative scores differ in the tuning test.
func resetFirstTestWindows(now time.Time, weekly, session string) coreauth.QuotaState {
	return coreauth.QuotaState{Signals: map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": weekly,
		"Anthropic-Ratelimit-Unified-7d-Reset":       strconv.FormatInt(now.Add(24*time.Hour).Unix(), 10),
		"Anthropic-Ratelimit-Unified-5h-Utilization": session,
		"Anthropic-Ratelimit-Unified-5h-Reset":       strconv.FormatInt(now.Add(time.Hour).Unix(), 10),
	}}
}
