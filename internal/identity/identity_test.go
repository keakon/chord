package identity

import (
	"reflect"
	"testing"
)

func TestFilterOSC7577TokenEnvironment(t *testing.T) {
	env := []string{
		"PATH=/usr/bin:/bin",
		OSC7577TokenEnv + "=parent-token",
		"osc7577_token=lowercase-token",
		"OTHER=keep",
	}
	got := FilterOSC7577TokenEnvironment(env)
	want := []string{"PATH=/usr/bin:/bin", "OTHER=keep"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FilterOSC7577TokenEnvironment() = %#v, want %#v", got, want)
	}
	if len(env) != 4 {
		t.Fatalf("FilterOSC7577TokenEnvironment mutated input: %#v", env)
	}
}
