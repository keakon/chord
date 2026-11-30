//go:build unix && !darwin

package externalsupervisor

// A /proc scan can miss hidden or newly forked members. Without a reliable
// group query, a denied signal probe leaves cleanup unproven.
func probeGroupWithoutSignal(int) (GroupState, error) {
	return GroupUnknown, nil
}
