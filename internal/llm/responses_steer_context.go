package llm

import "context"

type responsesSteerRequestTuningKey struct{}

type responsesSteerRequestTuning struct {
	session      *ResponsesSteerSession
	continuation bool
}

func WithResponsesSteerSession(ctx context.Context, session *ResponsesSteerSession, continuation bool) context.Context {
	return context.WithValue(ctx, responsesSteerRequestTuningKey{}, responsesSteerRequestTuning{
		session:      session,
		continuation: continuation,
	})
}

func responsesSteerTuningFromContext(ctx context.Context) (RequestTuning, bool) {
	value, ok := ctx.Value(responsesSteerRequestTuningKey{}).(responsesSteerRequestTuning)
	if !ok || value.session == nil {
		return RequestTuning{}, false
	}
	return RequestTuning{
		ResponsesSteer:             value.session,
		ResponsesSteerContinuation: value.continuation,
	}, true
}
