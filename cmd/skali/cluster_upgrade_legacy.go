package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/updates"
	"github.com/Hinkolas/skali/internal/version"
)

// v0.1.4 cannot parse the approval flag or persist consent. Its --wait
// worker hands observation to the new CLI when the API rolls. The observer
// can return the exact operation requesting approval to the launcher, but
// cannot mutate it. Only the original, explicitly approved invocation may
// dispatch a separate, operation-bound resume to the matching release.
const (
	approvalReceiptEnv    = "SKALI_UPGRADE_RECEIPT"
	exitApprovalRequested = 214
)

func (d *dispatcher) runLegacyUpgrade(ctx context.Context, remote string, fetch *cliFetch) (bool, int) {
	var args []string
	var target string
	approved := false
	for i, arg := range d.args {
		if arg == "--" {
			args = append(args, d.args[i:]...)
			break
		}
		switch {
		case arg == "--approve-registry-migration" || arg == "--approve-registry-migration=true":
			approved = true
			continue
		case arg == "--approve-registry-migration=false":
			approved = false
			continue
		case arg == "--version" && i+1 < len(d.args):
			target = d.args[i+1]
		case strings.HasPrefix(arg, "--version="):
			target = strings.TrimPrefix(arg, "--version=")
		}
		args = append(args, arg)
	}
	legacy := *d
	legacy.args = args
	if !approved {
		return legacy.runLoop(ctx, remote, fetch.version, fetch.path)
	}
	if !version.IsRelease(target) || version.Older(target, clusterstate.RegistryReleaseVersion) || version.Older(d.homeVersion, target) || d.selected.Instance == "" {
		return d.failure(fmt.Errorf("approving a legacy registry migration requires a pinned installation and an exact --version supported by this CLI"))
	}
	dir, err := os.MkdirTemp("", "skali-upgrade-")
	if err != nil {
		return d.failure(err)
	}
	defer os.RemoveAll(dir)
	receipt := filepath.Join(dir, "operation")
	legacy.environ = func() []string { return append(d.environ(), approvalReceiptEnv+"="+receipt) }
	// The old API cannot store consent for a detached migration.
	legacy.args = append(legacy.args, "--wait")
	fmt.Fprintln(d.stderr, "Waiting for the new API to request approval. Registry writes stay enabled until then. After a successful update, Skali automatically deletes the original volume after 24 hours if S3 checks pass. Keep this terminal open to approve the migration.")
	handled, code := legacy.runLoop(ctx, remote, fetch.version, fetch.path)
	if code != exitApprovalRequested {
		return handled, code
	}
	raw, err := os.ReadFile(receipt)
	if err != nil || uuid.Validate(string(raw)) != nil {
		return d.failure(fmt.Errorf("could not identify the update requesting approval; review Software update"))
	}
	next := *d
	selected := *d.selected
	selected.Release = target
	selected.ApproveOperation = string(raw)
	next.selected = &selected
	worker, err := next.ensureCLI(ctx, remote, target)
	if err != nil {
		return d.failure(err)
	}
	return next.runLoop(ctx, remote, target, worker.path)
}

func approvalReceipt(status *updates.Status) error {
	path := os.Getenv(approvalReceiptEnv)
	selected := invocationContext
	if path == "" || selected == nil || selected.Handoffs != 1 || selected.Parent != os.Getppid() ||
		status.Operation == nil || uuid.Validate(status.Operation.ID) != nil || checkApprovalResume(status, version.Version, status.Operation.ID) != nil {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(status.Operation.ID)
	if err := f.Close(); err != nil {
		return err
	}
	if writeErr != nil {
		return writeErr
	}
	return &dispatchedExit{code: exitApprovalRequested}
}

func checkApprovalResume(status *updates.Status, target, id string) error {
	if status.Summary.Action != "retry" || status.Operation == nil || status.Operation.Phase != clusterstate.OperationFailed || status.Operation.ID != id ||
		status.Operation.TargetVersion != target || status.Summary.TargetVersion != target ||
		status.Summary.Approval == nil || status.Summary.Approval.Token != clusterstate.RegistryApprovalToken(target, id) ||
		!status.Summary.Approval.Waiting {
		return fmt.Errorf("update %s is no longer waiting for registry approval; review Software update", id)
	}
	return nil
}
