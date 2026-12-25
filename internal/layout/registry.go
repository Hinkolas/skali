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

// ValidateRegistryInit accepts an explicit s3 from older init scripts. The
// filesystem spelling is valid only when reading a legacy installation.
func ValidateRegistryInit(requested string) error {
	if requested != "" && requested != RegistryS3 {
		return fmt.Errorf("managed registries require internal S3, remove the registry storage setting %q", requested)
	}
	return nil
}

// RequireRegistryS3 guards existing installations. An omitted backend on
// an initialized cluster means filesystem, even if init now defaults to S3.
func RequireRegistryS3(recorded string) error {
	if err := ValidateRegistryBackend(recorded); err != nil {
		return err
	}
	if recorded != RegistryS3 {
		return fmt.Errorf("existing filesystem registry requires migration to S3. Run a coordinated skali cluster upgrade first")
	}
	return nil
}
