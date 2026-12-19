package tools

import (
	"context"
	"testing"
)

func TestResultRefCollectorDrainsIntoContext(t *testing.T) {
	base := context.Background()
	if got := WithResultRefSink(base, nil); got != base {
		t.Fatal("WithResultRefSink with nil sink replaced the context")
	}
	if sink, ok := ResultRefSinkFromContext(base); ok || sink != nil {
		t.Fatalf("absent result ref sink = %v, %t", sink, ok)
	}

	collector := &ResultRefCollector{}
	if got := collector.Drain(); got != nil {
		t.Fatalf("empty drain = %#v, want nil", got)
	}
	ctx := WithResultRefSink(base, collector)
	sink, ok := ResultRefSinkFromContext(ctx)
	if !ok || sink != collector {
		t.Fatalf("result ref sink = %v, %t, want collector", sink, ok)
	}
	first := ResultRef{ArtifactID: "1", ID: "sha256-first", ResultType: "type/a", RelPath: "artifacts/results/first.json", SHA256: "aa", SizeBytes: 1}
	second := ResultRef{ArtifactID: "2", ID: "sha256-second", ResultType: "type/b", RelPath: "artifacts/results/second.json", SHA256: "bb", SizeBytes: 2}
	sink.AddResultRef(first)
	sink.AddResultRef(second)
	drained := collector.Drain()
	if len(drained) != 2 || drained[0].ArtifactID != "1" || drained[1].ArtifactID != "2" {
		t.Fatalf("drained refs = %#v, want first then second", drained)
	}
	if got := collector.Drain(); got != nil {
		t.Fatalf("second drain = %#v, want nil", got)
	}
}
