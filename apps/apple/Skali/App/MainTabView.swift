import SkaliKit
import SwiftUI
import UIKit

enum AppTab: Hashable {
    case projects, settings, search
    /// A pinned project's own sidebar entry, by project id.
    case pinned(String)
    /// A recent project's sidebar entry, by project id.
    case recent(String)

    init?(argument: String) {
        switch argument {
        case "projects": self = .projects
        case "settings": self = .settings
        case "search": self = .search
        default: return nil
        }
    }
}

/// The app's shell: Projects, then Settings for instance admins or the
/// account for members (the Settings root is cluster administration, which
/// members cannot open), and search as its own tab. On iPad the tabs
/// become a sidebar, as in Music, with search on top and the pinned and
/// recent projects under the tabs.
struct MainTabView: View {
    @Environment(AppModel.self) private var model
    @Environment(ClusterSession.self) private var session

    var body: some View {
        @Bindable var model = model
        TabView(selection: $model.selectedTab) {
            // First, so the sidebar shows it on top; the tab bar keeps the
            // search role on its trailing end wherever it is declared.
            Tab(value: .search, role: .search) {
                ResizeAnimating {
                    NavigationStack {
                        SearchView()
                    }
                }
            }
            Tab("Projects", systemImage: "square.grid.2x2", value: .projects) {
                ResizeAnimating {
                    NavigationStack(path: $model.projectsPath) {
                        ProjectsView()
                    }
                }
            }
            if session.user.isAdmin {
                Tab("Settings", systemImage: "slider.horizontal.3", value: .settings) {
                    ResizeAnimating {
                        NavigationStack(path: $model.settingsPath) {
                            SettingsView()
                        }
                    }
                }
            } else {
                Tab("Account", systemImage: "person.crop.circle", value: .settings) {
                    ResizeAnimating {
                        NavigationStack {
                            AccountView()
                        }
                    }
                }
            }
            // Quick links for the iPad sidebar only. The sections and their
            // tabs both stay out of the tab bar: a section left in it shows
            // as one item that opens its first project. An iPhone has no
            // sidebar and puts every tab in its bar, whatever the tab's
            // placement, so it leaves them out; its list shows the pins on
            // top and its search the recent projects.
            if Self.hasSidebar {
                if !session.pinnedProjects.isEmpty {
                    TabSection("Pinned") {
                        ForEach(session.pinnedProjects) { project in
                            Tab(project.label, systemImage: "folder", value: AppTab.pinned(project.id)) {
                                ResizeAnimating {
                                    NavigationStack {
                                        ProjectDetailView(project: project)
                                    }
                                }
                            }
                            .tabPlacement(.sidebarOnly)
                        }
                    }
                    .tabPlacement(.sidebarOnly)
                }
                if !session.recentProjects.isEmpty {
                    TabSection("Recent") {
                        ForEach(session.recentProjects) { project in
                            Tab(project.label, systemImage: "folder", value: AppTab.recent(project.id)) {
                                ResizeAnimating {
                                    NavigationStack {
                                        ProjectDetailView(project: project, countsAsVisit: false)
                                    }
                                }
                            }
                            .tabPlacement(.sidebarOnly)
                        }
                    }
                    .tabPlacement(.sidebarOnly)
                }
            }
        }
        .tabViewStyle(.sidebarAdaptable)
        .sheetsFollowWindow()
        .tabBarMinimizeBehavior(.onScrollDown)
        // The sidebar lists its projects before the Projects tab is opened.
        .task {
            let wantsList = !session.pinnedProjectIDs.isEmpty || !session.recentProjectIDs.isEmpty
                || AppTab.initialPins != nil || AppTab.initialRecents != nil
            if wantsList, session.projects == nil {
                await session.loadProjects()
            }
            applyInitialProjects()
        }
        .onChange(of: session.pinnedProjectIDs, initial: true) { keepSelection() }
        .onChange(of: session.recentProjectIDs) { keepSelection() }
    }

