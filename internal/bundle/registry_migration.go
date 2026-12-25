package bundle

import (
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/Hinkolas/skali/internal/layout"
)

const RegistryPreview = "skali-registry-preview"

// ReadOnlyRegistry derives both the fenced service and an isolated rehearsal
// from the production manifest. Each uses a distinct config volume so a
// kubelet config refresh cannot change the backend of a restarting old pod.
func ReadOnlyRegistry(objects *Objects, backend string, preview bool) ([]unstructured.Unstructured, error) {
	config := "skali-registry-readonly-" + backend
	var out []unstructured.Unstructured
	for _, o := range objects.Registry {
		switch o.GetKind() {
		case "ConfigMap":
			if o.GetName() != "skali-registry-config" {
				continue
			}
			cm := o.DeepCopy()
			cm.SetName(config)
			raw, _, err := unstructured.NestedString(cm.Object, "data", "config.yml")
			if err != nil {
				return nil, err
			}
			var cfg map[string]any
			if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
				return nil, err
			}
			storage, ok := cfg["storage"].(map[string]any)
			if !ok {
				return nil, errors.New("missing registry storage config")
			}
			delete(storage, "delete")
			storage["maintenance"] = map[string]any{"readonly": map[string]bool{"enabled": true}, "uploadpurging": map[string]bool{"enabled": false}}
			data, err := yaml.Marshal(cfg)
			if err != nil {
				return nil, err
			}
			if err := unstructured.SetNestedField(cm.Object, string(data), "data", "config.yml"); err != nil {
				return nil, err
			}
			out = append(out, *cm)
		case "Deployment":
			var dep appsv1.Deployment
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &dep); err != nil {
				return nil, err
			}
			spec := &dep.Spec.Template.Spec
			for i, v := range spec.Volumes {
				if v.Name == "config" {
					spec.Volumes[i].ConfigMap.Name = config
				}
				if v.Name == "data" {
					spec.Volumes[i].PersistentVolumeClaim.ReadOnly = true
				}
			}
			for i, v := range spec.Containers[0].VolumeMounts {
				if v.Name == "data" {
					spec.Containers[0].VolumeMounts[i].ReadOnly = true
				}
			}
			if preview {
				if backend != layout.RegistryS3 {
					return nil, fmt.Errorf("preview requires S3")
				}
				dep.Name = RegistryPreview
				dep.Spec.Selector.MatchLabels["app.kubernetes.io/name"] = RegistryPreview
				dep.Spec.Template.Labels["app.kubernetes.io/name"] = RegistryPreview
				*dep.Spec.Replicas = 1
				spec.Affinity = nil
			}
			data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&dep)
			if err != nil {
				return nil, err
			}
			out = append(out, unstructured.Unstructured{Object: data})
		}
	}
	if len(out) != 2 {
		return nil, errors.New("incomplete registry manifest")
	}
	return out, nil
}
