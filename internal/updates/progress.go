package updates

import (
	"fmt"
	"time"

	"github.com/Hinkolas/skali/internal/clusterstate"
)

// The denominator is stable before the new coordinator can discover its
// migration plan. Migrations belong to the platform milestone, cleanup to
// verification. Neither earns credit until its parent milestone finishes.
func updateProgress(op *OperationState, nodes []NodeState, now time.Time) Progress {
	p := Progress{Total: len(op.Steps) + 2, Stage: "nodes", Phase: "Preparing", Activity: "Checking the release and cluster."}
	var running, next *StepState
	for i := range op.Steps {
		step := &op.Steps[i]
		switch step.Phase {
		case clusterstate.StepComplete:
			p.Done++
		case clusterstate.StepRunning:
			running = step
		case clusterstate.StepFailed, clusterstate.StepPending:
			if next == nil {
				next = step
			}
		}
	}
	phase := op.Phase
	if phase == clusterstate.OperationFailed && op.failedPhase != "" {
		phase = op.failedPhase
	}
	switch {
	case phase == clusterstate.OperationComplete:
		p.Stage, p.Phase, p.Activity, p.Done = "complete", "Complete", "Cluster release verified.", p.Total
	case phase == clusterstate.OperationVerifying:
		p.Done++
		p.Stage, p.Phase, p.Activity = "verify", "Verifying", "Checking node versions, Kubernetes and the platform rollout."
	case phase == clusterstate.OperationPlatform || phase == clusterstate.OperationInitializing || phase == clusterstate.OperationActivating || (len(op.Steps) > 0 && p.Done == len(op.Steps)):
		p.Stage, p.Phase, p.Activity = "platform", "Updating platform", "Updating skalid and Studio. The connection may briefly drop."
		switch phase {
		case clusterstate.OperationActivating, clusterstate.OperationUpgrading:
			p.Phase, p.Activity = "Checking nodes", "All nodes have finished. Checking the cluster before the platform rollout."
		case clusterstate.OperationInitializing:
			p.Phase, p.Activity = "Waiting for initialization", "Waiting for the platform to finish initializing."
		}
	case running != nil:
		p.Phase = "Updating nodes"
		p.Activity = fmt.Sprintf("Updating %s (node %d of %d).", running.Node, p.Done+1, len(op.Steps))
		for _, n := range nodes {
			if n.ID != running.NodeID {
				continue
			}
			switch {
			case !n.LastSeen.IsZero() && now.Sub(n.LastSeen) > clusterstate.HeartbeatWindow:
				p.Activity = "Waiting for " + n.Name + " to reconnect."
			case n.AgentVersion == op.TargetVersion && n.Role == "server" && n.CoordinatorVersion != op.TargetVersion:
				p.Activity = "Waiting for the coordinator on " + n.Name + " to report the new release."
			case n.AgentVersion == op.TargetVersion && op.k3s != "" && n.K3sVersion != op.k3s:
				p.Activity = "Waiting for " + n.Name + " to report Kubernetes " + op.k3s + "."
			}
			break
		}
	case next != nil:
		p.Phase = "Updating nodes"
		p.Activity = fmt.Sprintf("Next up is %s (node %d of %d).", next.Node, p.Done+1, len(op.Steps))
		if next.Phase == clusterstate.StepFailed {
			p.Activity = "Retrying " + next.Node + "."
		}
	}
	if op.migration != "" && p.Stage != "nodes" {
		p.Phase = "Platform migration"
		if op.migration == clusterstate.MigrationCleanup {
			p.Phase = "Post-update cleanup"
		}
	}
	if op.activity != "" && p.Stage != "nodes" {
		p.Activity = op.activity
	}
	if op.Phase == clusterstate.OperationFailed {
		p.Activity = op.Error
	}
	p.Percent = 100 * p.Done / p.Total
	return p
}
