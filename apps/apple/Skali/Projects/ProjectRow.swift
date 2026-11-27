import SkaliKit
import SwiftUI

/// One project in a list. In a narrow list (iPhone): name and environment
/// on the first line, the service kinds, count and last activity under it,
/// health on the right, sized like the system's two-line list rows (Mail,
/// Files). In a wider one (the iPhone Duo's inner display, iPad): columns
/// that line up from row to row, as the Studio's project table has them,
/// without its header.
struct ProjectRow: View {
    let project: Project

    @Environment(\.projectRowWidth) private var width

    var body: some View {
        switch width {
        case .compact: compact
        case .medium: WideProjectRow(project: project, stacked: true)
        case .wide: WideProjectRow(project: project, stacked: false)
        }
    }

    private var compact: some View {
        HStack(spacing: 12) {
            VStack(alignment: .leading, spacing: 5) {
                HStack(spacing: 6) {
                    Text(project.label)
                        .font(.headline)
                        .lineLimit(1)
                        .truncationMode(.tail)
                    environments
                }
                details
            }
            Spacer(minLength: 0)
            if project.deletingAt != nil {
                ProgressView()
                    .accessibilityLabel("Deleting")
            } else if project.summary != nil {
                HealthDot(health: project.worstHealth)
            }
        }
        .padding(.vertical, 2)
        .accessibilityElement(children: .combine)
    }

    @ViewBuilder private var environments: some View {
        let rollup = project.environmentRollup
        if project.deletingAt != nil {
            TagChip(text: "deleting")
        } else if let first = rollup.first {
            TagChip(text: first.name)
            if rollup.count > 1 {
                TagChip(text: "+\(rollup.count - 1)")
                    .accessibilityLabel("and \(rollup.count - 1) more")
            }
        }
    }

    private var details: some View {
        HStack(spacing: 4) {
            ServiceKindBadges(project: project)
            Text(detailLine)
                .font(.caption.monospaced())
                .foregroundStyle(.secondary)
                .lineLimit(1)
                .padding(.leading, 3)
        }
    }

    private var detailLine: String {
        let age = compactAge(since: project.lastActivity)
        guard project.summary != nil else { return age }
        switch project.serviceCount {
        case 0: return "no services · \(age)"
        case 1: return "1 service · \(age)"
        case let count: return "\(count) services · \(age)"
        }
    }
}

/// The wide row's columns: project, environments, services, health and
/// last activity. The trailing three are as wide as their longest content
/// ("×3" on every kind, "Progressing", "59m ago"); the project and its
/// environments share the rest, as the Studio's 1.6fr and 1.4fr do.
/// `stacked` puts the environments under the name instead, for a list too
/// narrow to give them a column of their own.
private struct WideProjectRow: View {
    let project: Project
    let stacked: Bool

    @ScaledMetric(relativeTo: .caption) private var servicesWidth: CGFloat = 150
    @ScaledMetric(relativeTo: .subheadline) private var healthWidth: CGFloat = 112
    @ScaledMetric(relativeTo: .subheadline) private var updatedWidth: CGFloat = 72

    var body: some View {
        RowColumns(columns: columns, spacing: 16) {
            if stacked {
                VStack(alignment: .leading, spacing: 6) {
                    name
                    environments
                }
            } else {
                name
                environments
            }
            services
            health
            Text("\(compactAge(since: project.lastActivity)) ago")
                .font(.subheadline.monospaced())
                .foregroundStyle(.secondary)
                .lineLimit(1)
        }
        .padding(.vertical, stacked ? 4 : 9)
        .accessibilityElement(children: .combine)
    }

    private var columns: [RowColumns.Column] {
        let trailing: [RowColumns.Column] = [.fixed(servicesWidth), .fixed(healthWidth), .fixed(updatedWidth)]
        return (stacked ? [.flexible(1)] : [.flexible(1.6), .flexible(1.4)]) + trailing
    }

