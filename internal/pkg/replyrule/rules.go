package replyrule

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

type Stage string

const (
	Received Stage = "received"
	First    Stage = "first"
	Event    Stage = "event"
	Retry    Stage = "retry"
	Final    Stage = "final"
)

type Config struct {
	Mode     string `json:"mode"`
	Rules    []Rule `json:"rules"`
	MaxBytes int    `json:"maxBytes,omitempty"`
	WaitMS   int    `json:"waitMs,omitempty"`
	OnLimit  string `json:"onLimit,omitempty"`
}

type Rule struct {
	Name             string      `json:"name"`
	Enabled          bool        `json:"enabled"`
	Priority         int         `json:"priority"`
	Stage            Stage       `json:"stage"`
	Any              bool        `json:"any,omitempty"`
	Normalize        bool        `json:"normalize,omitempty"`
	Prefixes         []string    `json:"prefixes,omitempty"`
	RejectIncomplete bool        `json:"rejectIncomplete,omitempty"`
	Conditions       []Condition `json:"conditions"`
	Actions          []Action    `json:"actions"`
}
type Condition struct {
	Field string `json:"field"`
	Path  string `json:"path,omitempty"`
	Match string `json:"match"`
	Value string `json:"value"`
	re    *regexp.Regexp
}
type Action struct {
	Kind    string          `json:"kind"`
	Status  int             `json:"status,omitempty"`
	Code    string          `json:"code,omitempty"`
	Message string          `json:"message,omitempty"`
	Body    json.RawMessage `json:"body,omitempty"`
	Retry   bool            `json:"retry,omitempty"`
}
type Sample struct {
	Stage        Stage           `json:"stage"`
	Status       int             `json:"status,omitempty"`
	Headers      http.Header     `json:"headers,omitempty"`
	Body         json.RawMessage `json:"body,omitempty"`
	Text         string          `json:"text,omitempty"`
	Event        string          `json:"event,omitempty"`
	Error        string          `json:"error,omitempty"`
	Attempt      int             `json:"attempt,omitempty"`
	Model        string          `json:"model,omitempty"`
	MatchedRules []string        `json:"matchedRules,omitempty"`
}
type Result struct {
	Matched  []string `json:"matched"`
	Terminal *Action  `json:"terminal,omitempty"`
	Logs     []string `json:"logs,omitempty"`
	Rule     string   `json:"rule,omitempty"`
}

func Parse(data []byte) (Config, error) {
	var cfg Config
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if !json.Valid(data) {
		return cfg, fmt.Errorf("invalid reply rule JSON")
	}
	if err := d.Decode(&cfg); err != nil {
		return cfg, err
	}
	if !slices.Contains([]string{"inherit", "custom", "off"}, cfg.Mode) {
		return cfg, fmt.Errorf("unknown rule mode %q", cfg.Mode)
	}
	if cfg.MaxBytes < 0 || cfg.MaxBytes > 1<<20 || cfg.WaitMS < 0 || cfg.WaitMS > 60000 || !slices.Contains([]string{"", "pass", "error"}, cfg.OnLimit) {
		return cfg, fmt.Errorf("invalid first-content inspection limits")
	}
	for i := range cfg.Rules {
		if err := cfg.Rules[i].validate(); err != nil {
			return cfg, fmt.Errorf("rule %d (%s): %w", i+1, cfg.Rules[i].Name, err)
		}
	}
	return cfg, nil
}

func (r *Rule) validate() error {
	if strings.TrimSpace(r.Name) == "" || len(r.Conditions) == 0 || len(r.Actions) == 0 {
		return fmt.Errorf("name, conditions and actions are required")
	}
	if !slices.Contains([]Stage{Received, First, Event, Retry, Final}, r.Stage) {
		return fmt.Errorf("invalid stage %q", r.Stage)
	}
	for _, prefix := range r.Prefixes {
		if strings.TrimSpace(prefix) == "" {
			return fmt.Errorf("empty text prefix")
		}
	}
	if r.RejectIncomplete && (r.Stage != First || len(r.Prefixes) == 0 || r.Actions[len(r.Actions)-1].Kind != "error") {
		return fmt.Errorf("rejectIncomplete requires a first-content rule with a prefix and an error action")
	}
	for i := range r.Conditions {
		c := &r.Conditions[i]
		if c.Value == "" || !slices.Contains([]string{"text", "status", "header", "json", "event", "error", "attempt", "model", "matchedRule"}, c.Field) {
			return fmt.Errorf("invalid condition %q", c.Field)
		}
		if (c.Field == "header" || c.Field == "json") && strings.TrimSpace(c.Path) == "" {
			return fmt.Errorf("%s requires a path", c.Field)
		}
		switch c.Match {
		case "regex":
			re, err := regexp.Compile(c.Value)
			if err != nil {
				return err
			}
			c.re = re
		case "prefix", "exact", "contains":
		default:
			return fmt.Errorf("invalid match %q", c.Match)
		}
	}
	for i, a := range r.Actions {
		switch a.Kind {
		case "log":
			continue
		case "error":
			if a.Status < 400 || a.Status > 599 || strings.TrimSpace(a.Message) == "" {
				return fmt.Errorf("an error requires HTTP 400–599 and a client message")
			}
			if len(a.Body) > 0 && (r.Stage == Event || !gjson.ParseBytes(a.Body).IsObject()) {
				return fmt.Errorf("custom error body must be a JSON object before streaming")
			}
		case "drop", "replace":
			if r.Stage != Event {
				return fmt.Errorf("%s requires the stream event stage", a.Kind)
			}
		default:
			return fmt.Errorf("invalid action %q", a.Kind)
		}
		if i != len(r.Actions)-1 {
			return fmt.Errorf("terminal action must be last")
		}
	}
	return nil
}

