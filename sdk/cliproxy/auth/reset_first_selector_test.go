package auth

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// claudeSubscriptionAuth builds a Claude credential carrying the unified rate-limit
// headers the upstream emits, mirroring a real /v8/management/credentials entry.
func claudeSubscriptionAuth(id string, utilization float64, resetAt time.Time) *Auth {
	return &Auth{
		ID:       id,
		Provider: "claude",
		Attributes: map[string]string{
			"provider_key": "claude",
		},
		Quota: QuotaState{
			ObservedAt: time.Now(),
			Signals: map[string]string{
				"Anthropic-Ratelimit-Unified-7d-Status":      "allowed",
				"Anthropic-Ratelimit-Unified-7d-Utilization": fmt.Sprintf("%.2f", utilization),
				"Anthropic-Ratelimit-Unified-7d-Reset":       fmt.Sprintf("%d", resetAt.Unix()),
			},
		},
	}
}

func countPicks(t *testing.T, selector Selector, auths []*Auth, picks int) map[string]int {
	t.Helper()
	counts := make(map[string]int)
	for i := 0; i < picks; i++ {
		picked, errPick := selector.Pick(context.Background(), "claude", "claude-sonnet-4-5", cliproxyexecutor.Options{}, auths)
		if errPick != nil {
			t.Fatalf("pick %d failed: %v", i, errPick)
		}
		if picked == nil {
			t.Fatalf("pick %d returned nil", i)
		}
		counts[picked.ID]++
	}
	return counts
}

func TestResetFirstSpreadsTraffic(t *testing.T) {
	now := time.Now()
	soon := claudeSubscriptionAuth("soon", 0.10, now.Add(2*24*time.Hour))
	later := claudeSubscriptionAuth("later", 0.10, now.Add(5*24*time.Hour))

	selector := NewResetFirstSelector(ResetFirstOptions{Window: ResetFirstWindowSevenDay})
	counts := countPicks(t, selector, []*Auth{soon, later}, 100)

	if counts["soon"] == 0 || counts["later"] == 0 {
		t.Fatalf("expected both credentials to be used, got %v", counts)
	}
	if counts["soon"] <= counts["later"] {
		t.Fatalf("expected the sooner-renewing credential to receive more traffic, got %v", counts)
	}
}

func TestResetFirstPrefersNearResetWithHeadroom(t *testing.T) {
	now := time.Now()
	// The soon-renewing credential has plenty of headroom; the later one is
	// nearly exhausted. The soon one should clearly dominate.
	soon := claudeSubscriptionAuth("soon", 0.05, now.Add(6*time.Hour))
	later := claudeSubscriptionAuth("later", 0.95, now.Add(6*24*time.Hour))

	selector := NewResetFirstSelector(ResetFirstOptions{Window: ResetFirstWindowSevenDay})
	counts := countPicks(t, selector, []*Auth{soon, later}, 200)

	if counts["soon"] <= 5*counts["later"] {
		t.Fatalf("expected the soon-renewing credential to dominate, got %v", counts)
	}
}

func TestResetFirstDeprioritizesExhaustedCredential(t *testing.T) {
	now := time.Now()
	exhausted := claudeSubscriptionAuth("exhausted", 1.0, now.Add(1*time.Hour))
	healthy := claudeSubscriptionAuth("healthy", 0.20, now.Add(3*24*time.Hour))

	selector := NewResetFirstSelector(ResetFirstOptions{Window: ResetFirstWindowSevenDay})
	counts := countPicks(t, selector, []*Auth{exhausted, healthy}, 100)

	if counts["healthy"] <= 10*counts["exhausted"] {
		t.Fatalf("expected the healthy credential to dominate, got %v", counts)
	}
}

func TestResetFirstFallsBackWithoutSubscriptionData(t *testing.T) {
	now := time.Now()
	a := &Auth{ID: "a", Provider: "claude"}
	b := &Auth{ID: "b", Provider: "claude"}
	_ = now

	selector := NewResetFirstSelector(ResetFirstOptions{})
	counts := countPicks(t, selector, []*Auth{a, b}, 40)

	if counts["a"] != 20 || counts["b"] != 20 {
		t.Fatalf("expected an even split without subscription data, got %v", counts)
	}

	// The management preview must agree with the selector's fallback weights.
	weights := ResetFirstWeightsFor([]*Auth{a, b}, ResetFirstWindowSevenDay, 1, now)
	if weights["a"] != 1 || weights["b"] != 1 {
		t.Fatalf("expected fallback weights of 1, got %v", weights)
	}
}

