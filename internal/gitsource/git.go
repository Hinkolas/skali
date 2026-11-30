package gitsource

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// fetchTimeout bounds the one fetch Relate may run.
const fetchTimeout = 60 * time.Second

// historyDepth bounds how far back Relate looks for a commit with the
// running commit's tree.
const historyDepth = 10000

// git runs one git command in dir and returns its trimmed stdout. Prompts
// for credentials are disabled: a deploy must not hang on them.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	command.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		if message := strings.TrimSpace(stderr.String()); message != "" {
			return "", fmt.Errorf("git %s: %s", args[0], message)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// exitCode runs a git command whose answer is its exit status (0 yes, 1
// no); anything else is an error.
func exitCode(ctx context.Context, dir string, args ...string) (bool, error) {
	command := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	command.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	err := command.Run()
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git %s: %w", args[0], err)
}

// Inspect reads the source of the checkout at dir. It returns nil without
// an error when there is nothing to record: git is not installed, dir is
// not inside a work tree, or the branch has no commit yet. Uncommitted
// changes count only inside dir, the project directory, so unrelated work
// elsewhere in a monorepo does not mark the deploy dirty.
func Inspect(ctx context.Context, dir string) (*Source, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return nil, nil
	}
	if inside, err := git(ctx, dir, "rev-parse", "--is-inside-work-tree"); err != nil || inside != "true" {
		return nil, nil
	}
	commit, err := git(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil || commit == "" {
		return nil, nil // no commit yet
	}
	source := &Source{Commit: commit}
	if source.Tree, err = git(ctx, dir, "rev-parse", "HEAD^{tree}"); err != nil {
		return nil, err
	}
	// symbolic-ref fails on a detached HEAD, which records no branch.
	source.Branch, _ = git(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if subject, err := git(ctx, dir, "log", "-1", "--format=%s", "HEAD"); err == nil {
		source.Subject = truncate(subject, MaxSubject)
	}
	status, err := git(ctx, dir, "status", "--porcelain", "--", ".")
	if err != nil {
		return nil, err
	}
	source.Dirty = status != ""
	remotes, err := git(ctx, dir, "remote")
	if err != nil {
		return nil, err
	}
	if remotes != "" {
		containing, err := git(ctx, dir, "for-each-ref", "--contains", "HEAD", "--count=1",
			"--format=%(refname)", "refs/remotes")
		if err != nil {
			return nil, err
		}
		source.Unpushed = containing == ""
	}
	return source, nil
}

func truncate(s string, runes int) string {
	if utf8.RuneCountInString(s) <= runes {
		return s
	}
	r := []rune(s)
	return string(r[:runes-1]) + "…"
}

// Check is the outcome of relating a checkout to the running commit.
type Check struct {
	Relation Relation
	// Ahead counts the commits HEAD has beyond the running commit
	// (RelationAhead).
	Ahead int
	// Missing lists up to five running commits HEAD lacks, newest first,
	// as "<short> <subject>" (RelationBehind and RelationDiverged);
	// MissingCount counts all of them.
	Missing      []string
	MissingCount int
	// Fetched: the running commit was not in the checkout, so its remotes
	// were fetched once to look for it. FetchErr is that fetch's failure.
	Fetched  bool
	FetchErr error
}

// RelateOptions tunes Relate.
type RelateOptions struct {
	// Fetch allows one git fetch from every remote when the running commit
	// is not in the checkout.
	Fetch bool
	// OnFetch is called just before that fetch, so the caller can say why
	// the deploy pauses.
	OnFetch func()
}

// Relate compares the checkout at dir, whose source is head (nil outside
// git), with live, the source the environment runs (nil when it runs no
// recorded commit).
func Relate(ctx context.Context, dir string, head, live *Source, opts RelateOptions) (Check, error) {
	switch {
	case live == nil || live.Commit == "":
		return Check{Relation: RelationNone}, nil
	case head == nil:
		return Check{Relation: RelationUnverified}, nil
	case head.Commit == live.Commit:
		return Check{Relation: RelationSame}, nil
	}
	var check Check
	known, err := hasCommit(ctx, dir, live.Commit)
	if err != nil {
		return check, err
	}
	if !known && opts.Fetch {
		if opts.OnFetch != nil {
			opts.OnFetch()
		}
		fetchCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
		_, check.FetchErr = git(fetchCtx, dir, "fetch", "--quiet", "--no-tags", "--all")
		cancel()
		check.Fetched = true
		if known, err = hasCommit(ctx, dir, live.Commit); err != nil {
			return check, err
		}
	}
	if known {
		ancestor, err := exitCode(ctx, dir, "merge-base", "--is-ancestor", live.Commit, head.Commit)
		if err != nil {
			return check, err
		}
		if ancestor {
			check.Relation = RelationAhead
			check.Ahead, err = count(ctx, dir, live.Commit+".."+head.Commit)
			return check, err
		}
	}
	if contained, err := treeInHistory(ctx, dir, head.Commit, live.Tree); err != nil {
		return check, err
	} else if contained {
		check.Relation = RelationContains
		return check, nil
	}
	if !known {
		check.Relation = RelationUnknown
		return check, nil
	}
	if check.MissingCount, err = count(ctx, dir, head.Commit+".."+live.Commit); err != nil {
		return check, err
	}
	missing, err := git(ctx, dir, "log", "-n", "5", "--format=%h %s", head.Commit+".."+live.Commit)
	if err != nil {
		return check, err
	}
	if missing != "" {
		check.Missing = strings.Split(missing, "\n")
	}
	behind, err := exitCode(ctx, dir, "merge-base", "--is-ancestor", head.Commit, live.Commit)
	if err != nil {
		return check, err
	}
	check.Relation = RelationDiverged
	if behind {
		check.Relation = RelationBehind
	}
	return check, nil
}

// hasCommit reports whether the commit object is in the repository.
// rev-parse --verify --quiet exits 1 for a name that resolves to nothing.
func hasCommit(ctx context.Context, dir, commit string) (bool, error) {
	return exitCode(ctx, dir, "rev-parse", "--verify", "--quiet", commit+"^{commit}")
}

func count(ctx context.Context, dir, revisions string) (int, error) {
	out, err := git(ctx, dir, "rev-list", "--count", revisions)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}

// treeInHistory reports whether a commit reachable from head has exactly
// the given tree.
func treeInHistory(ctx context.Context, dir, head, tree string) (bool, error) {
	if tree == "" {
		return false, nil
	}
	out, err := git(ctx, dir, "log", "-n", strconv.Itoa(historyDepth), "--format=%T", head)
	if err != nil {
		return false, err
	}
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		if scanner.Text() == tree {
			return true, nil
		}
	}
	return false, scanner.Err()
}
