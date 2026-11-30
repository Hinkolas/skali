import SkaliKit
import SwiftUI
import UIKit

/// One run as a page: its status under the title, where it stands (live
/// while it runs, the failure once it failed), who started it and when,
/// what it changed, and its work, per service the way the CLI lists a
/// deploy or as the full step tree. Steps open to their logs, builds to
/// their insights.
struct RunDetailView: View {
    let runID: String
    let model: ProjectModel

    enum Layout: String {
        case services, steps
    }

    @Environment(\.openURL) private var openURL
    @AppStorage("run.layout") private var layout: Layout = .services
    @State private var tree: RunTree?
    @State private var missing = false
    /// Read once, gone since: pruned, or a delete that took its
    /// environment's runs with it.
    @State private var gone = false
    @State private var confirmingCancel = false
    @State private var error: String?

    var body: some View {
        content
            .navigationTitle(tree.map { $0.run.kindLabel.prefix(1).uppercased() + $0.run.kindLabel.dropFirst() } ?? "Run")
            .navigationBarTitleDisplayMode(.large)
            .largeSubtitle(subtitle, dot: tree.map { RunStatusStyle.tint(status($0.run)) }, monospaced: true)
            .toolbar { menu }
            .navigationDestination(for: RunStep.self) { step in
                Group {
                    if step.isBuild {
                        BuildInsightsView(step: tree?.step(id: step.id) ?? step, runID: runID, api: model.api)
                    } else {
                        StepLogView(step: step, api: model.api)
                    }
                }
                .animatesResize()
            }
            .navigationDestination(for: ServiceProgressLink.self) { link in
                ServiceStepsView(progress: tree?.serviceProgress?.first { $0.id == link.id })
                    .animatesResize()
            }
            .task(id: runID) { await follow() }
            .alert("Could Not Cancel", isPresented: Binding { error != nil } set: { if !$0 { error = nil } }) {
                Button("OK") {}
            } message: {
                Text(error ?? "")
            }
    }

    /// "succeeded · 2d ago", "running · since 00:45"; the id until the run is
    /// read (an empty subtitle would leave the title collapsed).
    private var subtitle: String {
        guard let run = tree?.run else { return String(runID.prefix(8)) }
        if gone, run.kind == "purge" { return "succeeded · environment deleted" }
        // The progress card counts the time; the subtitle stays still.
        if isActive(run) {
            return "\(run.status) · since \(run.createdAt.formatted(date: .omitted, time: .shortened))"
        }
        return "\(status(run)) · \(compactAge(since: run.finishedAt ?? run.createdAt)) ago"
    }

    /// Always a list, so the large title has its scroll view from the
    /// first frame on; loading and a missing run lie over it.
    private var content: some View {
        List {
            if let tree {
                stateSection(tree)
                detailsSection(tree.run)
                if let deployment = tree.run.deployment {
                    ChangesSection(
                        changes: deployment.changes ?? [], values: deployment.values ?? [],
                        restarts: deployment.restarts ?? [])
                }
                workSection(tree)
            }
        }
        .overlay {
            if missing {
                ContentUnavailableView(
                    "Run Not Found", systemImage: "questionmark.circle",
                    description: Text("It may have been pruned from the history."))
            } else if tree == nil {
                ProgressView()
            }
        }
    }

    /// The status as shown: a delete that vanished succeeded, since the
    /// server concludes it before deleting the environment and its runs.
    private func status(_ run: Run) -> String {
        guard gone, run.isActive else { return run.status }
        return run.kind == "purge" ? "succeeded" : "removed"
    }

    private func isActive(_ run: Run) -> Bool {
        run.isActive && !gone
    }

    // MARK: Where it stands