func TestResetFirstWeightsIgnoreDisabledCredentials(t *testing.T) {
	now := time.Now()
	active := claudeSubscriptionAuth("active", 0.20, now.Add(3*24*time.Hour))
	disabled := claudeSubscriptionAuth("disabled", 0.05, now.Add(6*time.Hour))
	disabled.Disabled = true

	weights := ResetFirstWeightsFor([]*Auth{active, disabled}, ResetFirstWindowSevenDay, 1, now)
	if _, ok := weights["disabled"]; ok {
		t.Fatalf("disabled credential must not receive a weight: %v", weights)
	}
	if weights["active"] <= 0 {
		t.Fatalf("active credential should receive a weight: %v", weights)
	}
}

func TestResetFirstSubscriptionParsing(t *testing.T) {
	now := time.Now()
	resetAt := now.Add(72 * time.Hour)
	auth := claudeSubscriptionAuth("x", 0.63, resetAt)

	sub := ResetFirstSubscriptionFor(auth, ResetFirstWindowSevenDay, now)
	if !sub.HasUtil || sub.Utilization != 0.63 {
		t.Fatalf("utilization not parsed: %+v", sub)
	}
	if !sub.HasReset || !sub.ResetAt.Equal(resetAt.Truncate(time.Second)) {
		t.Fatalf("reset not parsed: %+v", sub)
	}
	if headroom := resetFirstHeadroom(sub); headroom < 0.36 || headroom > 0.38 {
		t.Fatalf("unexpected headroom: %v", headroom)
	}
}

func TestResetFirstFiveHourWindow(t *testing.T) {
	now := time.Now()
	auth := &Auth{
		ID:       "x",
		Provider: "claude",
		Quota: QuotaState{Signals: map[string]string{
			"Anthropic-Ratelimit-Unified-5h-Status":      "rejected",
			"Anthropic-Ratelimit-Unified-5h-Utilization": "1.0",
			"Anthropic-Ratelimit-Unified-5h-Reset":       fmt.Sprintf("%d", now.Add(2*time.Hour).Unix()),
			"Anthropic-Ratelimit-Unified-7d-Utilization": "0.20",
			"Anthropic-Ratelimit-Unified-7d-Reset":       fmt.Sprintf("%d", now.Add(5*24*time.Hour).Unix()),
		}},
	}

	sub := ResetFirstSubscriptionFor(auth, ResetFirstWindowFiveHour, now)
	if sub.Window != ResetFirstWindowFiveHour {
		t.Fatalf("expected 5h window, got %q", sub.Window)
	}
	if !sub.HasUtil || sub.Utilization != 1.0 {
		t.Fatalf("expected exhausted 5h window, got %+v", sub)
	}
	if sub.Status != "rejected" {
		t.Fatalf("expected rejected status, got %q", sub.Status)
	}
}

func TestResetFirstThreeCredentialsStayBalanced(t *testing.T) {
	now := time.Now()
	auths := []*Auth{
		claudeSubscriptionAuth("a", 0.30, now.Add(3*24*time.Hour)),
		claudeSubscriptionAuth("b", 0.30, now.Add(4*24*time.Hour)),
		claudeSubscriptionAuth("c", 0.30, now.Add(5*24*time.Hour)),
	}

	selector := NewResetFirstSelector(ResetFirstOptions{})
	counts := countPicks(t, selector, auths, 120)

	for _, id := range []string{"a", "b", "c"} {
		if counts[id] < 10 {
			t.Fatalf("credential %q was starved: %v", id, counts)
		}
	}
	if !(counts["a"] >= counts["b"] && counts["b"] >= counts["c"]) {
		t.Fatalf("expected ordering a >= b >= c, got %v", counts)
	}
}

