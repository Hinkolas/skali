package clusterstate

import "time"

// Older controllers rewrite both state.json and updates.json on heartbeats.
// Keep the frozen plan and its cursor in a separate entry in the same CAS.
const ReleaseWorkKey = "release-work.json"

type ReleaseWork struct {
	Attempt     string          `json:"attempt,omitempty"`
	OperationID string          `json:"operationID"`
	Tasks       []MigrationTask `json:"tasks"`
	Next        int             `json:"next"`
	// IDs are permanent. A same-version repair must not repeat a migration.
	Applied map[string]string `json:"applied,omitempty"`
}

type MigrationTask struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Action string `json:"action"`
}

const (
	MigrationPreflight = "preflight"
	MigrationPrepare   = "prepare"
	MigrationRun       = "run"
	MigrationVerify    = "verify"
	MigrationCleanup   = "cleanup"
)

func (w ReleaseWork) Pending(id string) bool {
	return w.OperationID == id && w.Next < len(w.Tasks)
}

// StartPlatform marks the interval previously reported as activating topology,
// including on retries after an older coordinator performed the node upgrade.
func StartPlatform(s *State, id string, now time.Time) error {
	op, ok := s.Operations[id]
	if !ok || id != s.CurrentOperation || !op.TopologyActivated || !IsReleaseOperation(s, op) ||
		!allActionComplete(op, NodeActionUpgrade) || op.Phase == OperationFailed || op.Phase == OperationVerifying || op.Phase == OperationComplete {
		return ErrOperationActive
	}
	op.Phase = OperationPlatform
	op.UpdatedAt = now.UTC().Truncate(time.Second)
	s.Operations[id] = op
	return nil
}
