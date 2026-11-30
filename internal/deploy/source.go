package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Hinkolas/skali/internal/gitsource"
)

// LiveSource is the commit an environment runs: the source of the latest
// promoted deployment of its target revision, with who deployed it and
// when.
type LiveSource struct {
	Source     *gitsource.Source
	Actor      string
	DeployedAt time.Time
}

// source is the recorded commit, nil for a nil LiveSource.
func (l *LiveSource) source() *gitsource.Source {
	if l == nil {
		return nil
	}
	return l.Source
}

// LiveSource reads the commit the environment runs. Nil without an error
// when it runs none that was recorded: nothing deployed yet, a target that
// no deployment promoted, or a deployment built outside git, by skali dev,
// or before sources were recorded.
func (s *Service) LiveSource(ctx context.Context, environmentID uuid.UUID) (*LiveSource, error) {
	target, err := s.st.GetEnvironmentTarget(ctx, environmentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("deploy: get target: %w", err)
	}
	if target.TargetRevisionID == nil {
		return nil, nil
	}
	return s.revisionSource(ctx, *target.TargetRevisionID)
}

// revisionSource reads the source the revision was last deployed from;
// nil when none was recorded.
func (s *Service) revisionSource(ctx context.Context, revisionID uuid.UUID) (*LiveSource, error) {
	row, err := s.st.GetRevisionDeploymentSource(ctx, &revisionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("deploy: get revision source: %w", err)
	}
	if len(row.Source) == 0 {
		return nil, nil
	}
	var source gitsource.Source
	if err := json.Unmarshal(row.Source, &source); err != nil {
		return nil, fmt.Errorf("deploy: decode revision source: %w", err)
	}
	return &LiveSource{Source: &source, Actor: row.Actor, DeployedAt: row.UpdatedAt}, nil
}

// describeSource is the transcript line of the source step: the commit,
// where it came from, and how it relates to what the environment ran.
func describeSource(source *gitsource.Source, lineage *gitsource.Lineage) string {
	line := "commit " + source.Short()
	if source.Branch != "" {
		line += " on " + source.Branch
	}
	if source.Subject != "" {
		line += ": " + source.Subject
	}
	var notes []string
	if source.Dirty {
		notes = append(notes, "with uncommitted changes")
	}
	if source.Unpushed {
		notes = append(notes, "not pushed")
	}
	if lineage != nil && lineage.Base != "" {
		base := gitsource.ShortCommit(lineage.Base)
		switch lineage.Relation {
		case gitsource.RelationAhead:
			notes = append(notes, "builds on "+base)
		case gitsource.RelationContains:
			notes = append(notes, "contains the changes of "+base)
		case gitsource.RelationSame:
		default:
			notes = append(notes, "does not contain "+base+" ("+string(lineage.Relation)+")")
		}
	}
	if len(notes) > 0 {
		line += " (" + strings.Join(notes, "; ") + ")"
	}
	return line
}
