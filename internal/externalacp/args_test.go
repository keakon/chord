package externalacp

import (
	"reflect"
	"testing"
)

func TestValidateLaunchArgs(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"--agent", "reviewer"},
		{"--sandbox"},
		{"--disable-telemetry"},
		{"--agent", "reviewer", "--sandbox", "--disable-telemetry"},
		{"--agent=reviewer"},
		{"--endpoint", "https://example.invalid"},
		{"--dangerously-skip-permissions"},
		{"unexpected"},
	} {
		if err := ValidateLaunchArgs(args); err != nil {
			t.Errorf("ValidateLaunchArgs(%q) error = %v", args, err)
		}
	}

	for _, args := range [][]string{
		{""},
		{"--agent", ""},
		{"--agent", "reviewer\x00"},
		{"--unknown\x00"},
	} {
		if err := ValidateLaunchArgs(args); err == nil {
			t.Errorf("ValidateLaunchArgs(%q) succeeded", args)
		}
	}
}

func TestBuildArgs(t *testing.T) {
	input := []string{"--agent", "reviewer", "--sandbox", "--disable-telemetry"}
	args, err := BuildArgs(input)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"acp", "--stdio", "--agent", "reviewer", "--sandbox", "--disable-telemetry"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("BuildArgs() = %q, want %q", args, want)
	}
	if !reflect.DeepEqual(input, []string{"--agent", "reviewer", "--sandbox", "--disable-telemetry"}) {
		t.Fatalf("BuildArgs mutated input: %q", input)
	}

	if args, err := BuildArgs([]string{""}); err == nil || args != nil {
		t.Fatalf("BuildArgs() = (%q, %v), want (nil, error)", args, err)
	}
}