    @ViewBuilder private func stateSection(_ tree: RunTree) -> some View {
        let run = tree.run
        if gone, run.isActive {
            Section {
                if run.kind == "purge" {
                    Label {
                        Text("The environment was deleted.")
                    } icon: {
                        Image(systemName: "checkmark.circle.fill")
                            .foregroundStyle(.green)
                    }
                } else {
                    Label("The run is no longer in the history.", systemImage: "questionmark.circle")
                        .foregroundStyle(.secondary)
                }
            } footer: {
                Text(run.kind == "purge"
                     ? "Its history went with it, so the steps below are as last read."
                     : "The steps below are as last read.")
            }
        } else if run.isActive {
            Section {
                RunProgressCard(tree: tree)
                if run.isCancellable {
                    Button("Cancel \(run.kindLabel.capitalized)", role: .destructive) { confirmingCancel = true }
                }
            }
        } else if run.status == "failed" {
            Section {
                Label {
                    Text(run.failure ?? "The run failed.")
                } icon: {
                    Image(systemName: "xmark.octagon.fill")
                        .foregroundStyle(.red)
                }
                if let step = Self.failedStep(tree.steps) {
                    NavigationLink(value: step) {
                        LabeledContent("Failed At") {
                            Text(step.title).lineLimit(2)
                        }
                    }
                }
            }
        } else if run.status == "succeeded", tree.deferredRoutes > 0 {
            Section {
                Label(
                    tree.deferredRoutes == 1
                        ? "A route's domain does not point here yet, so its certificate waits."
                        : "\(tree.deferredRoutes) routes' domains do not point here yet, so their certificates wait.",
                    systemImage: "exclamationmark.triangle.fill")
                    .foregroundStyle(.orange)
            } footer: {
                Text("The run succeeded with warnings. Certificates are issued once DNS points at the cluster.")
            }
        } else if run.status == "cancelled" {
            Section {
                Label("The run was cancelled.", systemImage: "slash.circle")
                    .foregroundStyle(.secondary)
            }
        }
    }

    /// The deepest failed step: where the failure happened.
    private static func failedStep(_ steps: [RunStep]) -> RunStep? {
        for step in steps where step.status == "failed" {
            return failedStep(step.children ?? []) ?? step
        }
        return nil
    }

    // MARK: Details

    private func detailsSection(_ run: Run) -> some View {
        Section {
            LabeledContent("Started By") {
                Text(run.actor == model.userID
                     ? "\(describeActor(run.actor, directory: model.directory)) (you)"
                     : describeActor(run.actor, directory: model.directory))
            }
            LabeledContent("Started") {
                Text(run.createdAt, format: .dateTime.month(.abbreviated).day().year().hour().minute())
            }
            if let started = run.startedAt, run.finishedAt != nil || !gone {
                LabeledContent("Duration") {
                    TimelineView(.periodic(from: .now, by: isActive(run) ? 1 : 3600)) { context in
                        Text(formatDuration(from: started, to: run.finishedAt ?? context.date))
                            .monospacedDigit()
                    }
                }
            }
            if let source = run.deployment?.fromEnvironment {
                LabeledContent("Promoted From") { Text(source).monospaced() }
            }
            if let revision = run.deployment?.revision {
                LabeledContent("Revision") {
                    Text(revision.replacingOccurrences(of: "sha256:", with: "").prefix(12)).monospaced()
                }
            }
            if run.bypassProtection == true {
                LabeledContent("Protection") {
                    Text("Bypassed").foregroundStyle(.orange)
                }
            }
            CopyableRow(title: "Run ID", value: run.id, shown: run.shortID)
        }
    }

    // MARK: Work

    @ViewBuilder private func workSection(_ tree: RunTree) -> some View {
        let services = tree.serviceProgress
        Section {
            if tree.steps.isEmpty {
                Label(isActive(tree.run) ? "Waiting for the reconciler to pick this up" : "No steps were recorded.",
                      systemImage: isActive(tree.run) ? "hourglass" : "list.bullet")
                    .foregroundStyle(.secondary)
            } else if let services, layout == .services {
                ForEach(services) { progress in
                    NavigationLink(value: ServiceProgressLink(id: progress.id)) {
                        ServiceProgressRow(progress: progress)
                    }
                }
            } else {
                ForEach(tree.steps.flattened(), id: \.step.id) { step, depth in
                    NavigationLink(value: step) {
                        StepRow(step: step, depth: depth)
                    }
                }
            }
        } header: {
            if services != nil, !tree.steps.isEmpty {
                Picker("Show", selection: $layout) {
                    Text("Services").tag(Layout.services)
                    Text("Steps").tag(Layout.steps)
                }
                .pickerStyle(.segmented)
                .textCase(nil)
                .padding(.bottom, 6)
            } else {
                Text("Steps")
            }
        }
    }

