package bundle

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/platform"
	"github.com/Hinkolas/skali/internal/registrys3"
	"github.com/Hinkolas/skali/internal/version"
)

// Progress narrates converge stages: Start begins a stage, Done concludes
// the running one with optional detail, Skip concludes it as not needed
// with the reason, and Note publishes transient detail inside a running
// stage (what a long wait is actually doing). A stage that errors is never
// concluded; the caller settles it from the returned error. A nil Progress
// is silent.
type Progress interface {
	Start(title string)
	Done(detail string)
	Skip(detail string)
	Note(line string)
}

type silentProgress struct{}

func (silentProgress) Start(string) {}
func (silentProgress) Done(string)  {}
func (silentProgress) Skip(string)  {}
func (silentProgress) Note(string)  {}

// Converge applies the profile's bundle in dependency order with readiness
// waits: namespace, blessed operators (CNPG and cert-manager), the skali
// cluster issuer and strict-SNI edge
// policy, the bootstrap database sized to its tier, the managed registry,
// and skalid with the in-cluster installation record. It never applies the
// bootstrap-user stage (see EnsureAdminUser) and never waits on TLS
// issuance: the platform certificates converge asynchronously while the
// edge refuses handshakes for hosts without an issued certificate (strict
// SNI), so health proofs must go through skalid readiness, not chain
// validity. (Project deploys are the exception: the reconcile kernel gates
// application rollouts on their route certificates.) Converge does not
// stamp the bundle hash; the caller stamps via StampHash after its own
// end-to-end health proof.
func Converge(ctx context.Context, client *kube.Client, profile Profile, progress Progress) error {
	if progress == nil {
		progress = silentProgress{}
	}
	objects, err := Render(profile)
	if err != nil {
		return err
	}
	applier := &Applier{Client: client, WaitTimeout: 10 * time.Minute}
	production := profile.Production

	if production != nil {
		if err := applier.checkRegistryBackend(ctx, production.RegistryBackend, production.RegistryMigrationID); err != nil {
			return err
		}
	}
	progress.Start("Apply blessed operators")
	if err := applier.ApplyObjects(ctx, objects.Namespace); err != nil {
		return err
	}
	// Install ownership enforcement before updating skalid. The daemon separately
	// verifies every serving API endpoint before relaxing version checks.
	if err := applier.ApplyOwnershipProtection(ctx, objects.Ownership); err != nil {
		return err
	}

	// The PriorityClasses precede every pod that names one, the bootstrap
	// database included.
	if err := applier.ApplyObjects(ctx, objects.Priority); err != nil {
		return err
	}
	if err := applier.ApplyManifest(ctx, CNPGManifest()); err != nil {
		return err
	}
	if err := applier.ApplyManifest(ctx, CertManagerManifest()); err != nil {
		return err
	}
	if err := applier.WaitDeploymentReady(ctx, "cnpg-system", "cnpg-controller-manager"); err != nil {
		return err
	}
	// The Traefik overlay rides the operators stage: it is chart
	// configuration for the k3s edge, and the helm controller re-renders
	// asynchronously (rolling Traefik once when the overlay changes), so
	// there is nothing to wait on. The HelmChartConfig CRD ships with k3s.
	if err := applier.ApplyObjects(ctx, objects.EdgeTraefik); err != nil {
		return err
	}
	cnpgDetail := "CNPG " + CNPGVersion
	// The cainjector wait closes a known CRD-conversion race; the webhook
	// wait covers issuer validation.
	for _, name := range []string{"cert-manager", "cert-manager-webhook", "cert-manager-cainjector"} {
		if err := applier.WaitDeploymentReady(ctx, CertManagerNamespace, name); err != nil {
			return err
		}
	}
	operators := cnpgDetail + ", cert-manager " + CertManagerVersion + ", Traefik (k3s)"
	progress.Done(operators)

	progress.Start("Apply cluster issuer")
	if err := applier.ApplyObjectsRetry(ctx, objects.Issuer, 2*time.Minute); err != nil {
		return err
	}
	issuer := "private development CA"
	if production != nil {
		server := production.ACMEServer
		if server == "" {
			server = ACMEProductionServer
		}
		issuer = "acme " + server
	}
	progress.Done(issuer)

	// The retry rides out a fresh cluster where the traefik-crd chart
	// has not established the TLSOption CRD yet, mirroring the issuer
	// retry over cert-manager's CRDs.
	progress.Start("Apply edge TLS policy")
	if err := applier.ApplyObjectsRetry(ctx, objects.Edge, 2*time.Minute); err != nil {
		return err
	}
	progress.Done("strict SNI")

	progress.Start("Apply bootstrap database")
	if err := applier.ApplyObjectsRetry(ctx, objects.Database, 2*time.Minute); err != nil {
		return err
	}
	instances := 1
	tier := "single"
	if production != nil {
		instances = layout.TierInstances(production.DatabaseTier)
		tier = string(production.DatabaseTier)
	}
	if err := applier.WaitClusterReady(ctx, Namespace, "skali-db", instances); err != nil {
		return err
	}
	progress.Done(fmt.Sprintf("tier %s, %d instance(s)", tier, instances))

	// The registry and skalid stages now carry Traefik CRs (and, under
	// production, Certificates), so both ride the same CRD-establishment
	// retry as the edge stage: on a fresh cluster the traefik-crd chart may
	// not have registered IngressRoute yet, locally included.
	s3 := production != nil
	prerequisites, serving := registryStages(objects.Registry, s3)
	if s3 {
		progress.Start("Apply registry prerequisites")
	} else {
		progress.Start("Apply managed registry")
	}
	if err := applier.ApplyObjectsRetry(ctx, prerequisites, 2*time.Minute); err != nil {
		return err
	}
	if !s3 {
		if err := applier.WaitDeploymentReady(ctx, Namespace, "skali-registry"); err != nil {
			return err
		}
	}
	progress.Done(profile.RegistryHost)

	progress.Start("Apply skalid")
	if err := applier.ApplyObjectsRetry(ctx, objects.Skalid, 2*time.Minute); err != nil {
		return err
	}
	// The record lands before the skalid wait so a first-boot import
	// always finds it.
	if err := applier.ApplyObjects(ctx, objects.Record); err != nil {
		return err
	}
	if err := applier.WaitDeploymentReady(ctx, Namespace, "skalid"); err != nil {
		return err
	}
	progress.Done(profile.SkalidImage)
	if s3 {
		progress.Start("Wait for registry bucket and credentials")
		// An upgrade may still be serving the previous gateway with a
		// working Secret. Older or custom daemons may not stamp the Secret.
		if release, ok := version.PublishedSkalidVersion(profile.SkalidImage); ok && release == version.Version {
			if err := applier.waitRegistryRollout(ctx, release); err != nil {
				return err
			}
		}
		if err := applier.WaitRegistryStorage(ctx); err != nil {
			return err
		}
		progress.Done("internal S3")
		progress.Start("Apply managed registry")
		if err := applier.ApplyObjects(ctx, serving); err != nil {
			return err
		}
		if err := applier.WaitDeploymentReady(ctx, Namespace, "skali-registry"); err != nil {
			return err
		}
		progress.Done(profile.RegistryHost)
	}
	return nil
}

