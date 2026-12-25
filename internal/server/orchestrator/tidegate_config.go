// 基于 xxy985 在 Syh1906/axon-hub-plugins 贡献的 Tidegate（Apache-2.0，af065e9）。
// 宿主按已授权的插件配置加载规则，每次请求使用同一份策略。
package orchestrator

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

type tgConfig struct {
	WindowSeconds   int       `json:"windowSeconds"`
	Threshold       int       `json:"threshold"`
	CooldownMinutes int       `json:"cooldownMinutes"`
	Routes          []tgRoute `json:"routes"`
}

type tgLane struct {
	Key   int `json:"apiKeyId"`
	Front int `json:"primaryChannelId"`
	Base  int `json:"fallbackChannelId"`
}

type tgRoute struct {
	Model         string   `json:"model"`
	Lanes         []tgLane `json:"lanes"`
	Primary       []string `json:"primary"`
	Fallback      []string `json:"fallback"`
	NativeRetries bool     `json:"nativeRetries"`

	// A non-nil value protects a primary; nil identifies a known fallback.
	gates map[string]*tgCircuit
}

// One route per public name. All its lanes observe the same upstream quota.
type ModelCircuitPolicy map[string]*tgRoute

// ParseModelCircuitPolicy accepts only routing data. The installer cannot supply a state directory.
func ParseModelCircuitPolicy(data []byte) (ModelCircuitPolicy, error) {
	var cfg tgConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, err
	}
	if dec.Decode(new(any)) != io.EOF || len(cfg.Routes) == 0 {
		return nil, errors.New("expected one configuration with nonempty routes")
	}
	if cfg.WindowSeconds < 1 || cfg.WindowSeconds > 86400 || cfg.Threshold < 1 || cfg.Threshold > 1000 || cfg.CooldownMinutes < 1 || cfg.CooldownMinutes > 10080 {
		return nil, errors.New("expected windowSeconds 1–86400, threshold 1–1000 and cooldownMinutes 1–10080")
	}
	routes := make(ModelCircuitPolicy)
	for i := range cfg.Routes {
		r := &cfg.Routes[i]
		if r.Model == "" || r.Model != strings.TrimSpace(r.Model) || routes[r.Model] != nil || len(r.Primary) == 0 || len(r.Lanes) == 0 {
			return nil, fmt.Errorf("routes[%d]: expected unique model, primaries and lanes", i)
		}
		if r.NativeRetries && len(r.Primary) != 1 {
			return nil, fmt.Errorf("routes[%d]: nativeRetries requires exactly one primary", i)
		}
		used := map[[2]int]bool{}
		for _, l := range r.Lanes {
			if l.Key <= 0 || l.Front <= 0 || l.Base <= 0 || l.Front == l.Base && !r.NativeRetries {
				return nil, fmt.Errorf("routes[%d]: expected positive IDs and separate channels in tiered mode", i)
			}
			front, base := [2]int{l.Key, l.Front}, [2]int{l.Key, l.Base}
			if used[front] || used[base] {
				return nil, fmt.Errorf("routes[%d]: ambiguous channel for API key", i)
			}
			used[front], used[base] = true, true
		}
		r.gates = make(map[string]*tgCircuit)
		for j, actual := range append(r.Primary, r.Fallback...) {
			if _, found := r.gates[actual]; found || actual == "" || actual != strings.TrimSpace(actual) {
				return nil, fmt.Errorf("routes[%d]: empty or duplicate upstream model", i)
			}
			var gate *tgCircuit
			if j < len(r.Primary) {
				gate = &tgCircuit{name: "tidegate: " + r.Model + " / " + actual, threshold: cfg.Threshold, window: time.Duration(cfg.WindowSeconds) * time.Second, pause: time.Duration(cfg.CooldownMinutes) * time.Minute}
			}
			r.gates[actual] = gate
		}
		routes[r.Model] = r
	}
	return routes, nil
}

