package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/keakon/chord/internal/notify"
)

func newNotifyCmd() *cobra.Command {
	var eventID, kind, summary, path string
	cmd := &cobra.Command{
		Use:   "notify",
		Short: "Send a report from a Chord-owned Shell job",
		Args:  cobra.NoArgs,
		// Skip the root's startup work. A notification needs only the
		// endpoint and token its job inherited, and a script may send many.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := notify.SendFromEnv(cmd.Context(), notify.Request{
				EventID: eventID,
				Kind:    notify.Kind(kind),
				Summary: summary,
				Path:    path,
			}); err != nil {
				code := 1
				if notify.IsOutcomeUnknown(err) {
					code = notify.ExitOutcomeUnknown
				}
				return cliExitError{code: code, err: fmt.Errorf("send script notification: %w", err)}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&eventID, "event-id", "", "Stable identifier for this event")
	cmd.Flags().StringVar(&kind, "kind", "", "Event kind: notice, needs_attention, or blocked")
	cmd.Flags().StringVar(&summary, "summary", "", "Short notification summary")
	cmd.Flags().StringVar(&path, "path", "", "Optional file path as untrusted text")
	_ = cmd.MarkFlagRequired("event-id")
	_ = cmd.MarkFlagRequired("kind")
	_ = cmd.MarkFlagRequired("summary")
	return cmd
}