    private var name: some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            Text(project.label)
                .font(.headline)
                .lineLimit(1)
                .layoutPriority(1)
            if project.label != project.name {
                Text(project.name)
                    .font(.caption.monospaced())
                    .foregroundStyle(.tertiary)
                    .lineLimit(1)
            }
        }
    }

    @ViewBuilder private var environments: some View {
        let rollup = project.environmentRollup
        HStack(spacing: 6) {
            if project.deletingAt != nil {
                TagChip(text: "deleting", tint: .orange)
            } else if let first = rollup.first {
                // The first name gives way before the pills after it.
                TagChip(text: first.name, truncates: true)
                if first.isHighPriority {
                    TagChip(text: "high", tint: .orange)
                        .accessibilityLabel("high priority")
                }
                if rollup.count > 1 {
                    TagChip(text: "+\(rollup.count - 1)")
                        .accessibilityLabel("and \(rollup.count - 1) more")
                }
            } else if project.summary != nil {
                Text("no environments")
                    .font(.caption.monospaced())
                    .foregroundStyle(.tertiary)
            }
        }
    }

    @ViewBuilder private var services: some View {
        if project.summary != nil, project.serviceCount == 0 {
            Text("no services yet")
                .font(.caption.monospaced())
                .foregroundStyle(.tertiary)
                .lineLimit(1)
        } else {
            HStack(spacing: 4) { ServiceKindBadges(project: project) }
        }
    }

    @ViewBuilder private var health: some View {
        if project.deletingAt != nil {
            HStack(spacing: 7) {
                ProgressView()
                    .controlSize(.small)
                Text("Deleting")
                    .foregroundStyle(.secondary)
            }
            .font(.subheadline)
        } else if project.summary != nil {
            let health = project.worstHealth
            HStack(spacing: 5) {
                HealthDot(health: health)
                    .accessibilityHidden(true)
                Text(health.label)
                    .foregroundStyle(health.tint)
                    .lineLimit(1)
            }
            .font(.subheadline)
        }
    }
}

/// A badge per service kind the project has, in the platform's order.
private struct ServiceKindBadges: View {
    let project: Project

    var body: some View {
        if let counts = project.summary?.serviceCounts {
            ForEach(ServiceKind.allCases, id: \.self) { kind in
                let count = counts.count(of: kind)
                if count > 0 {
                    ServiceKindBadge(kind: kind, count: count)
                }
            }
        }
    }
}

/// Lays a row out in columns that line up across rows: fixed columns take
/// their width, flexible ones share what is left by weight. Every column
/// gets its width whatever its content, which is what keeps the rows of a
/// list aligned without a grid around them.
private struct RowColumns: Layout {
    enum Column {
        case fixed(CGFloat)
        case flexible(CGFloat)
    }

    let columns: [Column]
    let spacing: CGFloat

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let width = proposal.width ?? idealWidth(subviews)
        let widths = columnWidths(in: width)
        let height = zip(subviews, widths)
            .map { $0.sizeThatFits(ProposedViewSize(width: $1, height: nil)).height }
            .max() ?? 0
        return CGSize(width: width, height: height)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        var x = bounds.minX
        for (subview, width) in zip(subviews, columnWidths(in: bounds.width)) {
            subview.place(
                at: CGPoint(x: x, y: bounds.midY), anchor: .leading,
                proposal: ProposedViewSize(width: width, height: nil))
            x += width + spacing
        }
    }

    private func columnWidths(in width: CGFloat) -> [CGFloat] {
        let gaps = spacing * CGFloat(max(columns.count - 1, 0))
        var fixed: CGFloat = 0
        var weights: CGFloat = 0
        for column in columns {
            switch column {
            case .fixed(let width): fixed += width
            case .flexible(let weight): weights += weight
            }
        }
        let flexible = max(width - fixed - gaps, 0)
        return columns.map { column in
            switch column {
            case .fixed(let width): width
            case .flexible(let weight): weights > 0 ? flexible * weight / weights : 0
            }
        }
    }

    private func idealWidth(_ subviews: Subviews) -> CGFloat {
        let gaps = spacing * CGFloat(max(columns.count - 1, 0))
        return zip(columns, subviews).reduce(gaps) { total, pair in
            switch pair.0 {
            case .fixed(let width): total + width
            case .flexible: total + pair.1.sizeThatFits(.unspecified).width
            }
        }
    }
}

