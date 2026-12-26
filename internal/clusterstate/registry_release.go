package clusterstate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/version"
)

const (
	migrationApprovalKey     = "migration-approval"
	RegistryReleaseMigration = "registry-filesystem-to-s3"
	RegistryReleaseVersion   = "v0.1.5-alpha.0"
)

// RegistryApprovalToken binds the operator's acknowledgement to the migration
// and exact release. A retry of an older request must name its operation too.
func RegistryApprovalToken(target, operationID string) string {
	token := RegistryReleaseMigration + "@" + target
	if operationID != "" {
		token += "/" + operationID
	}
	return token
}

// NeedsRegistryMigration applies to an initialized platform. An absent
// backend in a legacy record is filesystem storage.
func NeedsRegistryMigration(backend, target string) bool {
	return backend != layout.RegistryS3 && !version.Older(target, RegistryReleaseVersion)
}

// RegistryApprovalRequired is also checked by the target coordinator when
// the request came from an older daemon. Never strand an in-flight copy.
func (s *State) RegistryApprovalRequired(op Operation) bool {
	from := s.Revisions[op.FromRevision].Platform
	target := s.Revisions[op.TargetRevision].Platform.Version
	return from.Enabled && NeedsRegistryMigration(from.RegistryBackend, target) &&
		s.MigrationApproval != RegistryApprovalToken(target, op.ID) &&
		!(s.RegistryMigration.OperationID == op.ID && s.RegistryMigration.ID != "")
}

func checkApproval(required bool, approval, target, operationID string) error {
	if required && approval != RegistryApprovalToken(target, operationID) {
		return fmt.Errorf("moving registry images to internal S3 pauses registry writes. Review the migration and explicitly approve the update to %s", target)
	}
	if !required && approval != "" {
		return errors.New("migration approval no longer matches this update, refresh the update status")
	}
	return nil
}

// Reject unsupported layouts before freezing an update. Once the release
// owns the cluster, an operator cannot apply a topology change to repair it.
func checkRegistryRelease(from Revision, target string) error {
	if !NeedsRegistryMigration(from.Platform.RegistryBackend, target) {
		return nil
	}
	if from.Platform.RegistryNode == "" {
		return errors.New("registry migration requires a pinned registry volume before updating")
	}
	if err := validateRevision(from.Nodes, PlatformState{Enabled: true, RegistryBackend: layout.RegistryS3}); err != nil {
		return fmt.Errorf("prepare registry storage before updating: %w", err)
	}
	return nil
}

// RegistryClaim identifies one claimed release task, independently of the
// coordinator host. An old leader must not commit after a new claim.
type RegistryClaim struct {
	OperationID, Attempt, Action string
}

func (c RegistryClaim) Check(s *State) error {
	w := s.ReleaseWork
	op := s.Operations[c.OperationID]
	phase := OperationPlatform
	if c.Action == MigrationCleanup {
		phase = OperationVerifying
	}
	if c.OperationID == "" || s.CurrentOperation != c.OperationID || op.Phase != phase ||
		s.Decommissioning || s.ReconciliationPaused || !IsReleaseOperation(s, op) ||
		!w.Pending(c.OperationID) || c.Attempt == "" || w.Attempt != c.Attempt ||
		w.Tasks[w.Next].ID != RegistryReleaseMigration || w.Tasks[w.Next].Action != c.Action ||
		s.TargetRevision != op.TargetRevision || s.ConvergedRevision != op.FromRevision {
		return context.Canceled
	}
	return nil
}

func (s *State) BeginRegistryRelease(c RegistryClaim, owner, installationID, uid string, now time.Time) error {
	if err := c.Check(s); err != nil {
		return err
	}
	if s.RegistryApprovalRequired(s.Operations[c.OperationID]) {
		return errors.New("registry migration has not been approved")
	}
	if installationID == "" || c.Action != MigrationPrepare || s.CheckRegistryIdle() != nil {
		return ErrOperationActive
	}
	from, err := s.Converged()
	if err != nil {
		return err
	}
	target, err := s.Target()
	if err != nil {
		return err
	}
	if !target.Platform.Enabled || target.Platform.RegistryNode != from.Platform.RegistryNode ||
		target.Platform.RegistryBackend == layout.RegistryS3 {
		return errors.New("release does not match the pinned registry")
	}
	if err := s.beginRegistryMigration(from, owner, uid, now); err != nil {
		return err
	}
	s.RegistryMigration.OperationID = c.OperationID
	s.RegistryMigration.InstallationID = installationID
	return nil
}

func (s *State) AdvanceRegistryRelease(c RegistryClaim, id, phase string, now time.Time) error {
	if err := c.Check(s); err != nil {
		return err
	}
	m := &s.RegistryMigration
	if id == "" || m.ID != id || m.OperationID != c.OperationID {
		return errors.New("registry migration ownership changed")
	}
	switch {
	case c.Action == MigrationRun && m.Phase == RegistryPreparing && phase == RegistryCopying,
		c.Action == MigrationVerify && m.Phase == RegistryCommitted && phase == RegistryComplete:
	case c.Action == MigrationRun && m.Phase == RegistryCopying && phase == RegistryCommitted:
		if err := s.commitRegistryRelease(now); err != nil {
			return err
		}
	default:
		return fmt.Errorf("cannot change registry migration from %s to %s during %s", m.Phase, phase, c.Action)
	}
	m.Phase = phase
	return nil
}

// Commit the storage change without claiming the new release has converged.
// Preserve immutable revisions and any staged edits based on the old target.
func (s *State) commitRegistryRelease(now time.Time) error {
	replacements := map[string]Revision{}
	for _, id := range []string{s.ConvergedRevision, s.TargetRevision, s.CandidateRevision} {
		if _, ok := replacements[id]; ok {
			continue
		}
		r, ok := s.Revisions[id]
		if !ok || r.Platform.RegistryNode != s.RegistryMigration.SourceNode || r.Platform.RegistryNode == "" || r.Platform.RegistryBackend == layout.RegistryS3 {
			return errors.New("registry source changed during update")
		}
		r.Platform.RegistryBackend, r.Platform.RegistryNode = layout.RegistryS3, ""
		if err := validateRevision(r.Nodes, r.Platform); err != nil {
			return err
		}
		r.ID, r.Parent = uuid.NewString(), id
		r.Sequence, r.CreatedAt = s.Sequence+int64(len(replacements))+1, now.UTC().Truncate(time.Second)
		replacements[id] = r
	}
	for _, r := range replacements {
		s.Revisions[r.ID] = r
		s.Sequence++
	}
	s.Platform = replacements[s.ConvergedRevision].Platform
	s.ConvergedRevision = replacements[s.ConvergedRevision].ID
	s.TargetRevision = replacements[s.TargetRevision].ID
	s.CandidateRevision = replacements[s.CandidateRevision].ID
	op := s.Operations[s.CurrentOperation]
	op.FromRevision, op.TargetRevision = s.ConvergedRevision, s.TargetRevision
	s.Operations[op.ID] = op
	return nil
}
