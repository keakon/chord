//go:build darwin

package externalsupervisor

import (
	"errors"

	"golang.org/x/sys/unix"
)

// XNU handles getpriority(PRIO_PGRP) under the group lock and reports ESRCH
// when there are no members. Unlike process-table enumeration, this does not
// lose a surviving child if a member forks and exits during the query.
func probeGroupWithoutSignal(pgid int) (GroupState, error) {
	_, err := unix.Getpriority(unix.PRIO_PGRP, pgid)
	switch {
	case err == nil:
		return GroupAlive, nil
	case errors.Is(err, unix.ESRCH):
		return GroupGone, nil
	default:
		return GroupUnknown, err
	}
}