    /// Follows the open project when its sidebar entry moves: pinned from
    /// Recent, or unpinned while still among the recent projects. An entry
    /// that is gone altogether (pruned, or pushed out of the recent five)
    /// leaves the list.
    private func keepSelection() {
        let recent = session.recentProjects.map(\.id)
        switch model.selectedTab {
        case .pinned(let id) where !session.pinnedProjectIDs.contains(id):
            model.selectedTab = recent.contains(id) ? .recent(id) : .projects
        case .recent(let id) where !recent.contains(id):
            model.selectedTab = session.pinnedProjectIDs.contains(id) ? .pinned(id) : .projects
        default:
            break
        }
    }

    /// The pins and recent projects a debug launch asked for, set once per
    /// launch.
    private func applyInitialProjects() {
        guard !Self.appliedInitialProjects, let projects = session.projects else { return }
        Self.appliedInitialProjects = true
        func named(_ name: String) -> Project? { projects.first { $0.name == name } }
        for project in (AppTab.initialRecents ?? []).reversed().compactMap(named) { session.noteOpened(project) }
        for project in (AppTab.initialPins ?? []).compactMap(named) { session.setPinned(true, project) }
    }

    private static var appliedInitialProjects = false

    private static let hasSidebar = UIDevice.current.userInterfaceIdiom == .pad
}

extension AppTab {
    /// Debug builds open the tab named by `-SkaliTab <tab>` (screenshots, UI work).
    static var initial: AppTab {
        #if DEBUG
        UserDefaults.standard.string(forKey: "SkaliTab").flatMap(AppTab.init(argument:)) ?? .projects
        #else
        .projects
        #endif
    }

    /// Debug builds pin the projects named by `-SkaliPinned <name,name>`
    /// once the list has loaded (screenshots of the sidebar).
    static var initialPins: [String]? {
        #if DEBUG
        UserDefaults.standard.string(forKey: "SkaliPinned")?.split(separator: ",").map(String.init)
        #else
        nil
        #endif
    }

    /// Debug builds mark the projects named by `-SkaliRecent <name,name>`
    /// as opened lately, the first latest, once the list has loaded.
    static var initialRecents: [String]? {
        #if DEBUG
        UserDefaults.standard.string(forKey: "SkaliRecent")?.split(separator: ",").map(String.init)
        #else
        nil
        #endif
    }

    /// Debug builds open the project named by `-SkaliProject <name>` once
    /// the list has loaded.
    static var initialProject: String? {
        #if DEBUG
        UserDefaults.standard.string(forKey: "SkaliProject")
        #else
        nil
        #endif
    }

    /// Debug builds go on to the project page named by
    /// `-SkaliProjectRoute <page>`: `deployments`, `backups`, or a service
    /// as `application:<key>`, `database:<key>` or `bucket:<key>`.
    static var initialProjectRoute: ProjectRoute? {
        #if DEBUG
        guard let argument = UserDefaults.standard.string(forKey: "SkaliProjectRoute") else { return nil }
        switch argument {
        case "deployments": return .deployments
        case "backups": return .backups
        default:
            let parts = argument.split(separator: ":", maxSplits: 1).map(String.init)
            guard parts.count == 2, let kind = ServiceKind(rawValue: parts[0]) else { return nil }
            return .service(kind, parts[1])
        }
        #else
        nil
        #endif
    }

    /// Debug builds show the project's environment named by
    /// `-SkaliEnvironment <name>`.
    static var initialEnvironment: String? {
        #if DEBUG
        UserDefaults.standard.string(forKey: "SkaliEnvironment")
        #else
        nil
        #endif
    }

    /// Debug builds open the overview's sheet named by
    /// `-SkaliProjectSheet <sheet>`: `promote`, `redeploy`, `delete`, or
    /// `accept` for an environment an incomplete restore holds.
    static var initialProjectSheet: String? {
        #if DEBUG
        UserDefaults.standard.string(forKey: "SkaliProjectSheet")
        #else
        nil
        #endif
    }

    /// Debug builds push the Settings screen named by `-SkaliRoute <route>`.
    static var initialSettingsPath: [SettingsRoute] {
        #if DEBUG
        // `node:<name>`, `pool:<name>` and `user:<id>` push their list first.
        guard let argument = UserDefaults.standard.string(forKey: "SkaliRoute"),
              let route = SettingsRoute(argument: argument)
        else { return [] }
        switch route {
        case .node: return [.nodes, route]
        case .pool: return [.databases, route]
        case .user: return [.users, route]
        default: return [route]
        }
        #else
        []
        #endif
    }
}
