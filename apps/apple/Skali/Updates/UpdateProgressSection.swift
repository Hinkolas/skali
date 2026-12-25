import SkaliKit
import SwiftUI

/// An update under way (or stopped): the overall progress, the three
/// stages as a vertical stepper, and what is happening right now.
struct UpdateProgressSection: View {
    let status: UpdateStatus
    let disconnected: Bool
    /// Opens the nodes sheet, focused on a node.
    let showNode: (String?) -> Void

    var body: some View {
        let operation = status.operation
        let progress = status.summary.progress
        let failed = status.summary.state == .failed

        Section {
            VStack(alignment: .leading, spacing: 8) {
                HStack(alignment: .firstTextBaseline) {
                    Text(failed ? "Stopped · \(status.progressTitle)" : status.progressTitle)
                        .font(.headline)
                    Spacer()
                    Text("\(progress.percent)%")
                        .font(.headline.monospacedDigit())
                        .foregroundStyle(.secondary)
                        .contentTransition(.numericText(value: Double(progress.percent)))
                }
                ProgressView(value: Double(progress.percent), total: 100)
                    .tint(failed ? .red : .accentColor)
                Text("\(progress.done) of \(progress.total) steps")
                    .font(.footnote.monospacedDigit())
                    .foregroundStyle(.secondary)
            }
            .padding(.vertical, 6)
            .animation(.default, value: progress.percent)
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(failed ? "Stopped, \(status.progressTitle)" : status.progressTitle)
            .accessibilityValue("\(progress.percent) percent, \(progress.done) of \(progress.total) steps")

            StageStepper(operation: operation, current: status.currentStage, failed: failed)
                .padding(.vertical, 6)

            if failed {
                failure(operation)
            } else {
                VStack(alignment: .leading, spacing: 6) {
                    if disconnected {
                        Text("Last known activity").font(.caption).foregroundStyle(.secondary)
                    }
                    Text(status.activity).font(.subheadline)
                    if let operation {
                        if !operation.runningSteps.isEmpty, let next = operation.steps.first(where: { $0.phase == .pending }) {
                            Text("Next node · \(next.node)").font(.subheadline).foregroundStyle(.secondary)
                        }
                        Text("Last change \(operation.updatedAt, style: .relative) ago")
                            .font(.footnote).foregroundStyle(.secondary)
                    }
                }
                .padding(.vertical, 4)
                if let running = operation?.runningSteps.first {
                    Button("View Node") { showNode(running.nodeId) }
                }
            }
        } footer: {
            if !failed {
                Text("You can leave this screen. The update continues while the control plane restarts.")
            }
        }
    }

    @ViewBuilder private func failure(_ operation: UpdateOperation?) -> some View {
        let step = operation?.failedStep
        VStack(alignment: .leading, spacing: 6) {
            Label {
                if let step {
                    Text("\(Text(step.node).monospaced()) did not finish upgrading")
                } else {
                    switch status.currentStage {
                    case .verify: Text("Verification failed")
                    case .platform: Text("The platform update failed")
                    default: Text("The node update failed")
                    }
                }
            } icon: {
                Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(.red)
            }
            .font(.headline)
            Text(step?.error ?? operation?.error ?? "No error was recorded.")
                .font(.subheadline)
                .foregroundStyle(.secondary)
                .textSelection(.enabled)
        }
        .padding(.vertical, 4)
        if let step { Button("Show Node") { showNode(step.nodeId) } }
    }

}

/// Nodes, Platform, Verify: done, active, failed or still to come, joined
/// by a line like a delivery tracker.
private struct StageStepper: View {
    let operation: UpdateOperation?
    let current: UpdateStage?
    let failed: Bool

    @ScaledMetric(relativeTo: .body) private var marker: CGFloat = 28

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            ForEach(UpdateStage.allCases, id: \.self) { stage in
                let state = state(of: stage, current: current)
                HStack(alignment: .top, spacing: 14) {
                    VStack(spacing: 0) {
                        StageMarker(state: state, number: stage.rawValue + 1, size: marker)
                        if stage != UpdateStage.allCases.last {
                            Rectangle()
                                .fill(state == .done ? Color.green.opacity(0.5) : Color.secondary.opacity(0.25))
                                .frame(width: 2)
                                .frame(minHeight: 14, maxHeight: .infinity)
                        }
                    }
                    VStack(alignment: .leading, spacing: 2) {
                        Text(stage.title)
                            .font(.body.weight(state == .upcoming ? .regular : .semibold))
                            .foregroundStyle(state == .upcoming ? .secondary : .primary)
                        Text(subtitle(stage))
                            .font(.subheadline)
                            .foregroundStyle(.secondary)
                    }
                    .padding(.top, (marker - 20) / 2)
                    .padding(.bottom, stage == UpdateStage.allCases.last ? 0 : 14)
                }
                .accessibilityElement(children: .combine)
                .accessibilityValue(state.accessibilityLabel)
            }
        }
    }

    private func state(of stage: UpdateStage, current: UpdateStage?) -> StageMarker.State {
        guard let current else { return .done }
        if stage < current { return .done }
        if stage == current { return failed ? .failed : .active }
        return .upcoming
    }

    private func subtitle(_ stage: UpdateStage) -> String {
        switch stage {
        case .nodes:
            let steps = operation?.steps ?? []
            return "\(operation?.completedSteps ?? 0) of \(steps.count) upgraded, controllers first"
        case .platform: return "skalid and the Studio"
        case .verify: return "Cluster health and versions"
        }
    }
}

private struct StageMarker: View {
    enum State {
        case done, active, failed, upcoming

        var accessibilityLabel: String {
            switch self {
            case .done: "Done"
            case .active: "In progress"
            case .failed: "Stopped"
            case .upcoming: "Not started"
            }
        }
    }

    let state: State
    let number: Int
    let size: CGFloat

    var body: some View {
        ZStack {
            Circle().fill(background)
            switch state {
            case .done:
                Image(systemName: "checkmark").font(.system(size: size * 0.42, weight: .bold)).foregroundStyle(.green)
            case .active:
                ProgressView().controlSize(.small).tint(.accentColor)
            case .failed:
                Image(systemName: "exclamationmark").font(.system(size: size * 0.46, weight: .bold)).foregroundStyle(.red)
            case .upcoming:
                Text("\(number)").font(.system(size: size * 0.44, weight: .semibold).monospacedDigit()).foregroundStyle(.secondary)
            }
        }
        .frame(width: size, height: size)
    }

    private var background: Color {
        switch state {
        case .done: .green.opacity(0.16)
        case .active: .accentColor.opacity(0.18)
        case .failed: .red.opacity(0.16)
        case .upcoming: Color.secondary.opacity(0.14)
        }
    }
}

extension UpdateStage {
    var title: String {
        switch self {
        case .nodes: "Nodes"
        case .platform: "Platform"
        case .verify: "Verify"
        }
    }
}
