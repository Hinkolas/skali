package gitsource

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// repo is a scratch git repository driven through the git CLI.
type repo struct {
	t   *testing.T
	dir string
}

func newRepo(t *testing.T, dir string) *repo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	require.NoError(t, os.MkdirAll(dir, 0o755))
	r := &repo{t: t, dir: dir}
	r.git("init", "--quiet", "--initial-branch=main")
	return r
}

func (r *repo) git(args ...string) string {
	r.t.Helper()
	command := exec.Command("git", append([]string{"-C", r.dir}, args...)...)
	command.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := command.CombinedOutput()
	require.NoError(r.t, err, "git %s: %s", strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}

func (r *repo) write(name, content string) {
	r.t.Helper()
	require.NoError(r.t, os.WriteFile(filepath.Join(r.dir, name), []byte(content), 0o644))
}

// commit writes a file and commits it, returning the commit.
func (r *repo) commit(name, content, message string) string {
	r.t.Helper()
	r.write(name, content)
	r.git("add", name)
	r.git("commit", "--quiet", "-m", message)
	return r.git("rev-parse", "HEAD")
}

func (r *repo) source() *Source {
	r.t.Helper()
	source, err := Inspect(context.Background(), r.dir)
	require.NoError(r.t, err)
	require.NotNil(r.t, source)
	return source
}

func TestInspectOutsideGit(t *testing.T) {
	source, err := Inspect(context.Background(), t.TempDir())
	require.NoError(t, err)
	require.Nil(t, source)
}

func TestInspectWithoutCommits(t *testing.T) {
	r := newRepo(t, t.TempDir())
	source, err := Inspect(context.Background(), r.dir)
	require.NoError(t, err)
	require.Nil(t, source)
}

func TestInspectReadsCommitBranchAndState(t *testing.T) {
	r := newRepo(t, t.TempDir())
	commit := r.commit("app.txt", "one", "Add the app\n\nWith a body.")
	source := r.source()
	require.Equal(t, commit, source.Commit)
	require.Equal(t, r.git("rev-parse", "HEAD^{tree}"), source.Tree)
	require.Equal(t, "main", source.Branch)
	require.Equal(t, "Add the app", source.Subject)
	require.False(t, source.Dirty)
	require.False(t, source.Unpushed, "a repository without remotes has nothing to push to")
	require.NoError(t, source.Validate())

	r.write("app.txt", "two")
	require.True(t, r.source().Dirty, "a modified tracked file is uncommitted work")
	r.git("checkout", "--quiet", "app.txt")
	r.write("new.txt", "untracked")
	require.True(t, r.source().Dirty, "an untracked file is built too")

	r.git("checkout", "--quiet", "--detach")
	require.Empty(t, r.source().Branch)
}

func TestInspectDirtyOnlyCountsTheProjectDirectory(t *testing.T) {
	root := t.TempDir()
	r := newRepo(t, root)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "app"), 0o755))
	r.commit("app/skali.yaml", "name: app", "Add the app")
	r.write("notes.txt", "elsewhere in the monorepo")

	source, err := Inspect(context.Background(), filepath.Join(root, "app"))
	require.NoError(t, err)
	require.False(t, source.Dirty)
}

func TestInspectUnpushed(t *testing.T) {
	remote := newRepo(t, filepath.Join(t.TempDir(), "remote"))
	remote.commit("app.txt", "one", "Initial")
	clone := filepath.Join(t.TempDir(), "clone")
	require.NoError(t, exec.Command("git", "clone", "--quiet", remote.dir, clone).Run())
	r := &repo{t: t, dir: clone}
	require.False(t, r.source().Unpushed)

	r.commit("app.txt", "two", "Local only")
	require.True(t, r.source().Unpushed)
}

func relate(t *testing.T, dir string, head, live *Source, opts RelateOptions) Check {
	t.Helper()
	check, err := Relate(context.Background(), dir, head, live, opts)
	require.NoError(t, err)
	return check
}

