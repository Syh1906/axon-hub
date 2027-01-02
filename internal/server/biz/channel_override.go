package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"text/template/parse"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
)

// GetBodyOverrideOperations returns the cached override operations for the channel.
// If the operations haven't been parsed yet, it parses and caches them.
// Supports both legacy map format and new operation array format.
//
// WARNING: The returned slice is internal cached state.
// DO NOT modify the returned slice or its contents.
// Modifications will not persist and may cause data inconsistency.
func (c *Channel) GetBodyOverrideOperations() []objects.OverrideOperation {
	if c.cachedOverrideOps != nil {
		return c.cachedOverrideOps
	}

	if c.Settings != nil {
		// New schema field takes precedence. Even an explicit empty slice means "no overrides".
		if c.Settings.BodyOverrideOperations != nil {
			c.cachedOverrideOps = c.Settings.BodyOverrideOperations
			return c.cachedOverrideOps
		}
	}

	if c.Settings == nil || c.Settings.OverrideParameters == "" {
		c.cachedOverrideOps = make([]objects.OverrideOperation, 0)
		return c.cachedOverrideOps
	}

	ops, err := objects.ParseOverrideOperations(c.Settings.OverrideParameters)
	if err != nil {
		log.Warn(context.Background(), "failed to parse override operations",
			log.String("channel", c.Name),
			log.Cause(err),
		)
		c.cachedOverrideOps = make([]objects.OverrideOperation, 0)

		return c.cachedOverrideOps
	}

	c.cachedOverrideOps = ops

	return c.cachedOverrideOps
}

// GetHeaderOverrideOperations returns the cached override headers for the channel.
// If the headers haven't been loaded yet, it loads and caches them.
//
// WARNING: The returned slice is internal cached state.
// DO NOT modify the returned slice or its elements.
// Modifications will not persist and may cause data inconsistency.
func (c *Channel) GetHeaderOverrideOperations() []objects.OverrideOperation {
	if c.cachedOverrideHeaders != nil {
		return c.cachedOverrideHeaders
	}

	if c.Settings != nil {
		// New schema field takes precedence. Even an explicit empty slice means "no overrides".
		if c.Settings.HeaderOverrideOperations != nil {
			c.cachedOverrideHeaders = c.Settings.HeaderOverrideOperations
			return c.cachedOverrideHeaders
		}
	}

	if c.Settings == nil || len(c.Settings.OverrideHeaders) == 0 {
		c.cachedOverrideHeaders = make([]objects.OverrideOperation, 0)
		return c.cachedOverrideHeaders
	}

	c.cachedOverrideHeaders = objects.HeaderEntriesToOverrideOperations(c.Settings.OverrideHeaders)

	return c.cachedOverrideHeaders
}

const ClearHeaderDirective = "__AXONHUB_CLEAR__"

// MergeOverrideHeaders merges existing header operations with a template.
// - For set/delete ops, matching is by Path (case-insensitive). Template overrides existing.
// - For rename/copy ops, they are always appended.
// - Existing ops not mentioned in the template are preserved.
func MergeOverrideHeaders(existing, template []objects.OverrideOperation) []objects.OverrideOperation {
	result := make([]objects.OverrideOperation, 0, len(existing)+len(template))
	result = append(result, existing...)

	for _, op := range template {
		if op.Op == objects.OverrideOpRename || op.Op == objects.OverrideOpCopy {
			result = append(result, op)
			continue
		}

		_, index, found := lo.FindIndexOf(result, func(item objects.OverrideOperation) bool {
			return (item.Op == objects.OverrideOpSet || item.Op == objects.OverrideOpDelete) &&
				strings.EqualFold(item.Path, op.Path)
		})
		if !found {
			result = append(result, op)
			continue
		}

		result[index] = op
	}

	return result
}

// MergeOverrideParameters deep-merges two JSON object strings.
// - Both inputs must be JSON objects; otherwise, an error is returned.
// - Nested objects are merged recursively; scalars/arrays are overwritten by the template.
func MergeOverrideParameters(existing, template string) (string, error) {
	existingObj, err := parseJSONObject(existing)
	if err != nil {
		return "", fmt.Errorf("invalid existing override parameters: %w", err)
	}

	templateObj, err := parseJSONObject(template)
	if err != nil {
		return "", fmt.Errorf("invalid template override parameters: %w", err)
	}

	merged := deepMergeMap(existingObj, templateObj)

	bytes, err := json.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("failed to marshal merged override parameters: %w", err)
	}

	return string(bytes), nil
}

