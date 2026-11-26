package cliproxy

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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
	if state.resetFirstWindow != coreauth.ResetFirstWindowSevenDay {
		t.Fatalf("window = %q, want 7d", state.resetFirstWindow)
	}
	if state.resetFirstMinWeight != 2 {
		t.Fatalf("min weight = %d, want 2", state.resetFirstMinWeight)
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
	if state.resetFirstWindow != coreauth.ResetFirstWindowSevenDay {
		t.Fatalf("window = %q, want default 7d", state.resetFirstWindow)
	}
}
