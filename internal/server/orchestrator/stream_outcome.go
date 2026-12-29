package orchestrator

import (
	"context"
	"errors"

	"github.com/looplj/axonhub/llm/httpclient"
)

// streamOutcome is the single monotonic view of a stream's terminal facts.
// Provider terminal outcomes outrank transport and context errors observed
// after them; a transport error can only be replaced by a completed outcome
// when aggregation provides explicit completion evidence.
type streamOutcome struct {
	terminalState          streamTerminalState
	terminalCause          error
	providerTerminal       bool
	aggregatedCompleted    bool
	validatedCompleted     bool
	transportErr           error
	contextErr             error
	contextState           streamTerminalState
	deadlineBeforeTerminal bool
	deliveryAcknowledged   bool
	deliveryErr            error
}

func (o *streamOutcome) observeDeliveryAcknowledgement() {
	o.deliveryAcknowledged = true
}

func (o *streamOutcome) observeDeliveryError(err error) {
	if o.deliveryErr == nil && err != nil {
		o.deliveryErr = err
	}
}

func (o streamOutcome) deliveryState() streamTerminalState {
	return o.deliveryDecision().state
}

func (o streamOutcome) deliveryDecision() streamOutcomeDecision {
	decision := o.finalDecision()
	// A provider failure remains authoritative, and a successful terminal write
	// cannot be undone by a later disconnect or trailing write failure.
	if o.deliveryAcknowledged || (o.providerTerminal && o.terminalState != streamTerminalCompleted) {
		return decision
	}
	if o.deliveryErr != nil && !(decision.state == streamTerminalFailed && decision.cause != nil) {
		state := streamTerminalFailed
		if errors.Is(o.deliveryErr, context.Canceled) {
			state = streamTerminalCanceled
		}
		return streamOutcomeDecision{state: state, cause: o.deliveryErr}
	}
	if decision.state != streamTerminalCompleted {
		return decision
	}
	decision.state = streamTerminalIncomplete
	decision.cause = errStreamDeliveryUnconfirmed
	return decision
}

type streamOutcomeDecision struct {
	state streamTerminalState
	cause error
}

func (o *streamOutcome) observeTerminal(state streamTerminalState) {
	if o.providerTerminal || state == streamTerminalNone {
		return
	}

	o.providerTerminal = true
	o.terminalState = state
	if state != streamTerminalCompleted {
		o.terminalCause = errors.New(string(state))
	}
}

func (o *streamOutcome) observeTerminalEvent(state streamTerminalState, event *httpclient.StreamEvent) {
	if o.providerTerminal || state == streamTerminalNone {
		return
	}
	o.observeTerminal(state)
	if state != streamTerminalCompleted {
		o.terminalCause = errors.New(streamTerminalErrorMessage(event, state))
	}
}

func (o *streamOutcome) observeAggregatedCompletion(completed bool) {
	if !o.providerTerminal && completed {
		o.aggregatedCompleted = true
	}
}

func (o *streamOutcome) observeValidatedCompletion() {
	if !o.providerTerminal {
		o.validatedCompleted = true
	}
}

func (o *streamOutcome) observeTransportError(err error) {
	if err == nil {
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		o.observeContextError(err)
		return
	}
	o.transportErr = err
}

func (o *streamOutcome) observeContextError(err error) {
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			if httpclient.IsWebSocketTransportVerdict(o.transportErr) {
				return
			}
			// The outer context repeats the bare deadline after the transport
			// has already reported it together with the upstream delivery risk.
			if o.contextState != streamTerminalFailed || !errors.Is(o.contextErr, httpclient.ErrRequestMayHaveExecuted) {
				o.contextErr = err
			}
			o.contextState = streamTerminalFailed
			o.deadlineBeforeTerminal = o.deadlineBeforeTerminal || !o.providerTerminal
			return
		}
		if o.contextState == streamTerminalNone {
			o.contextState = streamTerminalCanceled
			o.contextErr = err
		}
	}
}

func (o streamOutcome) finalDecision() streamOutcomeDecision {
	if o.contextState == streamTerminalFailed && o.deadlineBeforeTerminal {
		return streamOutcomeDecision{state: streamTerminalFailed, cause: o.contextErr}
	}
	if o.providerTerminal {
		return streamOutcomeDecision{state: o.terminalState, cause: o.terminalCause}
	}
	if o.validatedCompleted {
		return streamOutcomeDecision{state: streamTerminalCompleted}
	}
	if o.transportErr != nil {
		return streamOutcomeDecision{state: streamTerminalFailed, cause: o.transportErr}
	}
	if o.contextState == streamTerminalCanceled {
		return streamOutcomeDecision{state: streamTerminalCanceled, cause: o.contextErr}
	}
	if o.aggregatedCompleted {
		return streamOutcomeDecision{state: streamTerminalCompleted}
	}

	return streamOutcomeDecision{state: streamTerminalIncomplete, cause: ErrStreamIncomplete}
}

func (o streamOutcome) finalState() streamTerminalState {
	return o.finalDecision().state
}

func (o streamOutcome) hasFinalEvidence() bool {
	return o.providerTerminal || o.aggregatedCompleted || o.validatedCompleted
}