// NormalizeOverrideParameters converts empty or whitespace-only strings to "{}".
// This ensures consistent representation across the system.
func NormalizeOverrideParameters(params string) string {
	if strings.TrimSpace(params) == "" {
		return "{}"
	}

	return params
}

// A metadata key or literal named UpstreamAffinity is not the header hint.
// Inspect the syntax without executing any request-dependent template functions.
func UsesUpstreamAffinity(value string) bool {
	if !strings.Contains(value, ".UpstreamAffinity") || !strings.Contains(value, "{{") {
		return false
	}
	if value == "{{.UpstreamAffinity}}" {
		return true
	}
	t := parse.New("override")
	t.Mode = parse.SkipFuncCheck
	trees := make(map[string]*parse.Tree)
	if _, err := t.Parse(value, "", "", trees); err != nil {
		return false // The normal renderer owns invalid template reporting.
	}
	return affinityScope{dot: true, trees: trees}.reads(t.Root)
}

// Only root references denote the hint. In particular, with .Metadata
// changes dot but not $, and a named template receives its own root.
type affinityScope struct {
	dot     bool
	aliases []affinityAlias
	trees   map[string]*parse.Tree
}

type affinityAlias struct {
	name string
	root bool
}

func (s affinityScope) isRootAlias(name string) bool {
	for i := len(s.aliases) - 1; i >= 0; i-- {
		if alias := s.aliases[i]; alias.name == name {
			return alias.root
		}
	}
	return name == "$"
}

func (s *affinityScope) declare(pipe *parse.PipeNode) {
	if len(pipe.Decl) == 1 {
		s.aliases = append(s.aliases, affinityAlias{pipe.Decl[0].Ident[0], s.root(pipe)})
	}
}

func (s affinityScope) root(node parse.Node) bool {
	switch n := node.(type) {
	case *parse.DotNode:
		return s.dot
	case *parse.VariableNode:
		return len(n.Ident) == 1 && s.isRootAlias(n.Ident[0])
	case *parse.PipeNode:
		if n == nil {
			return false
		}
		// A non-empty result of and is always its last argument. For a
		// chained command that argument is the preceding pipeline result.
		for i := len(n.Cmds) - 1; i >= 0; i-- {
			args := n.Cmds[i].Args
			if i == 0 && len(args) == 1 {
				return s.root(args[0])
			}
			if fn, ok := args[0].(*parse.IdentifierNode); !ok || fn.Ident != "and" {
				return false
			}
			if i == 0 {
				return s.root(args[len(args)-1])
			}
		}
	}
	return false
}

func (s affinityScope) reads(node parse.Node) bool {
	switch n := node.(type) {
	case *parse.FieldNode:
		return s.dot && n.Ident[0] == "UpstreamAffinity"
	case *parse.VariableNode:
		return len(n.Ident) > 1 && s.isRootAlias(n.Ident[0]) && n.Ident[1] == "UpstreamAffinity"
	case *parse.ChainNode:
		return s.reads(n.Node) || s.root(n.Node) && n.Field[0] == "UpstreamAffinity"
	case *parse.ListNode:
		if n == nil {
			return false
		}
		for _, child := range n.Nodes {
			if s.reads(child) {
				return true
			}
			if action, ok := child.(*parse.ActionNode); ok {
				s.declare(action.Pipe)
			}
		}
	case *parse.ActionNode:
		return s.reads(n.Pipe)
	case *parse.PipeNode:
		if n != nil {
			for _, cmd := range n.Cmds {
				for _, arg := range cmd.Args {
					if s.reads(arg) {
						return true
					}
				}
			}
		}
	case *parse.IfNode:
		return s.branch(n.BranchNode, s.dot)
	case *parse.WithNode:
		return s.branch(n.BranchNode, s.root(n.Pipe))
	case *parse.RangeNode:
		return s.branch(n.BranchNode, false)
	case *parse.TemplateNode:
		if s.reads(n.Pipe) {
			return true
		}
		if t := s.trees[n.Name]; t != nil && s.root(n.Pipe) {
			delete(s.trees, n.Name) // Only inspect each root invocation once, including recursion.
			return affinityScope{dot: true, trees: s.trees}.reads(t.Root)
		}
	}
	return false
}

