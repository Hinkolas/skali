package registrymigration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/filelock"
	"github.com/Hinkolas/skali/internal/installer"
	"github.com/Hinkolas/skali/internal/installer/host"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/registrytoken"
	"github.com/Hinkolas/skali/internal/version"
)

const (
	ns        = bundle.Namespace
	registry  = "skali-registry"
	claimName = registry + "-data"
	selector  = "app.kubernetes.io/name="
)

type migration struct {
	*kube.Client
	out             io.Writer
	runner          host.Runner
	store           *clusterstate.Store
	applier         bundle.Applier
	local           *installer.Record
	journal         clusterstate.RegistryMigration
	source, target  *bundle.Objects
	profile         bundle.Profile
	storageNodes    int
	claim           *clusterstate.RegistryClaim
	cleanupRevision string
}

// Run executes on the server that holds the installation record. The
// on-host lock serializes retries. The cluster CAS fences topology changes.
func Run(ctx context.Context, r host.Runner, out io.Writer, abort, retire bool) error {
	local, err := installer.LoadRecord(ctx, r)
	if err != nil {
		return err
	}
	if !local.Reconciled() || local.Node.Role != layout.RoleServer {
		return errors.New("run on the installation server of a reconciled cluster")
	}
	unlock, err := filelock.Try(installer.RegistryMigrationLock)
	if err != nil {
		return err
	}
	if unlock == nil {
		return errors.New("another registry migration command is running")
	}
	defer unlock()
	client, err := installer.KubeClient(ctx, r)
	if err != nil {
		return err
	}
	m := &migration{
		Client: client, out: out, runner: r, local: local,
		store:   &clusterstate.Store{Client: client.Clientset},
		applier: bundle.Applier{Client: client, WaitTimeout: 10 * time.Minute},
	}
	err = m.run(ctx, abort, retire)
	if err != nil {
		switch m.journal.Phase {
		case clusterstate.RegistryPreparing, clusterstate.RegistryCopying:
			return fmt.Errorf("%w\nMigration is pending and writes may be paused. Retry skali cluster migrate-registry --yes or add --abort to restore the filesystem registry", err)
		case clusterstate.RegistryCommitted:
			return fmt.Errorf("%w\nS3 is committed. Retry skali cluster migrate-registry --yes to finish the rollout", err)
		case clusterstate.RegistryAborting:
			return fmt.Errorf("%w\nRetry skali cluster migrate-registry --abort --yes to finish restoring the filesystem registry", err)
		}
	}
	return err
}

