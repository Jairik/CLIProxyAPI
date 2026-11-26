package management

import (
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// resetFirstInsight is one credential's subscription state as the reset-first
// selector sees it, including the computed share of traffic.
type resetFirstInsight struct {
	AuthIndex   string  `json:"auth_index"`
	Name        string  `json:"name"`
	Label       string  `json:"label"`
	Provider    string  `json:"provider"`
	Window      string  `json:"window"`
	Utilization float64 `json:"utilization"`
	HasUtil     bool    `json:"has_utilization"`
	ResetAt     string  `json:"reset_at,omitempty"`
	ResetInSecs int64   `json:"reset_in_seconds,omitempty"`
	HasReset    bool    `json:"has_reset"`
	Status      string  `json:"status,omitempty"`
	Weight      int64   `json:"weight"`
	Share       float64 `json:"share"`
	Preferred   bool    `json:"preferred"`
	Disabled    bool    `json:"disabled"`
}

// GetResetFirstInsights reports how the reset-first strategy currently ranks and
// splits credentials. It is read-only and does not move any routing state.
func (h *Handler) GetResetFirstInsights(c *gin.Context) {
	if h == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "handler unavailable"})
		return
	}
	model := strings.TrimSpace(c.Query("model"))
	providers := strings.FieldsFunc(c.Query("provider"), func(r rune) bool { return r == ',' })
	providers = slices.DeleteFunc(providers, func(provider string) bool { return strings.TrimSpace(provider) == "" })
	scoped := model != "" && len(providers) > 0
	if !scoped && (model != "" || len(providers) > 0) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "provider and model are both required to preview traffic shares"})
		return
	}

	h.mu.Lock()
	manager := h.authManager
	var opts coreauth.ResetFirstOptions
	var configuredStrategy string
	if h.cfg != nil {
		opts.Window = h.cfg.Routing.ResetFirst.Window
		opts.MinWeight = h.cfg.Routing.ResetFirst.MinWeight
		configuredStrategy = h.cfg.Routing.Strategy
	}
	h.mu.Unlock()
	if manager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	opts = opts.Normalized()
	strategy := config.CanonicalRoutingStrategy(configuredStrategy)
	now := time.Now()
	insights := make([]resetFirstInsight, 0)
	var totalWeight int64
	var auths []*coreauth.Auth
	var weights map[string]int64
	if scoped {
		auths = manager.ResetFirstCandidates(c.Request.Context(), providers, model, now)
		weights = coreauth.ResetFirstWeightsFor(auths, opts.Window, opts.MinWeight, now)
	} else {
		// The overview can show renewal times without implying a routing share.
		auths = manager.List()
	}
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		auth.EnsureIndex()
		sub := coreauth.ResetFirstSubscriptionFor(auth, opts.Window, now)
		weight := weights[auth.ID]
		insight := resetFirstInsight{
			AuthIndex:   auth.Index,
			Name:        auth.FileName,
			Label:       strings.TrimSpace(auth.Label),
			Provider:    strings.TrimSpace(auth.Provider),
			Window:      sub.Window,
			Utilization: sub.Utilization,
			HasUtil:     sub.HasUtil,
			HasReset:    sub.HasReset,
			Status:      sub.Status,
			Weight:      weight,
			Disabled:    auth.Disabled || auth.Status == coreauth.StatusDisabled,
		}
		if insight.Label == "" {
			insight.Label = strings.TrimSpace(auth.ID)
		}
		if sub.HasReset {
			insight.ResetAt = sub.ResetAt.UTC().Format(time.RFC3339)
			insight.ResetInSecs = int64(sub.ResetAt.Sub(now).Seconds())
		}
		totalWeight += weight
		insights = append(insights, insight)
	}

	sort.Slice(insights, func(i, j int) bool {
		if insights[i].Weight == insights[j].Weight {
			return insights[i].AuthIndex < insights[j].AuthIndex
		}
		return insights[i].Weight > insights[j].Weight
	})
	if totalWeight > 0 {
		insights[0].Preferred = true
		for i := range insights {
			insights[i].Share = float64(insights[i].Weight) / float64(totalWeight)
		}
	}

	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{
		"strategy":    strategy,
		"active":      strategy == "reset-first",
		"scoped":      scoped,
		"window":      opts.Window,
		"min_weight":  opts.MinWeight,
		"credentials": insights,
	})
}
