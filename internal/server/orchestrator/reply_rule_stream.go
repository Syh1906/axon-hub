package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/pkg/replyrule"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

// Inspect at the client boundary so execution diagnostics retain the original failure.
type finalReplyStream struct {
	streams.Stream[*httpclient.StreamEvent]

	ctx     context.Context
	rules   *replyRuleMiddleware
	current *httpclient.StreamEvent
	err     error
}

func (s *finalReplyStream) Next() bool {
	if s.err != nil || !s.Stream.Next() {
		return false
	}
	s.current = s.Stream.Current()
	if s.current == nil {
		return true
	}
	body := s.current.Data
	kind := eventType(s.current)
	var failure error
	switch {
	case kind == "response.failed":
		failure = streamTerminalError(s.current)
	case kind == "error" || gjson.GetBytes(body, "error").IsObject():
		detail := gjson.GetBytes(body, "error")
		if !detail.IsObject() {
			detail = gjson.ParseBytes(body)
		}
		status := int(detail.Get("code").Int())
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		failure = &llm.ResponseError{StatusCode: status, Detail: llm.ErrorDetail{Message: detail.Get("message").String(), Code: detail.Get("code").String(), Type: detail.Get("type").String()}}
	}
	if failure != nil {
		sample := s.rules.sample(replyrule.Final)
		sample.Body, sample.Event = body, kind
		if ruled := s.rules.errorOverride(s.ctx, sample, failure, nil); ruled != nil {
			s.err = ruled
			return false
		}
	}
	return true
}
func (s *finalReplyStream) Current() *httpclient.StreamEvent { return s.current }
func (s *finalReplyStream) Err() error {
	if s.err != nil {
		return s.err
	}
	err := s.Stream.Err()
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, biz.ErrRequestInterrupted) {
		return err
	}
	if isLocalAdmissionError(err) || errors.Is(err, httpclient.ErrRequestMayHaveExecuted) {
		return err
	}
	s.err = err
	if ruled := s.rules.errorOverride(s.ctx, s.rules.sample(replyrule.Final), ClassifyUpstreamTransportError(err), nil); ruled != nil {
		s.err = ruled
	}
	return s.err
}

type ruleRead struct {
	event *httpclient.StreamEvent
	ok    bool
	err   error
}

func readRuleEvent(src streams.Stream[*httpclient.StreamEvent]) ruleRead {
	if src.Next() {
		return ruleRead{event: src.Current(), ok: true}
	}
	return ruleRead{err: src.Err()}
}

// On a pass-through timeout the next read still belongs to the client stream.
type pendingRuleRead struct {
	streams.Stream[*httpclient.StreamEvent]

	read    <-chan ruleRead
	current *httpclient.StreamEvent
	err     error
}

func (s *pendingRuleRead) Next() bool {
	if s.read == nil {
		s.current = nil
		return s.Stream.Next()
	}
	r := <-s.read
	s.read = nil
	s.current = r.event
	s.err = r.err
	return r.ok
}

func (s *pendingRuleRead) Current() *httpclient.StreamEvent {
	if s.current != nil {
		return s.current
	}
	return s.Stream.Current()
}

func (s *pendingRuleRead) Err() error {
	if s.read != nil {
		return nil
	}
	if s.err != nil {
		return s.err
	}
	return s.Stream.Err()
}

// Once metadata has been released, the first visible text still needs inspection.
type firstTextStream struct {
	streams.Stream[*httpclient.StreamEvent]

	inspect        func(streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error)
	current        *httpclient.StreamEvent
	err            error
	skipWhitespace bool
}

func (s *firstTextStream) Next() bool {
	if s.err != nil || !s.Stream.Next() {
		return false
	}
	s.current = s.Stream.Current()
	if s.inspect == nil || s.current == nil {
		return true
	}
	parts := firstTextParts(s.current, false)
	if len(parts) == 0 || s.skipWhitespace && !hasSubstantiveText(parts) {
		return true
	}
	guarded, err := s.inspect(streams.PrependStream(s.Stream, s.current))
	s.inspect = nil
	if err != nil {
		s.err = err
		return false
	}
	s.Stream = guarded
	if !s.Stream.Next() {
		return false
	}
	s.current = s.Stream.Current()
	return true
}
func (s *firstTextStream) Current() *httpclient.StreamEvent { return s.current }
func (s *firstTextStream) Err() error {
	if s.err != nil {
		return s.err
	}
	return s.Stream.Err()
}

func firstTextParts(ev *httpclient.StreamEvent, seen bool) []replyrule.TextPart {
	if !seen && strings.HasPrefix(eventType(ev), "response.") {
		return replyrule.EventTextParts(ev.Data)
	}
	return replyrule.TextParts(ev.Data)
}

func hasSubstantiveText(parts []replyrule.TextPart) bool {
	return slices.ContainsFunc(parts, func(part replyrule.TextPart) bool { return strings.TrimSpace(part.Text) != "" })
}

func (m *replyRuleMiddleware) inspectFirst(ctx context.Context, src streams.Stream[*httpclient.StreamEvent], headers http.Header) (streams.Stream[*httpclient.StreamEvent], error) {
	return m.inspectFirstWindow(ctx, src, headers, m.config)
}