func (s affinityScope) branch(n parse.BranchNode, dot bool) bool {
	if s.reads(n.Pipe) {
		return true
	}
	s.declare(n.Pipe)
	body := s
	body.dot = dot
	return body.reads(n.List) || s.reads(n.ElseList)
}

func IsResponsesSessionHeader(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Session_id", "Session-Id", "X-Session-Id":
		return true
	}
	return false
}

func validateBodyAffinity(op objects.OverrideOperation) error {
	if UsesUpstreamAffinity(op.Value) || UsesUpstreamAffinity(op.Condition) {
		return fmt.Errorf(".UpstreamAffinity is only available in header overrides, not body operation %q", op.Op)
	}
	return nil
}

// ValidateOverrideParameters checks that params is valid JSON (object or array)
// and that it does not contain the "stream" field (frontend parity).
func ValidateOverrideParameters(params string) error {
	trimmed := strings.TrimSpace(params)
	if trimmed == "" {
		return nil
	}

	ops, err := objects.ParseOverrideOperations(trimmed)
	if err != nil {
		return err
	}

	for _, op := range ops {
		if err := validateBodyAffinity(op); err != nil {
			return err
		}
		if (op.Op == objects.OverrideOpSet || op.Op == objects.OverrideOpSetIfAbsent) && strings.EqualFold(op.Path, "stream") {
			return fmt.Errorf("override parameters cannot contain the field \"stream\"")
		}
	}

	return nil
}

// ValidateBodyOverrideOperations validates body override operations.
// - set/set_if_absent/delete/array_*: require non-empty Path
// - set_if_absent: requires a non-empty Value
// - rename/copy: require non-empty From and To
// - array_insert: requires Index
// - array_remove: requires Match.Path and Match.Eq
// - set/set_if_absent/array_*: cannot target the "stream" field.
func ValidateBodyOverrideOperations(ops []objects.OverrideOperation) error {
	for i, op := range ops {
		if err := validateBodyAffinity(op); err != nil {
			return err
		}
		switch op.Op {
		case objects.OverrideOpSet, objects.OverrideOpSetIfAbsent:
			if strings.TrimSpace(op.Path) == "" {
				return fmt.Errorf("body operation at index %d (%s) has an empty path", i, op.Op)
			}

			if op.Op == objects.OverrideOpSetIfAbsent && strings.TrimSpace(op.Value) == "" {
				return fmt.Errorf("body operation at index %d (set_if_absent) has an empty value", i)
			}

			if strings.EqualFold(op.Path, "stream") {
				return fmt.Errorf("override parameters cannot contain the field \"stream\"")
			}
		case objects.OverrideOpDelete:
			if strings.TrimSpace(op.Path) == "" {
				return fmt.Errorf("body operation at index %d (delete) has an empty path", i)
			}
		case objects.OverrideOpRename, objects.OverrideOpCopy:
			if strings.TrimSpace(op.From) == "" || strings.TrimSpace(op.To) == "" {
				return fmt.Errorf("body operation at index %d (%s) requires non-empty from and to", i, op.Op)
			}
		case objects.OverrideOpArrayAppend, objects.OverrideOpArrayPrepend, objects.OverrideOpArrayInsert, objects.OverrideOpArrayRemove:
			if strings.TrimSpace(op.Path) == "" {
				return fmt.Errorf("body operation at index %d (%s) has an empty path", i, op.Op)
			}

			if strings.EqualFold(op.Path, "stream") {
				return fmt.Errorf("override parameters cannot contain the field \"stream\"")
			}

			if op.Op == objects.OverrideOpArrayInsert && op.Index == nil {
				return fmt.Errorf("body operation at index %d (array_insert) requires an index", i)
			}

			if op.Op == objects.OverrideOpArrayRemove {
				if op.Match == nil {
					return fmt.Errorf("body operation at index %d (array_remove) requires a match", i)
				}

				if strings.TrimSpace(op.Match.Path) == "" {
					return fmt.Errorf("body operation at index %d (array_remove) requires a match path", i)
				}

				if strings.TrimSpace(op.Match.Eq) == "" {
					return fmt.Errorf("body operation at index %d (array_remove) requires a match eq value", i)
				}
			}
		default:
			return fmt.Errorf("body operation at index %d has unknown op %q", i, op.Op)
		}
	}

	return nil
}

