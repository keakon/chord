//go:build unix

package externalsupervisor

import (
	"errors"
	"syscall"
	"testing"
)

func TestResolveGroupProbe(t *testing.T) {
	const pgid = 42
	unavailable := errors.New("group query unavailable")
	tests := []struct {
		name      string
		signalErr error
		state     GroupState
		queryErr  error
		want      GroupState
		wantQuery bool
	}{
		{
			name:      "signal refused and group empty",
			signalErr: syscall.EPERM,
			state:     GroupGone,
			want:      GroupGone,
			wantQuery: true,
		},
		{
			name:      "signal refused and group has members",
			signalErr: syscall.EPERM,
			state:     GroupAlive,
			want:      GroupAlive,
			wantQuery: true,
		},
		{
			name:      "signal refused and group query fails",
			signalErr: syscall.EPERM,
			queryErr:  unavailable,
			want:      GroupUnknown,
			wantQuery: true,
		},
		{
			name:      "signal refused without a group proof",
			signalErr: syscall.EPERM,
			state:     GroupUnknown,
			want:      GroupUnknown,
			wantQuery: true,
		},
		{
			name:      "group already gone",
			signalErr: syscall.ESRCH,
			want:      GroupGone,
		},
		{
			name: "group alive",
			want: GroupAlive,
		},
		{
			name:      "other signal probe error",
			signalErr: syscall.EINVAL,
			want:      GroupUnknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			queried := false
			got, err := resolveGroupProbe(pgid, tt.signalErr, func(got int) (GroupState, error) {
				queried = true
				if got != pgid {
					t.Fatalf("queried group = %d, want %d", got, pgid)
				}
				return tt.state, tt.queryErr
			})
			if got != tt.want {
				t.Fatalf("group state = %s, want %s", got, tt.want)
			}
			if queried != tt.wantQuery {
				t.Fatalf("group queried = %v, want %v", queried, tt.wantQuery)
			}
			if tt.want != GroupUnknown && err != nil {
				t.Fatalf("probe error = %v, want nil", err)
			}
			if tt.want == GroupUnknown && (!errors.Is(err, ErrIdentityMismatch) || !errors.Is(err, tt.signalErr)) {
				t.Fatalf("probe error = %v, want identity mismatch wrapping %v", err, tt.signalErr)
			}
			if tt.queryErr != nil && !errors.Is(err, tt.queryErr) {
				t.Fatalf("probe error = %v, want group query cause %v", err, tt.queryErr)
			}
		})
	}
}
