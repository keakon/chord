package tools

// The package-level test profile shortens kill and poll waits; see
// UseShortJobTimingsForTest for why jobOutputDrainGrace keeps its production
// value.
func init() {
	UseShortJobTimingsForTest()
}
