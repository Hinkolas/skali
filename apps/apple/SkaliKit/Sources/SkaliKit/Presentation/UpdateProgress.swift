import Foundation

// How the update screens read the update document, kept with the Studio's
// (studio/src/lib/types/updates.ts and the System > Updates page) so the
// app and the browser tell the same story.

/// The three stages an update walks: every node, then the platform, then a
/// verification pass.
public enum UpdateStage: Int, CaseIterable, Sendable, Comparable {
    case nodes, platform, verify

    public static func < (a: UpdateStage, b: UpdateStage) -> Bool { a.rawValue < b.rawValue }
}

extension UpdateOperation {
    /// The stage the coordinator phase belongs to; nil once complete.
    public var stage: UpdateStage? {
        switch phase {
        case "activating-topology", "reconciling-platform", "awaiting-platform-initialization": .platform
        case "verifying": .verify
        case "complete": nil
        default: !steps.isEmpty && completedSteps == steps.count ? .platform : .nodes
        }
    }

    public var isSettled: Bool { phase == "complete" || phase == "failed" }

    public var completedSteps: Int { steps.count { $0.phase == .complete } }

    public var runningSteps: [Step] { steps.filter { $0.phase == .running } }

    public var failedStep: Step? { steps.first { $0.phase == .failed } }

    /// The operator-facing name of the coordinator phase.
    public var phaseLabel: String {
        Self.phaseLabels[phase] ?? phase
    }

    private static let phaseLabels: [String: String] = [
        "pending": "Preparing",
        "upgrading-nodes": "Upgrading nodes",
        "adding-nodes": "Adding nodes",
        "activating-topology": "Checking nodes",
        "awaiting-platform-initialization": "Waiting for initialization",
        "reconciling-platform": "Moving the platform",
        "removing-nodes": "Removing nodes",
        "rebalancing-workloads": "Rebalancing workloads",
        "verifying": "Verifying",
        "complete": "Complete",
        "failed": "Failed",
    ]
}

extension UpdateStatus {
    /// The server knows where an update stopped, including verification
    /// failures. Older daemons only send the operation and per-node steps.
    public var currentStage: UpdateStage? {
        switch summary.progress.stage {
        case "nodes": .nodes
        case "platform": .platform
        case "verify": .verify
        case "complete": nil
        default: operation?.stage
        }
    }

    public var progressTitle: String {
        if summary.progress.stage == nil && currentStage == .platform { return "Updating platform" }
        return summary.progress.phase
    }

    public var activity: String {
        if let message = summary.progress.activity, !message.isEmpty { return message }
        switch currentStage {
        case .platform: return "Checking the cluster and updating the platform."
        case .verify: return "Checking node versions and the platform rollout."
        case .nodes:
            if let operation {
                let position = "node \(operation.completedSteps + 1) of \(operation.steps.count)"
                if let step = operation.runningSteps.first {
                    return "Updating \(step.node) (\(position))."
                }
                if let next = operation.steps.first(where: { $0.phase == .pending || $0.phase == .failed }) {
                    return "Next up is \(next.node) (\(position))."
                }
            }
        case nil: break
        }
        return "Checking the release and cluster."
    }

    /// The release the whole cluster runs, else what the daemon runs.
    public var clusterVersion: String {
        summary.convergedVersion ?? installed.platformVersion ?? installed.version
    }

    /// How many nodes run the cluster's release on their host agent.
    public var nodesOnClusterVersion: Int {
        nodes.count { $0.agentVersion == clusterVersion }
    }

    /// The Kubernetes version most nodes run.
    public var commonKubernetesVersion: String? {
        UpdateStatus.commonVersion(nodes.map(\.k3sVersion))
    }

    /// Whether the latest release moves Kubernetes.
    public var latestChangesKubernetes: Bool {
        guard let pin = latest?.k3s, let current = commonKubernetesVersion else { return false }
        return pin != current
    }

    /// An update can start (or be finished, or retried) from here.
    public var canAct: Bool {
        managed && (manageable || summary.action == .retry) && summary.action != .none
    }

    /// The version most values report, or nil when none reported one.
    public static func commonVersion(_ values: [String?]) -> String? {
        var counts: [String: Int] = [:]
        for value in values.compactMap(\.self) { counts[value, default: 0] += 1 }
        return counts.max { a, b in a.value != b.value ? a.value < b.value : a.key > b.key }?.key
    }

    /// One line for a component across nodes: the version when they agree,
    /// "2 on vA · 1 on vB" when they do not, plus how many never reported.
    public static func tally(_ values: [String?]) -> String {
        var counts: [String: Int] = [:]
        var missing = 0
        for value in values {
            if let value { counts[value, default: 0] += 1 } else { missing += 1 }
        }
        if counts.isEmpty { return "not reported" }
        var parts = counts
            .sorted { a, b in a.value != b.value ? a.value > b.value : a.key < b.key }
            .map { counts.count == 1 ? $0.key : "\($0.value) on \($0.key)" }
        if missing > 0 { parts.append("\(missing) not reported") }
        return parts.joined(separator: " · ")
    }
}