func (m *migration) run(ctx context.Context, abort, retire bool) error {
	state, err := m.store.Load(ctx)
	if err != nil {
		return err
	}
	if state.CurrentOperation != "" {
		return errors.New("a cluster operation is active, resume the software update instead of starting a separate registry migration")
	}
	m.journal = state.RegistryMigration
	if err := state.CheckRegistryIdle(); err != nil && m.journal.OperationID != "" {
		return err
	}
	record, err := installer.InClusterRecord(ctx, m.Client)
	if err != nil {
		return err
	}
	if record == nil || record.Node.Name != m.local.Node.Name || record.InstallationID != m.local.InstallationID {
		return errors.New("run on the server holding the published installation record")
	}
	if retire {
		if record.RegistryMigrationID != m.journal.ID || record.RegistryBackend != layout.RegistryS3 {
			return errors.New("published installation no longer matches the migrated registry")
		}
		return m.retire(ctx, state, true)
	}
	if m.journal.Phase == clusterstate.RegistryComplete || m.journal.Phase == clusterstate.RegistryRetired {
		if abort {
			return errors.New("migration already committed, refusing rollback")
		}
		if record.RegistryBackend != layout.RegistryS3 || record.RegistryMigrationID != m.journal.ID || state.Platform.RegistryBackend != layout.RegistryS3 {
			return errors.New("committed registry differs from the published installation record")
		}
		if m.local.RegistryMigrationID != m.journal.ID || m.local.RegistryBackend != layout.RegistryS3 {
			if err := m.saveLocal(ctx); err != nil {
				return err
			}
		}
		fmt.Fprintln(m.out, "Registry already migrated to S3")
		return nil
	}
	m.profile, _, err = installer.LiveProfile(ctx, m.Client, m.runner, record)
	if err != nil {
		return err
	}
	if m.journal.Phase == clusterstate.RegistryCommitted {
		if abort {
			return errors.New("migration already committed, resume the S3 rollout")
		}
		if err := m.renderTarget(ctx, record); err != nil {
			return err
		}
		return m.finish(ctx)
	}
	if record.RegistryBackend == layout.RegistryS3 || m.local.RegistryBackend == layout.RegistryS3 {
		return errors.New("registry already uses S3")
	}
	rev, err := state.Converged()
	if err != nil {
		return err
	}
	node, ok := rev.Nodes[rev.Platform.RegistryNode]
	if !ok || node.Name != record.RegistryNode || rev.Platform.RegistryBackend == layout.RegistryS3 {
		return errors.New("registry source pin does not match the installation")
	}
	uid, pv, err := m.sourceBinding(ctx)
	if err != nil {
		return err
	}
	m.source, err = bundle.Render(m.profile)
	if err != nil {
		return err
	}
	if m.journal.Phase == "" || m.journal.Phase == clusterstate.RegistryAborted {
		if abort {
			return errors.New("no registry migration to abort")
		}
		if err := m.checkDestination(ctx); err != nil {
			return err
		}
		if _, err := m.sourcePod(ctx, false); err != nil {
			return err
		}
		if err := bundle.ValidateBootstrapImage(m.profile.SkalidImage, record.Endpoints.Registry); err != nil {
			return err
		}
		state, err = m.store.Update(ctx, func(s *clusterstate.State) error {
			if s.ConvergedRevision != rev.ID {
				return errors.New("cluster changed before migration")
			}
			if err := s.BeginRegistryMigration(record.Node.Name, uid, time.Now()); err != nil {
				return err
			}
			j := &s.RegistryMigration
			j.InstallationID, j.VolumeName, j.VolumeUID = record.InstallationID, pv.Name, string(pv.UID)
			return nil
		})
		if err != nil {
			return err
		}
		m.journal = state.RegistryMigration
	}
	if m.journal.ClaimUID != uid || m.journal.Owner != record.Node.Name || m.journal.SourceNode != node.ID {
		return errors.New("registry migration source identity changed")
	}
	if abort || m.journal.Phase == clusterstate.RegistryAborting {
		if m.journal.Phase != clusterstate.RegistryAborting {
			if err := m.advance(ctx, clusterstate.RegistryAborting); err != nil {
				return err
			}
		}
		if err := m.serve(ctx, m.source); err != nil {
			return err
		}
		if err := m.cleanup(ctx); err != nil {
			return err
		}
		if err := m.controller(ctx, m.source, false); err != nil {
			return err
		}
		return m.advance(ctx, clusterstate.RegistryAborted)
	}
	if err := m.renderTarget(ctx, record); err != nil {
		return err
	}
	if err := m.copyAndCommit(ctx); err != nil {
		return err
	}
	return m.finish(ctx)
}

func (m *migration) copyAndCommit(ctx context.Context) error {
	if err := m.transfer(ctx); err != nil {
		return err
	}
	uid, err := m.sourceClaim(ctx)
	if err != nil {
		return err
	}
	if uid != m.journal.ClaimUID {
		return errors.New("source claim was replaced during verification")
	}
	return m.advance(ctx, clusterstate.RegistryCommitted)
}

func (m *migration) renderTarget(ctx context.Context, r *installer.Record) error {
	r.RegistryNode = ""
	r.RegistryBackend = layout.RegistryS3
	r.RegistryMigrationID = m.journal.ID
	p, live, err := installer.LiveProfile(ctx, m.Client, m.runner, r)
	if err != nil {
		return err
	}
	if m.claim != nil {
		// The installed skalid may predate the reserved bucket controller.
		p.SkalidImage, p.SkalidImageID = version.PublishedSkalidImage(version.Version), ""
	}
	m.storageNodes = live.Topology().Capable[layout.CapabilityObjectStorage]
	m.profile = p
	m.target, err = bundle.Render(p)
	return err
}

