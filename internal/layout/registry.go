package layout

import (
	"fmt"
	"slices"
)

// RegistryHosts is the stable set of possible placements for an S3 registry.
// A temporarily unready node still counts. Only a topology change resizes it.
func (l Layout) RegistryHosts(backend string) []string {
	if backend != RegistryS3 {
		return nil
	}
	var hosts []string
	for name, node := range l.Nodes {
		if slices.Contains(node.Capabilities, CapabilityRegistry) {
			hosts = append(hosts, name)
		}
	}
	slices.Sort(hosts)
	return hosts
}

const (
	RegistryFilesystem = "filesystem"
	RegistryS3         = "s3"
)

func ValidateRegistryBackend(backend string) error {
	switch backend {
	case "", RegistryFilesystem, RegistryS3:
		return nil
	default:
		return fmt.Errorf("unknown registry backend %q, expected filesystem or s3", backend)
	}
}

// ResolveRegistryBackend keeps the zero value of legacy records on local storage.
// Once initialized even an explicit init cannot perform a storage migration.
func ResolveRegistryBackend(requested, recorded string, initialized bool) (string, error) {
	if err := ValidateRegistryBackend(requested); err != nil {
		return "", err
	}
	if err := ValidateRegistryBackend(recorded); err != nil {
		return "", err
	}
	if initialized {
		if requested != "" && (requested == RegistryS3) != (recorded == RegistryS3) {
			return "", fmt.Errorf("cannot change registry storage to %s during init, existing images require a migration", requested)
		}
		return recorded, nil
	}
	if requested == RegistryS3 {
		return RegistryS3, nil
	}
	return "", nil
}
