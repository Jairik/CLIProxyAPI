package management

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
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
	h.mu.Lock()
	manager := h.authManager
	window := coreauth.ResetFirstWindowSevenDay
	minWeight := int64(1)
	strategy := ""
	if h.cfg != nil {
		if configured := strings.ToLower(strings.TrimSpace(h.cfg.Routing.ResetFirst.Window)); configured == coreauth.ResetFirstWindowFiveHour {
			window = coreauth.ResetFirstWindowFiveHour
		}
		minWeight = h.cfg.Routing.ResetFirst.MinWeight
		strategy = strings.ToLower(strings.TrimSpace(h.cfg.Routing.Strategy))
	}
	h.mu.Unlock()
	if manager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	if minWeight <= 0 {
		minWeight = 1
	}

	now := time.Now()
	insights := make([]resetFirstInsight, 0)
	var totalWeight int64
	auths := manager.List()
	weights := coreauth.ResetFirstWeightsFor(auths, window, minWeight, now)
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		auth.EnsureIndex()
		sub := coreauth.ResetFirstSubscriptionFor(auth, window, now)
		weight := int64(0)
		if !auth.Disabled {
			weight = weights[auth.ID]
		}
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
			Disabled:    auth.Disabled,
		}
		if insight.Label == "" {
			insight.Label = strings.TrimSpace(auth.ID)
		}
		if sub.HasReset {
			insight.ResetAt = sub.ResetAt.UTC().Format(time.RFC3339)
			insight.ResetInSecs = int64(sub.ResetAt.Sub(now).Seconds())
			if insight.ResetInSecs < 0 {
				insight.ResetInSecs = 0
			}
		}
		totalWeight += weight
		insights = append(insights, insight)
	}

	preferredIndex := -1
	for i := range insights {
		if totalWeight > 0 {
			insights[i].Share = float64(insights[i].Weight) / float64(totalWeight)
		}
		if insights[i].Disabled || insights[i].Weight <= 0 {
			continue
		}
		if preferredIndex < 0 || insights[i].Weight > insights[preferredIndex].Weight ||
			(insights[i].Weight == insights[preferredIndex].Weight && insights[i].ResetInSecs < insights[preferredIndex].ResetInSecs) {
			preferredIndex = i
		}
	}
	for i := range insights {
		insights[i].Preferred = i == preferredIndex
	}
	sort.SliceStable(insights, func(i, j int) bool {
		if insights[i].Weight == insights[j].Weight {
			return insights[i].ResetInSecs < insights[j].ResetInSecs
		}
		return insights[i].Weight > insights[j].Weight
	})

	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{
		"strategy":    strategy,
		"active":      strategy == "reset-first",
		"window":      window,
		"min_weight":  minWeight,
		"credentials": insights,
	})
}
