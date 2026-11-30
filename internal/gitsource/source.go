// Package gitsource records which git commit a deployment was built from
// and relates a checkout to the commit an environment runs. The Source and
// Lineage types are the wire shape shared by the CLI and the server; the
// git operations (Inspect, Relate) run only in the CLI, which has the
// repository. The server stores what the CLI reports and enforces the
// verdict, it never reads a repository itself.
package gitsource

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Source is the git state of the checkout a deployment was built from.
type Source struct {
	// Commit is the full object name of HEAD.
	Commit string `json:"commit"`
	// Tree is the object name of HEAD's tree. Two commits with the same
	// tree hold the same files, which is how a squash-merged or rebased
	// commit is still recognized once its original name is gone.
	Tree string `json:"tree,omitempty"`
	// Branch is the checked-out branch, empty on a detached HEAD.
	Branch string `json:"branch,omitempty"`
	// Subject is the first line of the commit message.
	Subject string `json:"subject,omitempty"`
	// Dirty: the project directory had uncommitted changes, so what was
	// built is the commit plus changes nobody else can see.
	Dirty bool `json:"dirty,omitempty"`
	// Unpushed: the repository has remotes and none of their
	// remote-tracking branches contained the commit when it was deployed.
	Unpushed bool `json:"unpushed,omitempty"`
}

// MaxSubject bounds the recorded subject, in runes.
const MaxSubject = 200

var objectName = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// Validate checks a source reported by a client before it is stored.
func (s *Source) Validate() error {
	if !objectName.MatchString(s.Commit) {
		return errors.New("source.commit must be a full git object name")
	}
	if s.Tree != "" && !objectName.MatchString(s.Tree) {
		return errors.New("source.tree must be a full git object name")
	}
	if len(s.Branch) > 255 || !printable(s.Branch) {
		return errors.New("source.branch must be a branch name of at most 255 bytes")
	}
	if utf8.RuneCountInString(s.Subject) > MaxSubject || !printable(s.Subject) {
		return fmt.Errorf("source.subject must be one line of at most %d characters", MaxSubject)
	}
	return nil
}

func printable(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

// Short is the abbreviated commit name used in messages.
func (s *Source) Short() string {
	return ShortCommit(s.Commit)
}

// ShortCommit abbreviates a commit name to seven characters.
func ShortCommit(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}

// Relation is how a checkout's HEAD relates to the commit an environment
// runs.
type Relation string

const (
	// RelationNone: the environment runs no recorded commit (its first
	// deploy, or everything so far came from outside git).
	RelationNone Relation = "none"
	// RelationSame: HEAD is the commit the environment runs.
	RelationSame Relation = "same"
	// RelationAhead: the running commit is an ancestor of HEAD.
	RelationAhead Relation = "ahead"
	// RelationContains: the running commit is not an ancestor, but a commit
	// with its exact tree is (it was squash-merged or rebased).
	RelationContains Relation = "contains"
	// RelationBehind: HEAD is an ancestor of the running commit; deploying
	// would roll the environment back.
	RelationBehind Relation = "behind"
	// RelationDiverged: both have commits the other lacks.
	RelationDiverged Relation = "diverged"
	// RelationUnknown: the running commit is neither in the checkout nor on
	// its remotes, typically because it was never pushed.
	RelationUnknown Relation = "unknown"
	// RelationUnverified: the deploy reports no source of its own (built
	// outside git, or by a client that does not report one), so nothing
	// can be compared.
	RelationUnverified Relation = "unverified"
)

// Valid reports whether r is one of the defined relations.
func (r Relation) Valid() bool {
	switch r {
	case RelationNone, RelationSame, RelationAhead, RelationContains,
		RelationBehind, RelationDiverged, RelationUnknown, RelationUnverified:
		return true
	}
	return false
}

// Contained reports whether deploying keeps everything the environment
// runs: the checkout already has the running commit's changes.
func (r Relation) Contained() bool {
	switch r {
	case RelationNone, RelationSame, RelationAhead, RelationContains:
		return true
	}
	return false
}

// Lineage is what a client reports about its checkout against the
// environment: the running commit it compared with (empty when the
// environment runs none) and the verdict. The server refuses the deploy
// when Base no longer names the running commit.
type Lineage struct {
	Base     string   `json:"base"`
	Relation Relation `json:"relation"`
}

// Lineage modes, an environment setting.
const (
	// ModeEnforce refuses a deploy whose checkout does not contain the
	// running commit, unless an environment admin bypasses protection.
	ModeEnforce = "enforce"
	// ModeWarn deploys anyway and says so.
	ModeWarn = "warn"
	// ModeOff skips the check; sources are still recorded.
	ModeOff = "off"
)

// ValidMode reports whether mode is a lineage mode.
func ValidMode(mode string) bool {
	return mode == ModeEnforce || mode == ModeWarn || mode == ModeOff
}
