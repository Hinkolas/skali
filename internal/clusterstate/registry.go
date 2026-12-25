package clusterstate

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Hinkolas/skali/internal/layout"
)

const (
	RegistryMigrationKey = "registry-migration.json"
	RegistryPreparing    = "preparing"
	RegistryCopying      = "copying"
	RegistryAborting     = "aborting"
	RegistryAborted      = "aborted"
	RegistryCommitted    = "committed"
	RegistryComplete     = "complete"
	RegistryRetired      = "retired"
)

// RegistryMigration is kept alongside state.json so a heartbeat from an
// older coordinator cannot silently discard the migration lock.
type RegistryMigration struct {
	OperationID    string `json:",omitempty"`
	InstallationID string `json:",omitempty"`
	ID             string
	Phase          string
	Owner          string
	SourceNode     string
	ClaimUID       string
}

func (s *State) CheckRegistryIdle() error {
	switch s.RegistryMigration.Phase {
	case "", RegistryAborted, RegistryComplete, RegistryRetired:
		return nil
	}
	if s.RegistryMigration.OperationID != "" {
		return fmt.Errorf("registry migration is %s during a software update, retry the cluster update to continue", s.RegistryMigration.Phase)
	}
	return fmt.Errorf("registry migration is %s on %s, resume with skali cluster migrate-registry --yes", s.RegistryMigration.Phase, s.RegistryMigration.Owner)
}

func (s *State) BeginRegistryMigration(owner, uid string, now time.Time) error {
	if err := Updatable(s, now); err != nil {
		return err
	}
	rev, _ := s.Converged()
	if s.Decommissioning || s.ReconciliationPaused || s.TargetRevision != "" {
		return ErrOperationActive
	}
	return s.beginRegistryMigration(rev, owner, uid, now)
}

func (s *State) beginRegistryMigration(rev Revision, owner, uid string, now time.Time) error {
	if uid == "" || owner == "" || rev.Platform.RegistryNode == "" || rev.Platform.RegistryBackend == layout.RegistryS3 {
		return errors.New("migration requires a pinned filesystem registry")
	}
	for _, node := range rev.Nodes {
		if node.Role != layout.RoleServer {
			continue
		}
		c := s.Updates.Coordinators[node.ID]
		if !c.RegistryMigration || now.Sub(c.LastSeen) > HeartbeatWindow || c.Version != s.Nodes[node.ID].AgentVersion {
			return fmt.Errorf("upgrade hostd on %s and wait for its migration-capable coordinator and agent to report", node.Name)
		}
	}
	if err := validateRevision(rev.Nodes, PlatformState{Enabled: true, RegistryBackend: layout.RegistryS3}); err != nil {
		return err
	}
	s.RegistryMigration = RegistryMigration{ID: uuid.NewString(), Phase: RegistryPreparing, Owner: owner, SourceNode: rev.Platform.RegistryNode, ClaimUID: uid}
	return nil
}

// Commit the new revision and the irreversible boundary in one CAS. A
// crash after this point can only finish the S3 rollout, never roll back.
func (s *State) AdvanceRegistryMigration(id, phase string, now time.Time) error {
	m := &s.RegistryMigration
	if s.CurrentOperation != "" || (m.OperationID != "" && phase != RegistryRetired) {
		return ErrOperationActive
	}
	if id == "" || m.ID != id {
		return errors.New("registry migration changed")
	}
	switch {
	case m.Phase == RegistryPreparing && phase == RegistryCopying,
		(m.Phase == RegistryPreparing || m.Phase == RegistryCopying) && phase == RegistryAborting,
		m.Phase == RegistryAborting && phase == RegistryAborted,
		m.Phase == RegistryCommitted && phase == RegistryComplete,
		m.Phase == RegistryComplete && phase == RegistryRetired:
	case m.Phase == RegistryCopying && phase == RegistryCommitted:
		if s.CurrentOperation != "" || s.CandidateRevision != s.ConvergedRevision {
			return ErrOperationActive
		}
		rev, err := s.editCandidate(now, func(_ map[string]RevisionNode, p *PlatformState) error {
			if p.RegistryNode != m.SourceNode {
				return errors.New("registry source changed")
			}
			p.RegistryNode = ""
			p.RegistryBackend = layout.RegistryS3
			return nil
		})
		if err != nil {
			return err
		}
		s.ConvergedRevision = rev.ID
		s.Platform = rev.Platform
	default:
		return fmt.Errorf("cannot change registry migration from %s to %s", m.Phase, phase)
	}
	m.Phase = phase
	return nil
}
