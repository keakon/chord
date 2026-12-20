package tools

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestCompactContextNormalizationIsIdempotent(t *testing.T) {
	raw := json.RawMessage(`{"active_objective":"finish parser","next_step":"run tests","retired_items":[" obsolete decision "],"state_files":["./notes/current.md"]}`)
	args, err := testCompactValidator().ParseCompactContextArgs(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(args.RetiredItems, []string{"obsolete decision"}) || !slices.Equal(args.StateFiles, []string{"notes/current.md"}) {
		t.Fatalf("unexpected normalization: %+v", args)
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	again, err := testCompactValidator().ParseCompactContextArgs(encoded)
	if err != nil || !slices.Equal(again.RetiredItems, args.RetiredItems) || !slices.Equal(again.StateFiles, args.StateFiles) {
		t.Fatalf("normalization not idempotent: %+v, %v", again, err)
	}
}

func TestCompactContextDeduplicatesBeforeBudgetCheck(t *testing.T) {
	validator := CompactContextValidator{ContinuationStateMaxTokens: 100}
	args := CompactContextArgs{ActiveObjective: "finish parser", NextStep: "run tests"}
	for range 12 {
		args.Completed = append(args.Completed, "parser syntax verified against the specification")
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := validator.ParseCompactContextArgs(encoded)
	if err != nil || len(parsed.Completed) != 1 {
		t.Fatalf("duplicate entries wasted budget: %+v, %v", parsed, err)
	}
}
