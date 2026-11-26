package auth

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// ResetFirstSelector prefers whichever subscription renews soonest while still
// spreading requests across the pool.
//
// Claude subscriptions are metered by a rolling five-hour session window and a
// weekly (seven-day) window, and every credential renews on its own schedule.
// Quota that is left when a window rolls over is lost, so the routing goal is
// to spend the credential that expires first before it does, without draining
// the remaining credentials early.
//
// Complete windows score remaining headroom divided by time until renewal.
// Candidates without a current window still receive traffic to learn their quota.
type ResetFirstSelector struct {
	mu     sync.Mutex
	states map[string]*smoothWeightedState
	opts   ResetFirstOptions
}

// ResetFirstWindowSevenDay and ResetFirstWindowFiveHour are the subscription
// windows this selector understands.
const (
	ResetFirstWindowSevenDay = "7d"
	ResetFirstWindowFiveHour = "5h"
)

// resetFirstMinHorizonSeconds floors the time-to-renewal divisor so a credential
// that is about to renew does not produce an unbounded score.
const resetFirstMinHorizonSeconds = 60.0

// resetFirstMaxWeight bounds the computed weight, matching the credential weight cap.
const resetFirstMaxWeight = 1_000_000

// resetFirstHeadroomScale keeps the score in an integer weight with enough
// resolution for smooth weighted round robin.
const resetFirstHeadroomScale = 1e7

// ResetFirstOptions carries the tunables that come from routing.reset-first.
type ResetFirstOptions struct {
	// Window selects which subscription window drives priority: "7d" (default) or "5h".
	Window string
	// MinWeight is the floor weight assigned to a credential with no headroom left.
	MinWeight int64
}

// Normalized applies defaults and limits to reset-first options.
func (opts ResetFirstOptions) Normalized() ResetFirstOptions {
	opts.MinWeight = min(max(opts.MinWeight, 1), resetFirstMaxWeight)
	opts.Window = resetFirstHeaderWindow(opts.Window)
	return opts
}

// NewResetFirstSelector builds a selector for the reset-first strategy.
func NewResetFirstSelector(opts ResetFirstOptions) *ResetFirstSelector {
	return &ResetFirstSelector{opts: opts.Normalized()}
}

// UnwrapResetFirstSelector returns the reset-first selector beneath session affinity.
func UnwrapResetFirstSelector(selector Selector) *ResetFirstSelector {
	if affinity, ok := selector.(*SessionAffinitySelector); ok && affinity != nil {
		selector = affinity.fallback
	}
	resetFirst, _ := selector.(*ResetFirstSelector)
	return resetFirst
}

// UpdateOptions applies tuning without replacing the selector or its affinity wrapper.
func (s *ResetFirstSelector) UpdateOptions(opts ResetFirstOptions) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if opts = opts.Normalized(); s.opts != opts {
		s.opts = opts
		s.states = nil
	}
}

// ResetFirstSubscription is the normalized view of one credential's quota window.
// It is exported so the management API can report the same numbers the selector uses.
type ResetFirstSubscription struct {
	Window      string
	Utilization float64
	HasUtil     bool
	ResetAt     time.Time
	HasReset    bool
	Status      string
}

// resetFirstHeaderWindow maps the configured window onto the header namespace.
func resetFirstHeaderWindow(window string) string {
	switch strings.ToLower(strings.TrimSpace(window)) {
	case ResetFirstWindowFiveHour, "five_hour", "session":
		return ResetFirstWindowFiveHour
	default:
		return ResetFirstWindowSevenDay
	}
}

// quotaSignalsForAuth returns the most relevant quota signal snapshot for an auth.
// Credential-level signals win; otherwise the first model state carrying signals
// is used so per-model cooldowns still surface subscription data.
func quotaSignalsForAuth(auth *Auth) map[string]string {
	if auth == nil {
		return nil
	}
	if len(auth.Quota.Signals) > 0 {
		return auth.Quota.Signals
	}
	if len(auth.ModelStates) == 0 {
		return nil
	}
	keys := make([]string, 0, len(auth.ModelStates))
	for key := range auth.ModelStates {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		state := auth.ModelStates[key]
		if state != nil && len(state.Quota.Signals) > 0 {
			return state.Quota.Signals
		}
	}
	return nil
}

// parseResetFirstSubscription extracts one window from an auth's quota signals.
func parseResetFirstSubscription(auth *Auth, window string, now time.Time) ResetFirstSubscription {
	headerWindow := resetFirstHeaderWindow(window)
	sub := ResetFirstSubscription{Window: headerWindow}
	signals := quotaSignalsForAuth(auth)
	if len(signals) == 0 {
		return sub
	}
	lookup := func(field string) string {
		want := strings.ToLower("Anthropic-Ratelimit-Unified-" + headerWindow + "-" + field)
		for key, value := range signals {
			if strings.ToLower(strings.TrimSpace(key)) == want {
				return strings.TrimSpace(value)
			}
		}
		return ""
	}
	if raw := lookup("Utilization"); raw != "" {
		if parsed, errParse := strconv.ParseFloat(raw, 64); errParse == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0) {
			sub.Utilization = parsed
			sub.HasUtil = true
		}
	}
	if raw := lookup("Reset"); raw != "" {
		if seconds, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil && seconds > 0 {
			resetAt := time.Unix(seconds, 0)
			if !resetAt.After(now) {
				// Utilization and status belong to the window that just ended.
				return ResetFirstSubscription{Window: headerWindow}
			}
			sub.ResetAt = resetAt
			sub.HasReset = true
		}
	}
	sub.Status = strings.ToLower(lookup("Status"))
	return sub
}

