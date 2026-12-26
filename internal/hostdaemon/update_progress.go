package hostdaemon

import (
	"context"
	"time"

	"github.com/Hinkolas/skali/internal/clusterstate"
)

// Only publish stage titles, never command output or credential details.
// Reporting is best effort. A conflict must not abort a platform rollout.
type platformProgress struct {
	ctx   context.Context
	store *clusterstate.Store
	id    string
}

func (p platformProgress) Start(title string) {
	_, _ = p.store.Update(p.ctx, func(s *clusterstate.State) error {
		op := s.Operations[p.id]
		if s.CurrentOperation != p.id || op.Phase != clusterstate.OperationPlatform {
			return context.Canceled
		}
		op.Activity = platformActivity(title)
		op.UpdatedAt = time.Now().UTC().Truncate(time.Second)
		s.Operations[p.id] = op
		return nil
	})
}
func (platformProgress) Done(string) {}
func (platformProgress) Skip(string) {}
func (platformProgress) Note(string) {}

// Translate the installer stage names into descriptions for administrators.
func platformActivity(title string) string {
	switch title {
	case "Apply blessed operators":
		return "Updating Kubernetes operators."
	case "Apply cluster issuer":
		return "Configuring the cluster certificate issuer."
	case "Apply edge TLS policy":
		return "Applying the TLS policy."
	case "Apply bootstrap database":
		return "Updating PostgreSQL and waiting for it to be ready."
	case "Apply registry prerequisites":
		return "Preparing registry storage."
	case "Apply managed registry":
		return "Updating the container registry."
	case "Apply skalid":
		return "Updating skalid and Studio. The connection may briefly drop."
	case "Wait for registry bucket and credentials":
		return "Waiting for the registry bucket and credentials."
	default:
		return title
	}
}