func TestRelate(t *testing.T) {
	r := newRepo(t, t.TempDir())
	base := r.commit("app.txt", "one", "Base")
	baseSource := r.source()

	t.Run("none", func(t *testing.T) {
		require.Equal(t, RelationNone, relate(t, r.dir, baseSource, nil, RelateOptions{}).Relation)
	})
	t.Run("unverified", func(t *testing.T) {
		require.Equal(t, RelationUnverified, relate(t, r.dir, nil, baseSource, RelateOptions{}).Relation)
	})
	t.Run("same", func(t *testing.T) {
		require.Equal(t, RelationSame, relate(t, r.dir, baseSource, baseSource, RelateOptions{}).Relation)
	})

	r.commit("app.txt", "two", "Second")
	r.commit("app.txt", "three", "Third")
	ahead := r.source()
	t.Run("ahead", func(t *testing.T) {
		check := relate(t, r.dir, ahead, baseSource, RelateOptions{})
		require.Equal(t, RelationAhead, check.Relation)
		require.Equal(t, 2, check.Ahead)
	})
	t.Run("behind", func(t *testing.T) {
		check := relate(t, r.dir, baseSource, ahead, RelateOptions{})
		require.Equal(t, RelationBehind, check.Relation)
		require.Equal(t, 2, check.MissingCount)
		require.Len(t, check.Missing, 2)
		require.Contains(t, check.Missing[0], "Third")
	})

	// The incident's shape: a teammate's line of work from the shared base
	// that never saw the deployed commits.
	r.git("checkout", "--quiet", "-b", "teammate", base)
	r.commit("popup.txt", "christmas", "Add the closure popup")
	teammate := r.source()
	t.Run("diverged", func(t *testing.T) {
		check := relate(t, r.dir, teammate, ahead, RelateOptions{})
		require.Equal(t, RelationDiverged, check.Relation)
		require.Equal(t, 2, check.MissingCount)
	})

	t.Run("unknown", func(t *testing.T) {
		unpushed := &Source{Commit: strings.Repeat("ab", 20), Tree: strings.Repeat("cd", 20)}
		fetched := false
		check := relate(t, r.dir, teammate, unpushed, RelateOptions{Fetch: true, OnFetch: func() { fetched = true }})
		require.Equal(t, RelationUnknown, check.Relation)
		require.True(t, fetched, "a missing commit is looked for on the remotes")
		require.True(t, check.Fetched)
	})

	t.Run("contains after a squash merge", func(t *testing.T) {
		r.git("checkout", "--quiet", "main")
		r.git("checkout", "--quiet", "-b", "feature")
		r.commit("feature.txt", "a", "Feature part one")
		r.commit("feature.txt", "b", "Feature part two")
		deployed := r.source()
		r.git("checkout", "--quiet", "main")
		r.git("merge", "--quiet", "--squash", "feature")
		r.git("commit", "--quiet", "-m", "Feature (#1)")
		r.git("branch", "--quiet", "-D", "feature")
		r.commit("later.txt", "x", "Later work")
		check := relate(t, r.dir, r.source(), deployed, RelateOptions{})
		require.Equal(t, RelationContains, check.Relation)
	})
}

func TestRelateFetchesAPushedCommit(t *testing.T) {
	remote := newRepo(t, filepath.Join(t.TempDir(), "remote"))
	remote.commit("app.txt", "one", "Initial")
	clone := filepath.Join(t.TempDir(), "clone")
	require.NoError(t, exec.Command("git", "clone", "--quiet", remote.dir, clone).Run())
	r := &repo{t: t, dir: clone}

	// Someone else pushes and deploys; this checkout has not fetched yet.
	remote.commit("app.txt", "two", "Pushed elsewhere")
	live := remote.source()
	check := relate(t, r.dir, r.source(), live, RelateOptions{Fetch: true})
	require.True(t, check.Fetched)
	require.NoError(t, check.FetchErr)
	require.Equal(t, RelationBehind, check.Relation, "the fetch finds the commit, which the checkout lacks")
}

func TestRelationContained(t *testing.T) {
	for _, relation := range []Relation{RelationNone, RelationSame, RelationAhead, RelationContains} {
		require.True(t, relation.Contained(), relation)
	}
	for _, relation := range []Relation{RelationBehind, RelationDiverged, RelationUnknown, RelationUnverified} {
		require.False(t, relation.Contained(), relation)
		require.True(t, relation.Valid(), relation)
	}
	require.False(t, Relation("sideways").Valid())
}

func TestSourceValidate(t *testing.T) {
	valid := Source{Commit: strings.Repeat("a", 40), Tree: strings.Repeat("b", 64), Branch: "main", Subject: "Fix it"}
	require.NoError(t, valid.Validate())
	for name, mutate := range map[string]func(*Source){
		"short commit":     func(s *Source) { s.Commit = "abc123" },
		"uppercase commit": func(s *Source) { s.Commit = strings.Repeat("A", 40) },
		"bad tree":         func(s *Source) { s.Tree = "nope" },
		"newline subject":  func(s *Source) { s.Subject = "one\ntwo" },
		"long subject":     func(s *Source) { s.Subject = strings.Repeat("x", MaxSubject+1) },
		"long branch":      func(s *Source) { s.Branch = strings.Repeat("b", 256) },
	} {
		source := valid
		mutate(&source)
		require.Error(t, source.Validate(), name)
	}
}