func (m *migration) advance(ctx context.Context, phase string) error {
	state, err := m.store.Update(ctx, func(s *clusterstate.State) error {
		if phase == clusterstate.RegistryCommitted {
			s.RegistryMigration.SampleDigest = m.journal.SampleDigest
		}
		if m.claim != nil {
			return s.AdvanceRegistryRelease(*m.claim, m.journal.ID, phase, time.Now())
		}
		return s.AdvanceRegistryMigration(m.journal.ID, phase, time.Now())
	})
	if err == nil {
		m.journal = state.RegistryMigration
		fmt.Fprintln(m.out, "Registry migration", phase)
		if phase == clusterstate.RegistryComplete && !m.journal.RetireAfter.IsZero() {
			fmt.Fprintln(m.out, "Automatic deletion of the original registry volume scheduled for", m.journal.RetireAfter.Format(time.RFC3339))
		}
	}
	return err
}

func (m *migration) transfer(ctx context.Context) error {
	if m.journal.Phase != clusterstate.RegistryPreparing && m.journal.Phase != clusterstate.RegistryCopying {
		return errors.New("unknown migration phase")
	}
	if err := m.report(ctx, "Checking registry capacity and replication."); err != nil {
		return err
	}
	fmt.Fprintln(m.out, "Checking registry storage and replication")
	// A release already started the target controller in its prepare step.
	if m.claim == nil {
		if err := m.controller(ctx, m.target, false); err != nil {
			return err
		}
	}
	if err := m.applier.WaitRegistryStorage(ctx); err != nil {
		return err
	}
	dst, closeDestination, err := m.destination(ctx)
	if err != nil {
		return err
	}
	defer closeDestination()
	if err := m.checkStore(ctx); err != nil {
		return err
	}
	if m.journal.Phase == clusterstate.RegistryPreparing {
		keys, err := dst.list(ctx)
		if err != nil {
			return err
		}
		if len(keys) != 0 {
			return errors.New("migration destination is not empty")
		}
		if err := m.checkSourceSpace(ctx); err != nil {
			return err
		}
		if err := (inventory{}).verify(ctx, web, "https://"+m.profile.Production.RegistryDomain, nil, true); err != nil {
			return fmt.Errorf("public registry preflight: %w", err)
		}
		if err := m.advance(ctx, clusterstate.RegistryCopying); err != nil {
			return err
		}
	}
	// No unverified data is ever writable. Even if interrupted during the
	// switch, restart with the original read-only mount and recheck all bytes.
	if err := m.report(ctx, "Pausing registry writes and copying images to S3."); err != nil {
		return err
	}
	fmt.Fprintln(m.out, "Pausing registry writes. Retry unfinished uploads after migration.")
	start := time.Now()
	if err := m.readOnly(ctx, m.source, layout.RegistryFilesystem, false); err != nil {
		return err
	}
	if err := m.checkStore(ctx); err != nil {
		return err
	}
	inv, err := m.copySource(ctx, dst)
	if err != nil {
		return err
	}
	for _, p := range inv.pulls {
		if p.kind == "manifests" {
			m.journal.SampleDigest = p.digest
			break
		}
	}
	fmt.Fprintf(m.out, "Verified %d files (%d bytes) in %s\n", len(inv.hashes), inv.bytes, dst.prefix)
	if err := m.checkStore(ctx); err != nil {
		return err
	}
	if err := m.report(ctx, "Checking images and layers through an isolated S3 registry. Writes remain paused."); err != nil {
		return err
	}
	if err := m.previewPolicy(ctx); err != nil {
		return err
	}
	if err := m.readOnly(ctx, m.target, layout.RegistryS3, true); err != nil {
		return err
	}
	const previewHost = bundle.RegistryPreview + ":5000"
	preview := *web
	preview.Transport = forwardTransport(ctx, previewHost, func(ctx context.Context) (string, func(), error) {
		return m.ForwardPodPort(ctx, ns, selector+bundle.RegistryPreview, 5000)
	})
	defer preview.CloseIdleConnections()
	signer, err := registrytoken.LoadSigner([]byte(m.profile.Production.TokenKeyPEM))
	if err != nil {
		return err
	}
	token := pullToken(signer)
	if err := inv.verify(ctx, &preview, "http://"+previewHost, token, false); err != nil {
		return err
	}
	if err := m.report(ctx, "Checking node and public registry pulls. Writes remain paused."); err != nil {
		return err
	}
	fmt.Fprintln(m.out, "Verified isolated registry. Checking read-only NodePort and HTTPS pulls.")
	if err := m.readOnly(ctx, m.target, layout.RegistryS3, false); err != nil {
		return err
	}
	defer m.ForgetServiceAddress(ns, "skalid", 7070)
	if err := inv.verify(ctx, web, fmt.Sprintf("http://127.0.0.1:%d", bundle.RegistryNodePort), m.nodeToken(ctx), true); err != nil {
		return err
	}
	if err := inv.verify(ctx, web, "https://"+m.profile.Production.RegistryDomain, token, true); err != nil {
		return err
	}
	if err := m.checkStore(ctx); err != nil {
		return err
	}
	fmt.Fprintln(m.out, "Read-only checks finished after", time.Since(start).Round(time.Second))
	return nil
}