func (routes ModelCircuitPolicy) enabled(s *PersistenceState) bool {
	if len(routes) == 0 || s == nil || s.APIKey == nil {
		return false
	}
	for _, r := range routes {
		for _, l := range r.Lanes {
			if l.Key == s.APIKey.ID {
				return true
			}
		}
	}
	return false
}

// A partial selector result is legitimate; a mixed or unrecognized one stays
// entirely native. Never add a missing channel, permission or upstream model.
func (routes ModelCircuitPolicy) match(s *PersistenceState) *tgRoute {
	if s == nil || s.APIKey == nil || len(s.ChannelModelsCandidates) == 0 {
		return nil
	}
	r := routes[s.OriginalModel]
	if r == nil {
		return nil
	}
	var lane *tgLane
	hasPrimary := false
	for _, c := range s.ChannelModelsCandidates {
		if c == nil || c.Channel == nil || c.Channel.Channel == nil || len(c.Models) == 0 {
			return nil
		}
		id := c.Channel.ID
		if lane == nil {
			for i, l := range r.Lanes {
				if l.Key == s.APIKey.ID && (l.Front == id || l.Base == id) {
					lane = &r.Lanes[i]
					break
				}
			}
		}
		if lane == nil || (id != lane.Front && id != lane.Base) {
			return nil
		}
		for _, m := range c.Models {
			gate, ok := r.gates[m.ActualModel]
			if !ok {
				return nil
			}
			if !r.NativeRetries {
				if gate != nil && (id != lane.Front || c.Priority != 0) ||
					gate == nil && (id != lane.Base || c.Priority != 1) {
					return nil
				}
			}
			hasPrimary = hasPrimary || gate != nil
		}
	}
	if r.NativeRetries && !hasPrimary {
		return nil
	}
	return r
}

// ReuseUnchangedRoutes runs only before publication. Older requests may still
// hold a probe, so equivalent rules must retain the same circuit and epoch.
func (routes ModelCircuitPolicy) ReuseUnchangedRoutes(previous ModelCircuitPolicy) {
	for name, rule := range routes {
		old := previous[name]
		if old == nil || rule.NativeRetries != old.NativeRetries || !slices.Equal(rule.Lanes, old.Lanes) ||
			!slices.Equal(rule.Primary, old.Primary) || !slices.Equal(rule.Fallback, old.Fallback) {
			continue
		}
		primary := rule.Primary[0]
		a, b := rule.gates[primary], old.gates[primary]
		if a.window == b.window && a.pause == b.pause && a.threshold == b.threshold {
			routes[name] = old
		}
	}
}

type ModelCircuitStatus struct {
	RequestModel string
	PrimaryModel string
	Phase        string
	Failures     int
	RetryAt      *time.Time
}

// Snapshot observes the current instance without reserving a recovery probe.
func (routes ModelCircuitPolicy) Snapshot() []*ModelCircuitStatus {
	names := make([]string, 0, len(routes))
	for name := range routes {
		names = append(names, name)
	}
	slices.Sort(names)
	result := make([]*ModelCircuitStatus, 0)
	for _, name := range names {
		route := routes[name]
		for _, primary := range route.Primary {
			status := route.gates[primary].snapshot()
			status.RequestModel = name
			status.PrimaryModel = primary
			result = append(result, status)
		}
	}
	return result
}

func (g *tgCircuit) snapshot() *ModelCircuitStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.currentTime()
	s := &ModelCircuitStatus{Phase: "normal"}
	if g.until.IsZero() {
		for _, at := range g.recent {
			if now.Sub(at) <= g.window {
				s.Failures++
			}
		}
		return s
	}
	until := g.until
	s.RetryAt = &until
	s.Failures = g.trippedAtCount
	switch {
	case g.probing:
		s.Phase = "probing"
	case now.Before(until):
		s.Phase = "open"
	default:
		s.Phase = "ready"
	}
	return s
}
