package auth

import (
	"context"
	"math"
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
// Each candidate is scored by its remaining headroom divided by the time until
// it renews: the burn rate it would need to exactly exhaust its subscription at
// its own renewal boundary. The highest rate wins, so a credential that renews
// soon and still has capacity is used first, and traffic shifts away
// automatically as its headroom drops. Smooth weighted round robin turns those
// rates into an interleaved split, which keeps every credential in use instead
// of hammering one until it is empty.
type ResetFirstSelector struct {
	mu     sync.Mutex
	states map[string]*resetFirstState

	// window selects the subscription window that drives priority.
	window string
	// minWeight floors a credential with no headroom left so it stays a last resort.
	minWeight int64
}

type resetFirstState struct {
	current map[string]int64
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

// normalizeResetFirstOptions returns options with defaults applied.
func normalizeResetFirstOptions(opts ResetFirstOptions) ResetFirstOptions {
	if opts.MinWeight <= 0 {
		opts.MinWeight = 1
	}
	opts.Window = resetFirstHeaderWindow(opts.Window)
	return opts
}

// NewResetFirstSelector builds a selector for the reset-first strategy.
func NewResetFirstSelector(opts ResetFirstOptions) *ResetFirstSelector {
	opts = normalizeResetFirstOptions(opts)
	return &ResetFirstSelector{
		states:    make(map[string]*resetFirstState),
		window:    opts.Window,
		minWeight: opts.MinWeight,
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
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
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
			sub.ResetAt = resetAt
			sub.HasReset = resetAt.After(now)
		}
	}
	sub.Status = strings.ToLower(lookup("Status"))
	return sub
}

// ResetFirstSubscriptionFor reports a credential's normalized window for management views.
func ResetFirstSubscriptionFor(auth *Auth, window string, now time.Time) ResetFirstSubscription {
	return parseResetFirstSubscription(auth, window, now)
}

// ResetFirstWeightFor reports the weight a credential contributes under reset-first,
// using the same scoring the selector applies during selection.
func ResetFirstWeightFor(auth *Auth, window string, minWeight int64, now time.Time) int64 {
	return resetFirstScore(parseResetFirstSubscription(auth, window, now), now, minWeight)
}

// ResetFirstWeightsFor reports the full weight vector reset-first would use for the
// given credentials, including the fallback to configured credential weights when no
// credential exposes subscription data. The management API reuses it so its preview
// matches live selection.
func ResetFirstWeightsFor(auths []*Auth, window string, minWeight int64, now time.Time) map[string]int64 {
	usable := make([]*Auth, 0, len(auths))
	for _, auth := range auths {
		if auth == nil || auth.Disabled {
			continue
		}
		usable = append(usable, auth)
	}
	return resetFirstWeights(usable, window, minWeight, now)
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

// resetFirstScore returns the normalized burn rate for one credential. A higher
// score means the credential should be spent sooner.
func resetFirstScore(sub ResetFirstSubscription, now time.Time, minWeight int64) int64 {
	if minWeight <= 0 {
		minWeight = 1
	}
	headroom := resetFirstHeadroom(sub)
	if !sub.HasReset {
		// Without a renewal boundary there is nothing to race, so rank by headroom
		// alone. Fully unknown credentials score zero and act as overflow capacity.
		if !sub.HasUtil {
			return 0
		}
		return int64(math.Round(headroom * float64(minWeight) * 100))
	}
	horizon := sub.ResetAt.Sub(now).Seconds()
	if horizon < resetFirstMinHorizonSeconds {
		horizon = resetFirstMinHorizonSeconds
	}
	weight := int64(math.Round(headroom / horizon * resetFirstHeadroomScale))
	if weight > resetFirstMaxWeight {
		weight = resetFirstMaxWeight
	}
	if weight < minWeight {
		weight = minWeight
	}
	return weight
}

// resetFirstWeights builds the dynamic weight vector for the candidate pool.
func resetFirstWeights(auths []*Auth, window string, minWeight int64, now time.Time) map[string]int64 {
	weights := make(map[string]int64, len(auths))
	if minWeight <= 0 {
		minWeight = 1
	}
	anySubscriptionData := false
	for _, auth := range auths {
		if auth == nil || strings.TrimSpace(auth.ID) == "" {
			continue
		}
		sub := parseResetFirstSubscription(auth, window, now)
		if sub.HasUtil || sub.HasReset {
			anySubscriptionData = true
		}
		weights[auth.ID] = resetFirstScore(sub, now, minWeight)
	}
	if !anySubscriptionData {
		// No credential exposes subscription data: fall back to the configured
		// credential weight so the pool still rotates evenly.
		for _, auth := range auths {
			if auth == nil || strings.TrimSpace(auth.ID) == "" {
				continue
			}
			weight := authWeight(auth)
			if weight <= 0 {
				weight = 1
			}
			weights[auth.ID] = weight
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
	_ = opts
	now := time.Now()
	// Revalidate availability here as well: the manager already filtered the pool, but
	// the selector must stay correct when embedded through other entry points.
	available, errAvailable := getSelectorAvailableAuths(ctx, auths, provider, model, now)
	if errAvailable != nil {
		return nil, errAvailable
	}
	candidates := positiveWeightAuths(available)
	if len(candidates) == 0 {
		return nil, &Error{Code: "auth_not_found", Message: "no auth available"}
	}
	window, minWeight := ResetFirstWindowSevenDay, int64(1)
	if s != nil {
		window, minWeight = s.window, s.minWeight
	}
	weights := resetFirstWeights(candidates, window, minWeight, now)
	return s.pickWeighted(provider, model, candidates, weights)
}

// pickWeighted performs one smooth weighted round-robin step over the pool.
func (s *ResetFirstSelector) pickWeighted(provider, model string, candidates []*Auth, weights map[string]int64) (*Auth, error) {
	key := strings.ToLower(strings.TrimSpace(provider)) + "::" + canonicalModelLookupKey(model)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states == nil {
		s.states = make(map[string]*resetFirstState)
	}
	state := s.states[key]
	if state == nil {
		if len(s.states) >= resetFirstMaxStateKeys {
			s.states = make(map[string]*resetFirstState)
		}
		state = &resetFirstState{current: make(map[string]int64)}
		s.states[key] = state
	}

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
