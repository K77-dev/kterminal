package agent

import (
	"sync"
	"time"

	"kterminal/internal/catalog"
)

type modelHealth struct {
	mu           sync.Mutex
	blocked      map[string]time.Time
	blockTTL     time.Duration
}

func newModelHealth() *modelHealth {
	return &modelHealth{
		blocked:  map[string]time.Time{},
		blockTTL: 5 * time.Minute,
	}
}

func (h *modelHealth) block(model string) {
	if h == nil || model == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.blockTTL > 0 {
		h.blocked[model] = time.Now().Add(h.blockTTL)
	} else {
		h.blocked[model] = time.Time{}
	}
}

func (h *modelHealth) isBlocked(model string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if expiry, ok := h.blocked[model]; ok {
		if expiry.IsZero() || time.Now().Before(expiry) {
			return true
		}
		delete(h.blocked, model)
	}
	return false
}

func (h *modelHealth) filter(models []catalog.Model) []catalog.Model {
	if h == nil {
		return models
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.blocked) == 0 {
		return models
	}
	now := time.Now()
	out := make([]catalog.Model, 0, len(models))
	for _, m := range models {
		if expiry, ok := h.blocked[m.Name]; !ok || expiry.IsZero() || now.After(expiry) {
			if ok && (expiry.IsZero() || now.After(expiry)) {
				delete(h.blocked, m.Name)
			}
			out = append(out, m)
		}
	}
	return out
}
