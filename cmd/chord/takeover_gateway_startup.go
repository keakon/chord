package main

import (
	"context"
	"fmt"

	"github.com/keakon/chord/internal/recovery"
)

// claimIncomingGatewayStartup validates the binding before app initialization,
// then takes the session lock and rechecks the complete checkpoint identity.
func claimIncomingGatewayStartup(ctx context.Context, sid, transferID, binding, checkpointID string) (sessionStartupPlan, recovery.TakeoverCheckpointIdentity, string, error) {
	loc, err := locateTakeover(ctx, "", sid)
	if err != nil {
		return sessionStartupPlan{}, recovery.TakeoverCheckpointIdentity{}, "", err
	}
	snapshot, err := recovery.NewRecoveryManager(loc.sessionDir).Recover()
	if err != nil {
		return sessionStartupPlan{}, recovery.TakeoverCheckpointIdentity{}, "", fmt.Errorf("restore_failed: read incoming transfer: %w", err)
	}
	pause := snapshot.Pause
	if pause == nil || pause.Identity.TransferID != transferID || pause.Identity.TargetKind != "gateway" || pause.Identity.TargetInstanceID != binding || checkpointID == "" || pause.CheckpointID != checkpointID {
		return sessionStartupPlan{}, recovery.TakeoverCheckpointIdentity{}, "", fmt.Errorf("restore_failed: incoming transfer checkpoint identity mismatch")
	}
	expected := recovery.TakeoverCheckpointIdentity{TransferIdentity: pause.Identity, CheckpointID: checkpointID}
	plan, workDir, err := claimTakeoverStartup(ctx, sessionStartupOptions{ResumeID: sid, ExpectedTransfer: expected})
	return plan, expected, workDir, err
}
