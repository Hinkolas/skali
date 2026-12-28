package substrate

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/registrys3"
	"github.com/Hinkolas/skali/internal/substrate/seaweed"
	"github.com/Hinkolas/skali/internal/version"
)

const (
	registryPreviousKey    = "skali.dev/registry-previous-access-key"
	registryCredentialHash = "skali.dev/registry-credential-hash"
)

// The registry has no application claim, route, quota or environment outputs.
// Its desired keypair lives in skali-platform. Only publish credentials to
// skali-system after the gateway accepts them, keeping the previous key
// usable until every old pod has gone. A restart can resume from either side
// of the Secret update.
func (c *Controller) ensureRegistryStorage(ctx context.Context) (bool, error) {
	const bucket = registrys3.Bucket
	sw := c.deps.Seaweed
	published, err := c.deps.Cluster.GetSecret(ctx, bundle.Namespace, registrys3.Secret)
	if apierrors.IsNotFound(err) {
		published = nil
	} else if err != nil {
		return false, err
	}
	source, err := c.deps.Cluster.GetSecret(ctx, Namespace, registrys3.Secret)
	if apierrors.IsNotFound(err) {
		source = nil
	} else if err != nil {
		return false, err
	}
	if published != nil || source != nil {
		exists, err := sw.BucketExists(ctx, bucket)
		if err != nil {
			return false, err
		}
		if !exists {
			return false, errors.New("registry bucket disappeared, restore the object store before continuing")
		}
	} else if err := sw.EnsureBucket(ctx, bucket); err != nil {
		return false, err
	}
	if _, err := sw.EnsureBucketConfiguration(ctx, bucket, seaweed.RegistryBucketPolicy(bucket), nil); err != nil {
		return false, err
	}

	var access, key, signing string
	if source == nil {
		if published != nil {
			signing = string(published.Data[registrys3.HTTPSecret])
		}
		if signing == "" {
			signing = rand.Text()
		}
		access, key, err = c.createKeypairSecret(ctx, registrys3.Secret,
			map[string]string{seaweed.SystemLabel: "object-storage"}, map[string]string{registrys3.HTTPSecret: signing})
		if err != nil {
			return false, err
		}
	} else {
		current := currentCredential(source)
		access, key = current.AccessKey, current.SecretKey
		signing = string(source.Data[registrys3.HTTPSecret])
		if access == "" || key == "" || signing == "" {
			return false, errors.New("registry source credential is incomplete")
		}
	}
	var previous string
	if published != nil {
		previous = published.Annotations[registryPreviousKey]
		old := string(published.Data[registrys3.Access])
		if old != access {
			if previous != "" {
				// Finish the published rollout before starting the next one.
				access, key = old, string(published.Data[registrys3.Key])
			} else {
				previous = old
			}
		} else if string(published.Data[registrys3.Key]) != key {
			return false, errors.New("registry rotation requires a new access key as well as a new secret key")
		}
	}
	pair := seaweed.Credential{AccessKey: access, SecretKey: key}
	identity := seaweed.Identity{Name: bucket, Actions: seaweed.BucketActions(bucket), Credentials: []seaweed.Credential{pair}}
	if previous != "" {
		identities, err := sw.Identities(ctx)
		if err != nil {
			return false, err
		}
		if current := identities.Find(bucket); current != nil {
			for _, cred := range current.Credentials {
				if cred.AccessKey == previous {
					identity.Credentials = append(identity.Credentials, cred)
				}
			}
		}
	}
	if err := sw.EnsureIdentity(ctx, identity); err != nil {
		return false, err
	}
	if err := sw.CheckRegistryAccess(ctx, pair); err != nil {
		return false, fmt.Errorf("check bucket access: %w", err)
	}
	secret := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name: registrys3.Secret, Namespace: bundle.Namespace,
			Annotations: map[string]string{registrys3.ReconciledBy: version.Version},
		},
		Data: map[string][]byte{registrys3.Access: []byte(access), registrys3.Key: []byte(key), registrys3.HTTPSecret: []byte(signing)},
	}
	if previous != "" {
		secret.Annotations[registryPreviousKey] = previous
	}
	if _, err := c.deps.Cluster.ApplyAs(ctx, secret, kube.FieldManagerPlatform, false); err != nil {
		return false, err
	}
	if previous == "" {
		return false, nil
	}
	return c.rollRegistryCredential(ctx, secret, identity)
}

// The installer owns the deployment. The controller owns just this one
// template annotation, so an ordinary bundle converge does not undo a roll.
func (c *Controller) rollRegistryCredential(ctx context.Context, secret *corev1.Secret, identity seaweed.Identity) (bool, error) {
	const name = "skali-registry"
	dep, err := c.deps.Cluster.GetObject(ctx, deploymentsGVR, bundle.Namespace, name)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	hash := secretDataHash(secret)
	active, _, _ := unstructured.NestedString(dep.Object, "spec", "template", "metadata", "annotations", registryCredentialHash)
	if active != hash {
		patch := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": map[string]any{"name": name, "namespace": bundle.Namespace},
			"spec":     map[string]any{"template": map[string]any{"metadata": map[string]any{"annotations": map[string]any{registryCredentialHash: hash}}}},
		}}
		_, err := c.deps.Cluster.ApplyAs(ctx, patch, kube.FieldManagerPlatform, false)
		return true, err
	}
	status := func(field string) int64 { v, _, _ := unstructured.NestedInt64(dep.Object, "status", field); return v }
	replicas, _, _ := unstructured.NestedInt64(dep.Object, "spec", "replicas")
	if replicas < 1 || status("observedGeneration") < dep.GetGeneration() ||
		status("updatedReplicas") != replicas || status("availableReplicas") != replicas ||
		status("replicas") != replicas {
		return true, nil
	}
	pods, err := c.deps.Cluster.ListPods(ctx, bundle.Namespace, "app.kubernetes.io/name="+name)
	if err != nil {
		return false, err
	}
	if int64(len(pods)) < replicas {
		return true, nil
	}
	for _, pod := range pods {
		if pod.Annotations[registryCredentialHash] != hash {
			return true, nil
		}
	}
	identity.Credentials = identity.Credentials[:1]
	if err := c.deps.Seaweed.EnsureIdentity(ctx, identity); err != nil {
		return false, err
	}
	delete(secret.Annotations, registryPreviousKey)
	_, err = c.deps.Cluster.ApplyAs(ctx, secret, kube.FieldManagerPlatform, false)
	return false, err
}