// ValidateOverrideHeaders validates override header operations.
// - set/delete: require non-empty Path
// - rename/copy: require non-empty From and To.
func ValidateOverrideHeaders(ops []objects.OverrideOperation) error {
	for i, op := range ops {
		switch op.Op {
		case objects.OverrideOpSet:
			if strings.TrimSpace(op.Path) == "" {
				return fmt.Errorf("header operation at index %d (set) has an empty path", i)
			}
			if IsResponsesSessionHeader(op.Path) && UsesUpstreamAffinity(op.Value) {
				return fmt.Errorf("header operation at index %d: use a separate header for .UpstreamAffinity, not %q", i, op.Path)
			}
		case objects.OverrideOpDelete:
			if strings.TrimSpace(op.Path) == "" {
				return fmt.Errorf("header operation at index %d (delete) has an empty path", i)
			}
		case objects.OverrideOpRename, objects.OverrideOpCopy:
			if strings.TrimSpace(op.From) == "" || strings.TrimSpace(op.To) == "" {
				return fmt.Errorf("header operation at index %d (%s) requires non-empty from and to", i, op.Op)
			}
		case objects.OverrideOpSetIfAbsent:
			return fmt.Errorf("header operation at index %d (%s) is not supported on headers; it only applies to the body", i, op.Op)
		case objects.OverrideOpArrayAppend, objects.OverrideOpArrayPrepend, objects.OverrideOpArrayInsert, objects.OverrideOpArrayRemove:
			return fmt.Errorf("header operation at index %d (%s) is not supported on headers; array ops only apply to the body", i, op.Op)
		default:
			return fmt.Errorf("header operation at index %d has unknown op %q", i, op.Op)
		}
	}

	return nil
}

func ValidateOverrideHeaderEntries(headers []objects.HeaderEntry) error {
	ops := objects.HeaderEntriesToOverrideOperations(headers)
	return ValidateOverrideHeaders(ops)
}

func parseJSONObject(input string) (map[string]any, error) {
	if strings.TrimSpace(input) == "" {
		return map[string]any{}, nil
	}

	var parsed any
	if err := json.Unmarshal([]byte(input), &parsed); err != nil {
		return nil, fmt.Errorf("must be valid JSON: %w", err)
	}

	obj, ok := parsed.(map[string]any)
	if !ok || obj == nil {
		return nil, fmt.Errorf("override parameters must be a JSON object")
	}

	return obj, nil
}

func deepMergeMap(base, override map[string]any) map[string]any {
	result := make(map[string]any, len(base)+len(override))

	maps.Copy(result, base)

	for k, overrideVal := range override {
		if baseVal, exists := result[k]; exists {
			baseMap, baseIsMap := baseVal.(map[string]any)
			overrideMap, overrideIsMap := overrideVal.(map[string]any)

			if baseIsMap && overrideIsMap {
				result[k] = deepMergeMap(baseMap, overrideMap)
				continue
			}
		}

		result[k] = overrideVal
	}

	return result
}

// ApplyModelFetchHeaderOverrides applies the channel's header override operations to an
// HTTP request used for model-list probing.
//
// Model probing runs outside the LLM request pipeline, so there is no RenderContext to
// evaluate against: operations guarded by a Condition and set-values containing a template
// placeholder ("{{") are skipped. Unconditional literal operations use the same semantics as
// the chat/completion path (applyOverrideOperationToHeaders in
// internal/server/orchestrator/override.go): set, delete, rename, copy. The legacy
// "__AXONHUB_CLEAR__" value deletes the header.
func ApplyModelFetchHeaderOverrides(headers http.Header, ops []objects.OverrideOperation) {
	if headers == nil || len(ops) == 0 {
		return
	}

	for _, op := range ops {
		if op.Condition != "" {
			continue
		}

		switch op.Op {
		case objects.OverrideOpSet:
			if strings.Contains(op.Value, "{{") {
				// A templated value cannot be rendered without an LLM request context;
				// sending the raw template would corrupt the probe request.
				continue
			}

			if op.Value == ClearHeaderDirective {
				headers.Del(op.Path)
				continue
			}

			headers.Set(op.Path, op.Value)
		case objects.OverrideOpDelete:
			headers.Del(op.Path)
		case objects.OverrideOpRename:
			values := headers.Values(op.From)
			if len(values) == 0 {
				continue
			}

			headers.Del(op.From)

			for _, v := range values {
				headers.Add(op.To, v)
			}
		case objects.OverrideOpCopy:
			for _, v := range headers.Values(op.From) {
				headers.Add(op.To, v)
			}
		}
	}
}
