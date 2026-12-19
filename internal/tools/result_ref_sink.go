package tools

import (
	"context"
	"sync"
)

// ResultRefSink receives the immutable ResultRefs a tool stored while running.
// The runtime injects a fresh sink per tool call via context and persists what
// was collected on the tool result message, so later requests can resolve the
// artifact ids without reading the model-visible result text.
type ResultRefSink interface {
	AddResultRef(ref ResultRef)
}

// ResultRefCollector is the default ResultRefSink implementation. A fresh
// collector is created per tool execution, so concurrent and speculative tool
// runs never share state.
type ResultRefCollector struct {
	mu   sync.Mutex
	refs []ResultRef
}

// AddResultRef records a stored ResultRef.
func (c *ResultRefCollector) AddResultRef(ref ResultRef) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refs = append(c.refs, ref)
}

// Drain returns the collected references and clears the collector.
func (c *ResultRefCollector) Drain() []ResultRef {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.refs) == 0 {
		return nil
	}
	out := c.refs
	c.refs = nil
	return out
}

// WithResultRefSink returns a context carrying the given result ref sink. A
// nil sink leaves the context unchanged.
func WithResultRefSink(ctx context.Context, sink ResultRefSink) context.Context {
	if sink == nil {
		return ctx
	}
	return context.WithValue(ctx, resultRefSinkKey, sink)
}

// ResultRefSinkFromContext extracts the result ref sink from the context, or
// returns (nil, false) if absent.
func ResultRefSinkFromContext(ctx context.Context) (ResultRefSink, bool) {
	sink, ok := ctx.Value(resultRefSinkKey).(ResultRefSink)
	return sink, ok
}