    // MARK: Menu

    @ToolbarContentBuilder private var menu: some ToolbarContent {
        ToolbarItem(placement: .primaryAction) {
            Menu {
                Button("Copy Run ID", systemImage: "doc.on.doc") { UIPasteboard.general.string = runID }
                Button("Open in Studio", systemImage: "safari") {
                    var url = model.studioURL("deployments")
                    url.append(queryItems: [URLQueryItem(name: "run", value: runID)])
                    openURL(url)
                }
                if let run = tree?.run, run.isCancellable, !gone {
                    Section {
                        Button("Cancel \(run.kindLabel.capitalized)", systemImage: "xmark.circle", role: .destructive) {
                            confirmingCancel = true
                        }
                    }
                }
            } label: {
                Label("More", systemImage: "ellipsis")
            }
            .confirmationDialog(
                "Cancel this \(tree?.run.kindLabel ?? "run")?", isPresented: $confirmingCancel, titleVisibility: .visible
            ) {
                Button("Cancel Run", role: .destructive) { cancel() }
                Button("Keep Running", role: .cancel) {}
            } message: {
                Text("Before promotion the run stops cleanly; after promotion the target is reverted.")
            }
        }
    }

    // MARK: Following

    /// Reads the run, then follows its stream while it is unsettled; the
    /// stream ends once the run has, and a dropped one reconnects. Runs
    /// again whenever the page comes back from a step.
    private func follow() async {
        guard !gone else { return }
        do {
            tree = try await model.api.run(id: runID)
        } catch let error as APIError where error.status == 404 {
            vanished()
            return
        } catch {}
        var delay = Duration.seconds(1)
        while !Task.isCancelled, tree?.run.isActive ?? true {
            do {
                for try await document in model.api.runUpdates(id: runID) {
                    tree = document
                    delay = .seconds(1)
                }
            } catch let error as APIError where error.status == 404 {
                vanished()
                return
            } catch {}
            guard tree?.run.isActive ?? true else { return }
            try? await Task.sleep(for: delay)
            delay = min(delay * 2, .seconds(15))
        }
    }

    /// Never there, or gone since it was read: a delete removes its own
    /// run once it concludes, and a page following it, or back from one of
    /// its steps, then reads 404 where it had the run.
    private func vanished() {
        if tree == nil {
            missing = true
        } else {
            gone = true
        }
    }

    private func cancel() {
        guard let run = tree?.run else { return }
        Task {
            do {
                try await model.cancelRun(run)
            } catch is CancellationError {
            } catch {
                self.error = error.localizedDescription
            }
        }
    }
}

/// A run in flight: the step it is on, how far along it is, and for how
/// long it has been going.
private struct RunProgressCard: View {
    let tree: RunTree

    var body: some View {
        let counts = tree.leafCounts
        VStack(alignment: .leading, spacing: 10) {
            HStack(spacing: 10) {
                ProgressView()
                    .controlSize(.small)
                Text(tree.currentStep?.title ?? "Waiting for the reconciler")
                    .font(.headline)
                    .lineLimit(2)
            }
            ProgressView(value: tree.progress)
                .tint(.orange)
            HStack {
                Text("\(counts.done) of \(counts.total) steps")
                Spacer()
                if let started = tree.run.startedAt {
                    TimelineView(.periodic(from: .now, by: 1)) { context in
                        Text(formatDuration(from: started, to: context.date))
                    }
                }
            }
            .font(.caption.monospaced())
            .foregroundStyle(.secondary)
        }
        .padding(.vertical, 4)
        .accessibilityElement(children: .combine)
    }
}