func (m *migration) saveLocal(ctx context.Context) error {
	local, err := installer.LoadRecord(ctx, m.runner)
	if err != nil {
		return err
	}
	if local.InstallationID != m.local.InstallationID {
		return errors.New("local installation changed during migration")
	}
	m.local = local
	m.local.RegistryNode = ""
	m.local.RegistryBackend = layout.RegistryS3
	m.local.RegistryMigrationID = m.journal.ID
	return installer.SaveRecord(ctx, m.runner, m.local)
}

func (m *migration) finish(ctx context.Context) error {
	if err := m.applier.WaitRegistryStorage(ctx); err != nil {
		return err
	}
	if err := m.report(ctx, "Publishing the verified S3 registry and restoring writes."); err != nil {
		return err
	}
	if err := m.applier.ApplyObjects(ctx, m.target.Record); err != nil {
		return err
	}
	if m.claim == nil {
		if err := m.saveLocal(ctx); err != nil {
			return err
		}
	}
	if err := m.serve(ctx, m.target); err != nil {
		return err
	}
	if err := m.report(ctx, "Testing a push, pull and deletion on the writable S3 registry."); err != nil {
		return err
	}
	if err := m.verifyWritable(ctx); err != nil {
		return fmt.Errorf("verify writable S3 registry: %w", err)
	}
	if m.claim != nil {
		// The normal rollout stamps the complete bundle. The release cleanup
		// task removes the preview only after cluster verification.
		return m.advance(ctx, clusterstate.RegistryComplete)
	}
	if err := m.cleanup(ctx); err != nil {
		return err
	}
	if err := bundle.StampHash(ctx, m.Client, m.profile); err != nil {
		return err
	}
	return m.advance(ctx, clusterstate.RegistryComplete)
}

func (m *migration) controller(ctx context.Context, objects *bundle.Objects, updateRole bool) error {
	for _, o := range objects.Skalid {
		if updateRole && o.GetKind() == "ClusterRole" && o.GetName() == "skalid" {
			if err := m.applier.ApplyObjects(ctx, []unstructured.Unstructured{o}); err != nil {
				return err
			}
		}
		if o.GetKind() == "Deployment" && o.GetName() == "skalid" {
			if err := m.applier.ApplyObjects(ctx, []unstructured.Unstructured{o}); err != nil {
				return err
			}
			return m.applier.WaitDeploymentReady(ctx, ns, "skalid")
		}
	}
	return errors.New("missing skalid deployment")
}

func (m *migration) serve(ctx context.Context, objects *bundle.Objects) error {
	for _, o := range objects.Registry {
		switch o.GetKind() {
		case "ConfigMap", "Deployment", "PodDisruptionBudget":
			if err := m.applier.ApplyObjects(ctx, []unstructured.Unstructured{o}); err != nil {
				return err
			}
		}
	}
	return m.applier.WaitDeploymentReady(ctx, ns, registry)
}

func (m *migration) readOnly(ctx context.Context, objects *bundle.Objects, backend string, preview bool) error {
	items, err := bundle.ReadOnlyRegistry(objects, backend, preview)
	if err != nil {
		return err
	}
	if err := m.applier.ApplyObjects(ctx, items); err != nil {
		return err
	}
	if err := m.applier.WaitDeploymentReady(ctx, ns, items[1].GetName()); err != nil {
		return err
	}
	return m.waitPods(ctx, items[1].GetName())
}
