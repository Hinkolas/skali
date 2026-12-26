package registrymigration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/installer"
	"github.com/Hinkolas/skali/internal/installer/host"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/version"
)

// StartApprovalAPI lets a legacy submission request approval from the
// target daemon. Use the existing filesystem profile. Do not publish a
// new record, enable bucket provisioning or apply any registry resources.
func StartApprovalAPI(ctx context.Context, store *clusterstate.Store, r host.Runner, id string) error {
	client, err := installer.KubeClient(ctx, r)
	if err != nil {
		return err
	}
	m := migration{Client: client, runner: r, store: store, applier: bundle.Applier{Client: client, WaitTimeout: 10 * time.Minute}}
	objects, err := m.approvalBundle(ctx, id)
	if err != nil {
		return err
	}
	return m.controller(ctx, objects, true)
}

func (m *migration) approvalBundle(ctx context.Context, id string) (*bundle.Objects, error) {
	record, err := installer.InClusterRecord(ctx, m.Client)
	if err != nil {
		return nil, err
	}
	if !record.Reconciled() || record.RegistryBackend == layout.RegistryS3 || record.RegistryMigrationID != "" || record.RegistryNode == "" {
		return nil, errors.New("expected a pinned filesystem registry")
	}
	m.profile, _, err = installer.LiveProfile(ctx, m.Client, m.runner, record)
	if err != nil {
		return nil, err
	}
	if err := m.checkReleaseImage(version.Version); err != nil {
		return nil, err
	}
	m.profile.SkalidImage, m.profile.SkalidImageID = version.PublishedSkalidImage(version.Version), ""
	objects, err := bundle.Render(m.profile)
	if err != nil {
		return nil, err
	}
	s, err := m.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	op := s.Operations[id]
	target := s.Revisions[op.TargetRevision]
	if s.CurrentOperation != id || op.Phase != clusterstate.OperationPlatform || s.TargetRevision != target.ID ||
		s.ReconciliationPaused || s.Decommissioning || !s.RegistryApprovalRequired(op) ||
		target.Platform.Version != version.Version {
		return nil, context.Canceled
	}
	if s.Cluster != record.Cluster || target.Nodes[target.Platform.RegistryNode].Name != record.RegistryNode {
		return nil, errors.New("registry source pin does not match the published installation")
	}
	return objects, nil
}

// RunRelease uses the published installation identity. Any elected server
// can stream the pinned PVC through the Kubernetes API after a handoff.
func RunRelease(ctx context.Context, store *clusterstate.Store, r host.Runner, claim clusterstate.RegistryClaim) error {
	client, err := installer.KubeClient(ctx, r)
	if err != nil {
		return err
	}
	m := &migration{Client: client, runner: r, store: store, out: io.Discard, claim: &claim,
		applier: bundle.Applier{Client: client, WaitTimeout: 10 * time.Minute}}
	if err := m.release(ctx); err != nil {
		switch m.journal.Phase {
		case clusterstate.RegistryCopying:
			return fmt.Errorf("%w. Registry writes may be paused. Retry the software update to resume the verified copy", err)
		case clusterstate.RegistryCommitted:
			return fmt.Errorf("%w. Registry storage has switched to S3. Retry the software update to finish the rollout", err)
		}
		return err
	}
	return nil
}