/// A value with its first block shown and the whole one copied.
private struct CopyableRow: View {
    let title: String
    let value: String
    let shown: String

    @State private var copied = false

    var body: some View {
        LabeledContent(title) {
            Button {
                UIPasteboard.general.string = value
                copied = true
            } label: {
                HStack(spacing: 6) {
                    Text(shown).monospaced()
                    Image(systemName: copied ? "checkmark" : "doc.on.doc")
                        .font(.footnote)
                        .contentTransition(.symbolEffect(.replace))
                }
            }
            .tint(.secondary)
            .sensoryFeedback(.success, trigger: copied) { _, new in new }
            .task(id: copied) {
                guard copied else { return }
                try? await Task.sleep(for: .seconds(1.5))
                copied = false
            }
            .accessibilityLabel("Copy \(title)")
        }
    }
}

/// A row of the Services view: the row's state, its kind and name, a dot
/// per step of its work, the step it is on, and how long it took.
private struct ServiceProgressRow: View {
    let progress: ServiceProgress

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 10) {
            StepStatusIcon(status: progress.status)
            VStack(alignment: .leading, spacing: 6) {
                HStack(spacing: 6) {
                    if let kind = progress.kind {
                        Image(systemName: kind.systemImage)
                            .font(.subheadline)
                            .foregroundStyle(kind.tint)
                    }
                    Text(progress.name)
                        .font(progress.service == nil ? .body : .headline)
                        .foregroundStyle(progress.service == nil ? .secondary : .primary)
                }
                StepDots(steps: progress.steps)
                if ["running", "waiting", "failed"].contains(progress.status) {
                    Text(progress.current.title)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                }
            }
            Spacer(minLength: 8)
            TimelineView(.periodic(from: .now, by: progress.finishedAt == nil ? 1 : 3600)) { context in
                Text(progress.duration(now: context.date) ?? "")
                    .font(.caption.monospaced())
                    .foregroundStyle(.secondary)
            }
        }
        .padding(.vertical, 2)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(progress.name)
        .accessibilityValue("\(progress.status), \(progress.steps.count) steps, on \(progress.current.title)")
    }
}

/// A dot per step, colored by its status.
private struct StepDots: View {
    let steps: [RunStep]

    var body: some View {
        FlowLayout(horizontalSpacing: 4, verticalSpacing: 4) {
            ForEach(steps) { step in
                Circle()
                    .fill(color(step))
                    .frame(width: 7, height: 7)
            }
        }
    }

    private func color(_ step: RunStep) -> Color {
        if step.isDeferredTLS { return .orange }
        switch step.status {
        case "succeeded": return .green
        case "failed": return .red
        case "running", "waiting": return .orange
        case "skipped", "cancelled": return Color(.tertiaryLabel)
        default: return Color(.quaternaryLabel)
        }
    }
}

/// Opens one service's work in the run.
struct ServiceProgressLink: Hashable {
    let id: String
}

/// One service's steps in a run; each opens to its log.
private struct ServiceStepsView: View {
    let progress: ServiceProgress?

    var body: some View {
        if let progress {
            List {
                Section {
                    ForEach(progress.steps) { step in
                        NavigationLink(value: step) {
                            StepRow(step: step, depth: 0)
                        }
                    }
                } footer: {
                    if let service = progress.service {
                        Text(service).monospaced()
                    } else {
                        Text("The environment's own work: validating, preparing, pruning, verifying and activating.")
                    }
                }
            }
            .navigationTitle(progress.name)
            .navigationBarTitleDisplayMode(.large)
            .largeSubtitle(
                [progress.status, progress.finishedAt == nil ? nil : progress.duration()].compactMap(\.self)
                    .joined(separator: " · "),
                dot: RunStatusStyle.tint(progress.status), monospaced: true)
        } else {
            ContentUnavailableView("No Steps", systemImage: "list.bullet")
        }
    }
}
