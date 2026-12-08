package llm

import "github.com/keakon/chord/internal/toolname"

// completeRawArgs returns the provider-delivered Complete argument bytes before
// any empty-payload fallback, JSON-string unwrapping, canonicalization, or
// zero-width cleaning. Only Complete is retained: its rejection snapshot must
// show what the model submitted. An empty result means the provider delivered no
// argument bytes, so callers must report the original as unavailable instead of
// substituting a fallback object.
func completeRawArgs(name, args string) string {
	if toolname.Normalize(name) == toolname.Complete {
		return args
	}
	return ""
}
