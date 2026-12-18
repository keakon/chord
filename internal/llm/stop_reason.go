package llm

// IsOutputLimitStopReason reports whether a response stop reason means the
// output token limit cut the response short. Chat Completions and Responses
// report "length", Anthropic Messages reports "max_tokens", and Gemini reports
// "MAX_TOKENS".
func IsOutputLimitStopReason(stopReason string) bool {
	switch stopReason {
	case "length", "max_tokens", "MAX_TOKENS":
		return true
	default:
		return false
	}
}