// EnsureAdminUser applies the bootstrap-user stage: an idempotent job that
// creates the first operator account unless it exists. It runs outside the
// converge because production never persists the admin credentials; they
// are collected right before this call.
func EnsureAdminUser(ctx context.Context, client *kube.Client, profile Profile, progress Progress) error {
	if progress == nil {
		progress = silentProgress{}
	}
	if profile.AdminEmail == "" || profile.AdminPassword == "" {
		return errors.New("bundle: admin email and password are required to create the admin account")
	}
	objects, err := Render(profile)
	if err != nil {
		return err
	}
	applier := &Applier{Client: client}
	progress.Start("Create admin account")
	if err := applier.ApplyObjects(ctx, objects.BootstrapUser); err != nil {
		return err
	}
	if err := applier.WaitJobComplete(ctx, Namespace, "skali-bootstrap-user"); err != nil {
		return err
	}
	progress.Done(profile.AdminEmail)
	return nil
}

// StampedHash reads the hash stamped by the last completed converge;
// absent or unreadable reads as empty, which matches no bundle.
func StampedHash(ctx context.Context, client *kube.Client) string {
	namespace, err := client.Clientset.CoreV1().Namespaces().Get(ctx, Namespace, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	return namespace.Annotations[HashAnnotation]
}

// StampHash re-applies the namespace stage with the bundle hash annotation
// added, under the same installer field manager, so the plain namespace
// apply at the start of the next converge clears the stamp again.
func StampHash(ctx context.Context, client *kube.Client, profile Profile) error {
	objects, err := Render(profile)
	if err != nil {
		return err
	}
	hash := Hash(profile)
	stamped := make([]unstructured.Unstructured, 0, len(objects.Namespace))
	for _, object := range objects.Namespace {
		annotated := object.DeepCopy()
		annotations := annotated.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[HashAnnotation] = hash
		annotated.SetAnnotations(annotations)
		stamped = append(stamped, *annotated)
	}
	applier := &Applier{Client: client}
	return applier.ApplyObjects(ctx, stamped)
}

// Render still supports legacy migration sources. Normal managed reconciliation
// requires S3, including when a previous init stopped before publishing a record.
func (a *Applier) checkRegistryBackend(ctx context.Context, backend, migrationID string) error {
	if err := layout.RequireRegistryS3(backend); err != nil {
		return err
	}
	core := a.Client.Clientset.CoreV1()
	claim, claimErr := core.PersistentVolumeClaims(Namespace).Get(ctx, "skali-registry-data", metav1.GetOptions{})
	if apierrors.IsNotFound(claimErr) {
		claim = nil
	} else if claimErr != nil {
		return claimErr
	}
	// Only the coordinator's committed revision can authorize the retained
	// PVC. Check even after retirement: losing the root ID would otherwise
	// silently redirect S3 reads to an empty default directory.
	state, err := (&clusterstate.Store{Client: a.Client.Clientset}).Load(ctx)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if state != nil {
		if err := state.CheckRegistryIdle(); err != nil {
			return err
		}
		m := state.RegistryMigration
		switch m.Phase {
		case clusterstate.RegistryComplete, clusterstate.RegistryRetired:
			if state.Platform.RegistryBackend != layout.RegistryS3 || migrationID != m.ID || (claim != nil && string(claim.UID) != m.ClaimUID) {
				return errors.New("registry migration does not match the installation or retained volume")
			}
			return nil
		case clusterstate.RegistryAborted:
			return errors.New("registry migration was aborted, migrate the filesystem registry before reconciling S3")
		}
	}
	if migrationID != "" {
		return errors.New("missing committed registry migration")
	}
	if claim != nil {
		return errors.New("registry data volume already exists, migrate its images before initializing S3")
	}
	return nil
}

// The token Secret, middleware and Service must exist before skalid. Only
// the S3 deployment depends on the bucket that skalid provisions.
func registryStages(objects []unstructured.Unstructured, s3 bool) (before, after []unstructured.Unstructured) {
	if !s3 {
		return objects, nil
	}
	for _, obj := range objects {
		if obj.GetKind() == "Deployment" {
			after = append(after, obj)
		} else {
			before = append(before, obj)
		}
	}
	return before, after
}

// Wait for this release to reconcile the storage policy, then for every
// filer replica to finish rolling before testing authenticated S3 access.
func (a *Applier) waitRegistryRollout(ctx context.Context, release string) error {
	err := a.wait(ctx, "registry storage reconciliation by "+release, func(ctx context.Context) (bool, error) {
		secret, err := a.Client.Clientset.CoreV1().Secrets(Namespace).Get(ctx, registrys3.Secret, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return secret.Annotations[registrys3.ReconciledBy] == release, nil
	})
	if err != nil {
		return err
	}
	return a.WaitDeploymentReady(ctx, platform.Namespace, platform.FilerDeployment)
}

// WaitRegistryStorage checks the live S3 gateway even when an old Secret
// survived an outage. A cold installation may still be starting Postgres.
func (a *Applier) WaitRegistryStorage(ctx context.Context) error {
	var last error
	err := a.wait(ctx, "authenticated registry S3 access", func(ctx context.Context) (bool, error) {
		last = CheckRegistryStorage(ctx, a.Client)
		return last == nil, nil
	})
	if err != nil && last != nil {
		return fmt.Errorf("%w: %v (check skalid logs and object storage health)", err, last)
	}
	return err
}

// CheckRegistryStorage is also used by cluster diagnose to distinguish an
// unavailable object store from a ready registry process.
func CheckRegistryStorage(ctx context.Context, client *kube.Client) error {
	secret, err := client.Clientset.CoreV1().Secrets(Namespace).Get(ctx, registrys3.Secret, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return errors.New("waiting for skalid to provision the registry bucket")
	}
	if err != nil {
		return err
	}
	if len(secret.Data[registrys3.HTTPSecret]) == 0 {
		return errors.New("registry upload secret is missing")
	}
	// A repeated check must never pin a broken forward across a k3s restart.
	defer client.ForgetServiceAddress(platform.Namespace, platform.S3Service, platform.S3Port)
	return registrys3.Check(ctx, client, string(secret.Data[registrys3.Access]), string(secret.Data[registrys3.Key]))
}