// Effective keeps channel rules first at equal priority. Each stage runs independently.
func Effective(global, channel Config) Config {
	out := global
	if channel.Mode == "off" {
		return Config{Mode: "off"}
	}
	out.Rules = nil
	if channel.Mode == "custom" {
		out.Rules = append(out.Rules, channel.Rules...)
		if channel.MaxBytes != 0 {
			out.MaxBytes = channel.MaxBytes
		}
		if channel.WaitMS != 0 {
			out.WaitMS = channel.WaitMS
		}
		if channel.OnLimit != "" {
			out.OnLimit = channel.OnLimit
		}
	}
	if global.Mode != "off" {
		out.Rules = append(out.Rules, global.Rules...)
	}
	sort.SliceStable(out.Rules, func(i, j int) bool { return out.Rules[i].Priority < out.Rules[j].Priority })
	if out.MaxBytes == 0 {
		out.MaxBytes = 4096
	}
	if out.WaitMS == 0 {
		out.WaitMS = 1500
	}
	return out
}

func (cfg Config) Has(stage Stage) bool {
	for _, r := range cfg.Rules {
		if r.Enabled && r.Stage == stage {
			return true
		}
	}
	return false
}

func normalized(s string, enabled bool) string {
	if enabled {
		return strings.Join(strings.Fields(s), " ")
	}
	return s
}

func (r Rule) prefixPossible(text string, partial bool) bool {
	if len(r.Prefixes) == 0 {
		return true
	}
	t := normalized(text, r.Normalize)
	for _, prefix := range r.Prefixes {
		p := normalized(prefix, r.Normalize)
		if strings.HasPrefix(t, p) || (partial && strings.HasPrefix(p, t)) {
			return true
		}
	}
	return false
}

func (cfg Config) CouldMatchFirst(text string) bool {
	for _, r := range cfg.Rules {
		if r.Enabled && r.Stage == First && r.prefixPossible(text, true) {
			return true
		}
	}
	return false
}

// Incomplete evaluates the configured fallback only while a visible prefix is ambiguous.
func (cfg Config) Incomplete(s Sample) Result {
	for _, r := range cfg.Rules {
		if !r.Enabled || !r.RejectIncomplete || strings.TrimSpace(s.Text) == "" || !r.prefixPossible(s.Text, true) {
			continue
		}
		if !r.Any && slices.ContainsFunc(r.Conditions, func(c Condition) bool {
			switch c.Field {
			case "status", "header", "model", "attempt", "matchedRule":
				return !c.matches(s, r.Normalize)
			}
			return false
		}) {
			continue
		}
		result := Result{Matched: []string{r.Name}, Rule: r.Name, Terminal: &r.Actions[len(r.Actions)-1]}
		if slices.ContainsFunc(r.Actions, func(a Action) bool { return a.Kind == "log" }) {
			result.Logs = result.Matched
		}
		return result
	}
	return Result{}
}

func (c Condition) matches(s Sample, normalize bool) bool {
	var v string
	switch c.Field {
	case "matchedRule":
		return slices.ContainsFunc(s.MatchedRules, func(name string) bool { return c.matchesValue(name, normalize) })
	case "text":
		v = s.Text
	case "error":
		v = s.Error
	case "status":
		if s.Status == 0 {
			return false
		}
		v = strconv.Itoa(s.Status)
	case "header":
		values := s.Headers.Values(c.Path)
		if len(values) == 0 {
			for name, raw := range s.Headers {
				if strings.EqualFold(name, c.Path) {
					values = raw
					break
				}
			}
		}
		v = strings.Join(values, ", ")
	case "json":
		p := gjson.GetBytes(s.Body, c.Path)
		if !p.Exists() {
			return false
		}
		v = p.String()
	case "event":
		v = s.Event
	case "attempt":
		v = strconv.Itoa(s.Attempt)
	case "model":
		v = s.Model
	}
	return c.matchesValue(v, normalize)
}

func (c Condition) matchesValue(v string, normalize bool) bool {
	if v == "" {
		return false
	}
	v = normalized(v, normalize)
	if c.Match == "regex" {
		return c.re != nil && c.re.MatchString(v)
	}
	want := normalized(c.Value, normalize)
	switch c.Match {
	case "exact":
		return v == want
	case "prefix":
		return strings.HasPrefix(v, want)
	default:
		return strings.Contains(v, want)
	}
}

func (cfg Config) Evaluate(s Sample) Result {
	result := Result{Matched: []string{}}
	for _, r := range cfg.Rules {
		if !r.Enabled || r.Stage != s.Stage || !r.prefixPossible(s.Text, false) {
			continue
		}
		match := !r.Any
		for _, c := range r.Conditions {
			if c.matches(s, r.Normalize) == r.Any {
				match = r.Any
				break
			}
		}
		if !match {
			continue
		}
		result.Matched = append(result.Matched, r.Name)
		for _, a := range r.Actions {
			if a.Kind == "log" {
				result.Logs = append(result.Logs, r.Name)
				continue
			}
			result.Terminal = &a
			result.Rule = r.Name
			return result
		}
	}
	return result
}
