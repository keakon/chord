package agent

// SubAgentDisplayChangedEvent invalidates the in-process sidebar snapshot.
// It carries no task facts and is safe to consume after a session switch.
type SubAgentDisplayChangedEvent struct{}

func (SubAgentDisplayChangedEvent) agentEvent() {}