// ResetFirstSubscriptionFor reports a credential's normalized window for management views.
func ResetFirstSubscriptionFor(auth *Auth, window string, now time.Time) ResetFirstSubscription {
	return parseResetFirstSubscription(auth, window, now)
}

// ResetFirstWeightFor reports the weight of a credential when scored on its own.
func ResetFirstWeightFor(auth *Auth, window string, minWeight int64, now time.Time) int64 {
	if isAuthDisabled(auth) || authWeight(auth) <= 0 || auth.ID == "" {
		return 0
	}
	opts := (ResetFirstOptions{Window: window, MinWeight: minWeight}).Normalized()
	if weight := resetFirstScore(parseResetFirstSubscription(auth, opts.Window, now), now, opts.MinWeight); weight > 0 {
		return weight
	}
	return authWeight(auth)
}

// ResetFirstWeightsFor scores the supplied pool without advancing rotation.
func ResetFirstWeightsFor(auths []*Auth, window string, minWeight int64, now time.Time) map[string]int64 {
	opts := (ResetFirstOptions{Window: window, MinWeight: minWeight}).Normalized()
	return resetFirstWeights(auths, opts, now)
}

// resetFirstHeadroom converts utilization to remaining capacity in [0, 1].
func resetFirstHeadroom(sub ResetFirstSubscription) float64 {
	if !sub.HasUtil {
		return 1
	}
	headroom := 1 - sub.Utilization
	if headroom < 0 {
		return 0
	}
	if headroom > 1 {
		return 1
	}
	return headroom
}

// resetFirstScore returns zero when the selected window has insufficient data to rank.
func resetFirstScore(sub ResetFirstSubscription, now time.Time, minWeight int64) int64 {
	if !sub.HasReset || !sub.HasUtil {
		return 0
	}
	horizon := max(sub.ResetAt.Sub(now).Seconds(), resetFirstMinHorizonSeconds)
	weight := int64(math.Round(resetFirstHeadroom(sub) / horizon * resetFirstHeadroomScale))
	return min(max(weight, minWeight), resetFirstMaxWeight)
}

// resetFirstWeights gives each unobserved credential a chance to report its next window.
func resetFirstWeights(auths []*Auth, opts ResetFirstOptions, now time.Time) map[string]int64 {
	weights := make(map[string]int64, len(auths))
	var highest int64
	for _, auth := range auths {
		if isAuthDisabled(auth) || auth.ID == "" || authWeight(auth) <= 0 {
			continue
		}
		weight := resetFirstScore(parseResetFirstSubscription(auth, opts.Window, now), now, opts.MinWeight)
		weights[auth.ID] = weight
		highest = max(highest, weight)
	}
	// One twentieth of the largest score gives an unobserved account regular picks.
	probeWeight := max(opts.MinWeight, highest/20)
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		if weight, ok := weights[auth.ID]; ok && weight == 0 {
			weights[auth.ID] = probeWeight
			if highest == 0 {
				weights[auth.ID] = authWeight(auth)
			}
		}
	}
	return weights
}

// resetFirstMaxStateKeys bounds the per-(provider, model) rotation state so a long
// lived process serving many distinct models cannot grow it without limit. When the
// bound is hit the map is reset, matching the built-in selectors' hygiene.
const resetFirstMaxStateKeys = 4096

// Pick selects the credential whose subscription renews soonest relative to its
// remaining headroom, then splits the pool by smooth weighted round robin.
func (s *ResetFirstSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	now := time.Now()
	candidates, errAvailable := getSelectorAvailableAuthsWithPriorityMode(ctx, positiveWeightAuths(auths), provider, model, now, false, opts.Headers)
	if errAvailable != nil {
		return nil, errAvailable
	}

	key := strings.ToLower(strings.TrimSpace(provider)) + "::" + canonicalModelLookupKey(model)
	s.mu.Lock()
	defer s.mu.Unlock()
	weights := resetFirstWeights(candidates, s.opts.Normalized(), now)
	if s.states == nil {
		s.states = make(map[string]*smoothWeightedState)
	}
	state := s.states[key]
	if state == nil {
		if len(s.states) >= resetFirstMaxStateKeys {
			s.states = make(map[string]*smoothWeightedState)
		}
		state = &smoothWeightedState{current: make(map[string]int64)}
		s.states[key] = state
	}

	// Scores change with time, so keep credits and reuse only the upstream pruning policy.
	state.peak = max(state.peak, len(weights))
	state.pruneStale(weights)

	var picked *Auth
	var pickedCurrent int64
	var totalWeight int64
	for _, auth := range candidates {
		weight := weights[auth.ID]
		if weight <= 0 {
			continue
		}
		state.current[auth.ID] = saturatingAddInt64(state.current[auth.ID], weight)
		totalWeight = saturatingAddInt64(totalWeight, weight)
		if picked == nil || state.current[auth.ID] > pickedCurrent {
			picked = auth
			pickedCurrent = state.current[auth.ID]
		}
	}
	if picked == nil || totalWeight == 0 {
		return nil, &Error{Code: "auth_not_found", Message: "no auth available"}
	}
	state.current[picked.ID] = saturatingAddInt64(state.current[picked.ID], -totalWeight)
	return picked, nil
}

// Stop releases the selector's rotation bookkeeping.
func (s *ResetFirstSelector) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states = nil
}