func (m *migration) release(ctx context.Context) error {
	s, err := m.store.Load(ctx)
	if err != nil {
		return err
	}
	c := *m.claim
	if err := c.Check(s); err != nil {
		return err
	}
	m.journal = s.RegistryMigration
	record, err := installer.InClusterRecord(ctx, m.Client)
	if err != nil {
		return err
	}
	if !record.Reconciled() || record.Cluster != s.Cluster || record.Node.Name == "" {
		return errors.New("missing or mismatched published installation record")
	}
	target, err := s.Target()
	if err != nil {
		return err
	}
	if !version.IsRelease(target.Platform.Version) || version.Version != target.Platform.Version {
		return errors.New("registry migration requires the target coordinator")
	}
	// The leader need not be the installation server or the registry host.
	// Keep the source pin separate from the record renderTarget modifies.
	source := *record
	m.local = &source
	uid, pv, err := m.sourceBinding(ctx)
	if err != nil {
		return err
	}
	initial := m.journal.Phase == "" || m.journal.Phase == clusterstate.RegistryAborted
	if !initial && (m.journal.OperationID != c.OperationID || m.journal.InstallationID != record.InstallationID || m.journal.ClaimUID != uid || m.journal.Owner != record.Node.Name) {
		return errors.New("registry migration source identity changed")
	}
	if m.journal.Phase == clusterstate.RegistryComplete {
		if target.Platform.RegistryBackend != layout.RegistryS3 || record.RegistryBackend != layout.RegistryS3 || record.RegistryMigrationID != m.journal.ID {
			return errors.New("committed registry differs from the published installation record")
		}
		switch c.Action {
		case clusterstate.MigrationVerify:
			return nil // Already published before the last coordinator stopped.
		case clusterstate.MigrationCleanup:
			if err := m.report(ctx, "Removing temporary registry resources. The original volume stays bound during verification."); err != nil {
				return err
			}
			return m.cleanup(ctx)
		}
	}
	if m.journal.Phase == clusterstate.RegistryCommitted {
		published := record.RegistryBackend == layout.RegistryS3 && record.RegistryMigrationID == m.journal.ID
		original := record.RegistryBackend != layout.RegistryS3 && record.RegistryMigrationID == "" &&
			target.Nodes[m.journal.SourceNode].Name == record.RegistryNode
		if target.Platform.RegistryBackend != layout.RegistryS3 || (!published && !original) {
			return errors.New("registry migration target changed after commit")
		}
		switch c.Action {
		case clusterstate.MigrationRun:
			return nil // Commit succeeded but the task checkpoint did not.
		case clusterstate.MigrationVerify:
			if err := m.renderTarget(ctx, record); err != nil {
				return err
			}
			return m.finish(ctx)
		}
	}
	if target.Platform.RegistryBackend == layout.RegistryS3 || record.RegistryBackend == layout.RegistryS3 || record.RegistryMigrationID != "" {
		return errors.New("refusing to overwrite an existing S3 registry")
	}
	rev, err := s.Converged()
	if err != nil {
		return err
	}
	node, ok := rev.Nodes[rev.Platform.RegistryNode]
	if !ok || node.Name != record.RegistryNode || target.Platform.RegistryNode != node.ID || !initial && m.journal.SourceNode != node.ID {
		return errors.New("registry source pin does not match the installation")
	}
	m.profile, _, err = installer.LiveProfile(ctx, m.Client, m.runner, record)
	if err != nil {
		return err
	}
	if err := m.checkReleaseImage(target.Platform.Version); err != nil {
		return err
	}
	if initial {
		if c.Action != clusterstate.MigrationPreflight && c.Action != clusterstate.MigrationPrepare {
			return errors.New("missing release registry journal")
		}
		if err := m.checkDestination(ctx); err != nil {
			return err
		}
		if _, err := m.sourcePod(ctx, false); err != nil {
			return err
		}
		if c.Action == clusterstate.MigrationPreflight {
			// Validate the full target, including storage capabilities, before
			// recording a migration or changing the running deployment.
			return m.renderTarget(ctx, record)
		}
		s, err = m.store.Update(ctx, func(state *clusterstate.State) error {
			if err := state.BeginRegistryRelease(c, record.Node.Name, record.InstallationID, uid, time.Now()); err != nil {
				return err
			}
			j := &state.RegistryMigration
			j.InstallationID, j.VolumeName, j.VolumeUID = record.InstallationID, pv.Name, string(pv.UID)
			return nil
		})
		if err != nil {
			return err
		}
		m.journal = s.RegistryMigration
	}
	m.source, err = bundle.Render(m.profile)
	if err != nil {
		return err
	}
	if err := m.renderTarget(ctx, record); err != nil {
		return err
	}
	switch c.Action {
	case clusterstate.MigrationPrepare:
		if m.journal.Phase != clusterstate.RegistryPreparing {
			return errors.New("registry preparation is out of order")
		}
		if err := m.report(ctx, "Starting the updated platform and preparing the registry bucket."); err != nil {
			return err
		}
		if err := m.controller(ctx, m.target, true); err != nil {
			return err
		}
		return m.applier.WaitRegistryStorage(ctx)
	case clusterstate.MigrationRun:
		return m.copyAndCommit(ctx)
	default:
		return errors.New("registry migration has not committed")
	}
}

func (m *migration) checkReleaseImage(target string) error {
	if live, ok := version.PublishedSkalidVersion(m.profile.SkalidImage); ok && version.Older(target, live) {
		return fmt.Errorf("registry migration cannot downgrade skalid from %s to %s", live, target)
	}
	return bundle.ValidateBootstrapImage(version.PublishedSkalidImage(target), m.profile.Production.RegistryDomain)
}

// Recheck the attempt before changes to the serving registry. Never put
// the raw copy log, bucket keys or credentials into the update document.
func (m *migration) report(ctx context.Context, message string) error {
	if m.claim == nil {
		return nil
	}
	check := func(s *clusterstate.State) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := m.claim.Check(s); err != nil {
			return err
		}
		if s.RegistryMigration.ID != m.journal.ID || s.RegistryMigration.Phase != m.journal.Phase {
			return context.Canceled
		}
		return nil
	}
	_, err := m.store.Update(ctx, func(s *clusterstate.State) error {
		if err := check(s); err != nil {
			return err
		}
		op := s.Operations[s.CurrentOperation]
		op.Activity, op.UpdatedAt = message, time.Now().UTC().Truncate(time.Second)
		s.Operations[op.ID] = op
		return nil
	})
	if !apierrors.IsConflict(err) {
		return err
	}
	// Only the display message may be dropped. A competing writer could
	// have invalidated this attempt on the last conflict. Recheck both
	// fences before continuing. Journal transitions still require a write.
	current, err := m.store.Load(ctx)
	if err != nil {
		return err
	}
	return check(current)
}
