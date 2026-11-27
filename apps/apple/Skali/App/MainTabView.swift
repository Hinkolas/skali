import SkaliKit
import SwiftUI
import UIKit

enum AppTab: Hashable {
    case projects, settings, search
    /// A pinned project's own sidebar entry, by project id.
    case pinned(String)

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
/// become a sidebar, as in Music, with the pinned projects under them.
struct MainTabView: View {
    @Environment(AppModel.self) private var model
    @Environment(ClusterSession.self) private var session

    var body: some View {
        @Bindable var model = model
        TabView(selection: $model.selectedTab) {
            Tab("Projects", systemImage: "square.grid.2x2", value: .projects) {
                NavigationStack(path: $model.projectsPath) {
                    ProjectsView()
                }
            }
            if session.user.isAdmin {
                Tab("Settings", systemImage: "slider.horizontal.3", value: .settings) {
                    NavigationStack(path: $model.settingsPath) {
                        SettingsView()
                    }
                }
            } else {
                Tab("Account", systemImage: "person.crop.circle", value: .settings) {
                    NavigationStack {
                        AccountView()
                    }
                }
            }
            Tab(value: .search, role: .search) {
                NavigationStack {
                    SearchView()
                }
            }
            // Quick links for the iPad sidebar only: the tab bar keeps its
            // three tabs, and the project list shows the pins on top. An
            // iPhone has no sidebar and puts every tab in its bar, whatever
            // the tab's placement, so it leaves them out.
            if Self.hasSidebar, !session.pinnedProjects.isEmpty {
                TabSection("Pinned") {
                    ForEach(session.pinnedProjects) { project in
                        Tab(project.label, systemImage: "folder", value: AppTab.pinned(project.id)) {
                            NavigationStack {
                                ProjectDetailView(project: project)
                            }
                        }
                        .tabPlacement(.sidebarOnly)
                    }
                }
            }
        }
        .tabViewStyle(.sidebarAdaptable)
        .tabBarMinimizeBehavior(.onScrollDown)
        // The sidebar lists the pins before the Projects tab is opened.
        .task {
            if !session.pinnedProjectIDs.isEmpty || AppTab.initialPins != nil, session.projects == nil {
                await session.loadProjects()
            }
            pinInitialProjects()
        }
        // An unpinned (or pruned) project's entry is gone: show the list.
        .onChange(of: session.pinnedProjectIDs, initial: true) { _, pins in
            if case .pinned(let id) = model.selectedTab, !pins.contains(id) {
                model.selectedTab = .projects
            }
        }
    }

    /// The pins a debug launch asked for, set once per launch.
    private func pinInitialProjects() {
        guard let names = AppTab.initialPins, !Self.pinnedInitialProjects, let projects = session.projects else { return }
        Self.pinnedInitialProjects = true
        for name in names {
            if let project = projects.first(where: { $0.name == name }) { session.setPinned(true, project) }
        }
    }

    private static var pinnedInitialProjects = false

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