// MARK: Wide lists

/// How much room a list gives its project rows.
nonisolated enum ProjectRowWidth: Equatable, Sendable {
    /// Two lines, health on the right (iPhone).
    case compact
    /// Columns, the environments under the name (the iPhone Duo's inner
    /// display upright, iPad beside another app).
    case medium
    /// A column each, as the Studio's table (iPad, Duo turned sideways).
    case wide

    /// The list widths are about where the columns' text starts to
    /// truncate, once the list's margins and the chevron are taken off.
    init(listWidth: CGFloat) {
        self = switch listWidth {
        case 720...: .wide
        case 600...: .medium
        default: .compact
        }
    }
}

extension EnvironmentValues {
    @Entry var projectRowWidth = ProjectRowWidth.compact
}

extension View {
    /// Lays the project rows inside out as columns once the list is wide
    /// enough for them. Accessibility text sizes keep the two-line rows,
    /// which wrap where columns cannot.
    func projectRowsFollowWidth() -> some View {
        modifier(ProjectRowsWidth())
    }
}

private struct ProjectRowsWidth: ViewModifier {
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @Environment(\.windowResizes) private var windowResizes
    @State private var width = ProjectRowWidth.compact
    @State private var measured = false

    func body(content: Content) -> some View {
        content
            .onGeometryChange(for: ProjectRowWidth.self) { ProjectRowWidth(listWidth: $0.size.width) } action: { new in
                // The first measurement sets the rows as the list appears.
                // Later ones come from the list resizing. Inside a window
                // that keeps its size (the iPad sidebar shown or hidden),
                // the rows ease into their new layout with the list. With
                // the window (the iPhone Duo folded or unfolded, rotation),
                // they take it at once, as the display they move to
                // would have shown them.
                let eases = measured && windowResizes?.resizedRecently() != true
                measured = true
                if eases {
                    withAnimation(.smooth(duration: 0.35)) { width = new }
                } else {
                    width = new
                }
            }
            .environment(\.projectRowWidth, dynamicTypeSize.isAccessibilitySize ? .compact : width)
    }
}

// MARK: Links and pins

/// A project row that opens the project, with the pin in its context menu
/// and behind a leading swipe, where Notes keeps it.
struct ProjectLink: View {
    let project: Project

    var body: some View {
        NavigationLink(value: project) {
            ProjectRow(project: project)
        }
        .contextMenu {
            ProjectPinButton(project: project)
        }
        .swipeActions(edge: .leading) {
            ProjectPinButton(project: project, short: true)
                .tint(.orange)
        }
    }
}

/// Pins a project to the top of the list and the iPad sidebar, or unpins it.
struct ProjectPinButton: View {
    let project: Project
    /// "Pin" rather than "Pin Project", for a swipe action.
    var short = false

    @Environment(ClusterSession.self) private var session

    var body: some View {
        let pinned = session.isPinned(project)
        Button {
            withAnimation { session.setPinned(!pinned, project) }
        } label: {
            Label(
                pinned ? (short ? "Unpin" : "Unpin Project") : (short ? "Pin" : "Pin Project"),
                systemImage: pinned ? "pin.slash" : "pin")
        }
    }
}

#Preview(traits: .sizeThatFitsLayout) {
    List(DemoCluster.projects.prefix(4)) { ProjectRow(project: $0) }
}

#Preview("Wide", traits: .fixedLayout(width: 1000, height: 400)) {
    List(DemoCluster.projects.prefix(5)) { ProjectRow(project: $0) }
        .projectRowsFollowWidth()
}