func (m *replyRuleMiddleware) inspectFirstWindow(ctx context.Context, src streams.Stream[*httpclient.StreamEvent], headers http.Header, cfg replyrule.Config) (streams.Stream[*httpclient.StreamEvent], error) {
	s := m.sample(replyrule.First)
	s.Headers = headers
	var buffered []*httpclient.StreamEvent
	texts := map[int]string{}
	expected := ExpectedStreamChoices(m.outbound.state.Request)
	if req := m.outbound.state.RawProviderRequest; req != nil && expected < 2 {
		expected = int(gjson.GetBytes(req.Body, "generationConfig.candidateCount").Int())
	}
	bytesRead := 0
	substantive := false
	var deadline time.Time
	limit := func(tail streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
		s.MatchedRules = m.matched
		for _, id := range sortedChoices(texts) {
			s.Text = texts[id]
			if r := cfg.Incomplete(s); r.Terminal != nil {
				m.record(ctx, s, r)
				return nil, rejectedReply(r, s)
			}
		}
		if m.config.OnLimit == "error" {
			return nil, replyRuleError("first-content inspection limit", replyrule.Action{Kind: "error", Status: 502, Code: "reply_inspection_limit", Message: "Upstream reply inspection exceeded its configured limit."}, s.Status, nil)
		}
		if !substantive {
			remaining := cfg
			whitespace := len(texts) > 0
			if whitespace {
				// Only normalized rules can discard already delivered leading whitespace.
				remaining.Rules = slices.DeleteFunc(slices.Clone(cfg.Rules), func(r replyrule.Rule) bool { return !r.Normalize })
			}
			if remaining.Has(replyrule.First) {
				tail = &firstTextStream{Stream: tail, skipWhitespace: whitespace, inspect: func(s streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
					return m.inspectFirstWindow(ctx, s, headers, remaining)
				}}
			}
		}
		return streams.PrependStream(tail, buffered...), nil
	}

	for {
		var r ruleRead
		if deadline.IsZero() {
			r = readRuleEvent(src)
		} else {
			wait := time.Until(deadline)
			if wait <= 0 {
				return limit(src)
			}
			ready := make(chan ruleRead, 1)
			go func() {
				defer func() {
					if p := recover(); p != nil {
						log.Error(ctx, "Read upstream reply prefix", log.Any("panic", p))
						ready <- ruleRead{err: fmt.Errorf("read upstream reply prefix: %v", p)}
					}
				}()
				ready <- readRuleEvent(src)
			}()
			timer := time.NewTimer(wait)
			select {
			case r = <-ready:
				timer.Stop()
			case <-timer.C:
				return limit(&pendingRuleRead{Stream: src, read: ready})
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			}
		}
		if !r.ok {
			if r.err != nil {
				return nil, r.err
			}
			return streams.PrependStream(src, buffered...), nil
		}
		ev := r.event
		if deadline.IsZero() {
			deadline = time.Now().Add(time.Duration(m.config.WaitMS) * time.Millisecond)
		}
		buffered = append(buffered, ev)
		if ev == nil {
			if len(buffered) >= 256 {
				return limit(src)
			}
			continue
		}
		s.Body = ev.Data
		s.Event = eventType(ev)
		parts := firstTextParts(ev, substantive)
		substantive = substantive || hasSubstantiveText(parts)
		for _, p := range parts {
			texts[p.Choice] += p.Text
		}
		possible := false
		for _, id := range sortedChoices(texts) {
			s.Text = texts[id]
			s.MatchedRules = m.matched
			match := cfg.Evaluate(s)
			m.record(ctx, s, match)
			if match.Terminal != nil {
				return nil, rejectedReply(match, s)
			}
			possible = possible || cfg.CouldMatchFirst(s.Text)
		}
		if len(texts) > 0 && len(texts) >= expected && !possible {
			return streams.PrependStream(src, buffered...), nil
		}
		bytesRead += len(ev.Data)
		if bytesRead >= m.config.MaxBytes || len(buffered) >= 256 {
			return limit(src)
		}
	}
}

func eventType(ev *httpclient.StreamEvent) string {
	if ev.Type != "" {
		return ev.Type
	}
	return gjson.GetBytes(ev.Data, "type").Str
}

func (m *replyRuleMiddleware) inspectEvents(ctx context.Context, src streams.Stream[*httpclient.StreamEvent], headers http.Header) streams.Stream[*httpclient.StreamEvent] {
	return streams.MapErr(src, func(ev *httpclient.StreamEvent) (*httpclient.StreamEvent, error) {
		if ev == nil {
			return ev, nil
		}
		s := m.sample(replyrule.Event)
		s.Headers = headers
		s.Body = ev.Data
		s.Event = eventType(ev)
		s.Error = gjson.GetBytes(ev.Data, "error.message").Str
		parts := replyrule.EventTextParts(ev.Data)
		texts := replyrule.TextByChoice(parts)
		if len(texts) == 0 {
			texts[0] = ""
		}
		body := ev.Data
		changed := false
		for _, id := range sortedChoices(texts) {
			s.Text = texts[id]
			result := m.match(ctx, s)
			a := result.Terminal
			if a == nil {
				continue
			}
			if a.Kind == "error" {
				return nil, pipeline.WrapUpstreamError(rejectedReply(result, s))
			}
			replacement := ""
			if a.Kind == "replace" {
				replacement = a.Message
			}
			for _, part := range parts {
				if part.Choice != id {
					continue
				}
				var err error
				body, err = sjson.SetBytes(body, part.Path, replacement)
				if err != nil {
					return nil, err
				}
				changed = true
				replacement = ""
			}
		}
		if !changed {
			return ev, nil
		}
		copy := *ev
		copy.Data = body
		return &copy, nil
	})
}