func TestResetFirstConcurrentPickIsSafe(t *testing.T) {
	now := time.Now()
	auths := []*Auth{
		claudeSubscriptionAuth("a", 0.20, now.Add(2*24*time.Hour)),
		claudeSubscriptionAuth("b", 0.40, now.Add(4*24*time.Hour)),
		claudeSubscriptionAuth("c", 0.10, now.Add(6*24*time.Hour)),
	}
	selector := NewResetFirstSelector(ResetFirstOptions{})

	const workers, perWorker = 8, 50
	var wg sync.WaitGroup
	var failed atomic.Int64
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				picked, errPick := selector.Pick(context.Background(), "claude", "claude-sonnet-4-5", cliproxyexecutor.Options{}, auths)
				if errPick != nil || picked == nil {
					failed.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if failed.Load() != 0 {
		t.Fatalf("%d concurrent picks failed", failed.Load())
	}
}

func TestResetFirstStateStaysBounded(t *testing.T) {
	now := time.Now()
	auths := []*Auth{claudeSubscriptionAuth("a", 0.20, now.Add(2*24*time.Hour))}
	selector := NewResetFirstSelector(ResetFirstOptions{})

	for i := 0; i < resetFirstMaxStateKeys+32; i++ {
		model := fmt.Sprintf("model-%d", i)
		if _, errPick := selector.Pick(context.Background(), "claude", model, cliproxyexecutor.Options{}, auths); errPick != nil {
			t.Fatalf("pick for %s failed: %v", model, errPick)
		}
	}
	selector.mu.Lock()
	size := len(selector.states)
	selector.mu.Unlock()
	if size > resetFirstMaxStateKeys {
		t.Fatalf("selector state grew unbounded: %d keys", size)
	}
}

func TestResetFirstSkipsBlockedCredentials(t *testing.T) {
	now := time.Now()
	blocked := claudeSubscriptionAuth("blocked", 0.10, now.Add(2*time.Hour))
	blocked.Unavailable = true
	blocked.NextRetryAfter = now.Add(time.Hour)
	healthy := claudeSubscriptionAuth("healthy", 0.50, now.Add(3*24*time.Hour))

	selector := NewResetFirstSelector(ResetFirstOptions{})
	counts := countPicks(t, selector, []*Auth{blocked, healthy}, 20)
	if counts["blocked"] != 0 {
		t.Fatalf("blocked credential must not be selected, got %v", counts)
	}
}

// Check that absent, partial, and expired observations receive fresh requests.
func TestResetFirstProbesUnobservedWindows(t *testing.T) {
	now := time.Now()
	known := claudeSubscriptionAuth("observed", 0.25, now.Add(30*time.Minute))
	expired := claudeSubscriptionAuth("expired", 1, now.Add(-time.Hour))
	expired.Attributes[AttributeWeight] = "3"
	unknown := &Auth{ID: "new", Provider: "claude"}
	partial := &Auth{ID: "partial", Provider: "claude", Quota: QuotaState{
		Signals: map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "0.1"},
	}}
	sub := ResetFirstSubscriptionFor(expired, "7d", now)
	if sub.HasUtil || sub.HasReset || sub.Status != "" {
		t.Fatalf("expired window is still current: %+v", sub)
	}
	fallback := countPicks(t, NewResetFirstSelector(ResetFirstOptions{}), []*Auth{expired, unknown}, 40)
	if fallback[expired.ID] != 30 || fallback[unknown.ID] != 10 {
		t.Fatalf("expected configured weights after expiry, got %v", fallback)
	}

	counts := countPicks(t, NewResetFirstSelector(ResetFirstOptions{}), []*Auth{known, expired, unknown, partial}, 100)
	for _, auth := range []*Auth{expired, unknown, partial} {
		if counts[auth.ID] == 0 || counts[auth.ID] >= counts[known.ID] {
			t.Fatalf("expected occasional picks for %s, got %v", auth.ID, counts)
		}
	}
}

// Verify both bare and affinity-wrapped reset-first through the normal manager route.
func TestResetFirstSkipsZeroWeightBeforePriority(t *testing.T) {
	for _, withAffinity := range []bool{false, true} {
		t.Run(fmt.Sprintf("affinity=%t", withAffinity), func(t *testing.T) {
			var selector Selector = NewResetFirstSelector(ResetFirstOptions{})
			if withAffinity {
				affinity := NewSessionAffinitySelector(selector)
				t.Cleanup(affinity.Stop)
				selector = affinity
			}
			manager := NewManager(nil, selector, nil)
			manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
			for _, auth := range []*Auth{
				{ID: "higher", Provider: "claude", Attributes: map[string]string{"priority": "10", AttributeWeight: "0"}},
				{ID: "lower", Provider: "claude"},
			} {
				if _, errRegister := manager.Register(WithSkipPersist(t.Context()), auth); errRegister != nil {
					t.Fatal(errRegister)
				}
			}
			selected, _, _, errPick := manager.pickNextMixed(t.Context(), []string{"claude"}, "", cliproxyexecutor.Options{}, nil)
			if errPick != nil || selected == nil || selected.ID != "lower" {
				t.Fatalf("expected the eligible lower-priority credential, got %v, %v", selected, errPick)
			}
		})
	}
}

// Keep rotation state bounded when credential IDs change on the same route.
func TestResetFirstPrunesReplacedCredentials(t *testing.T) {
	selector := NewResetFirstSelector(ResetFirstOptions{})
	for i := range 2 * maxSmoothWeightedStateEntries {
		auth := &Auth{ID: fmt.Sprint(i), Provider: "claude"}
		if _, errPick := selector.Pick(t.Context(), "claude", "churn", cliproxyexecutor.Options{}, []*Auth{auth}); errPick != nil {
			t.Fatal(errPick)
		}
	}
	if got := len(selector.states["claude::churn"].current); got > maxSmoothWeightedStateEntries {
		t.Fatalf("retained %d credential IDs", got)
	}
}
