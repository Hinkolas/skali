import Foundation
import Observation
import SkaliKit

/// The data the app shows for the selected cluster, loaded on demand and
/// kept while the account stays selected.
@Observable
final class ClusterSession {
    let account: ClusterAccount
    let api: any ClusterAPI

    private(set) var user: User
    private(set) var meta: SystemMeta?

    private(set) var projects: [Project]?
    private(set) var projectsError: String?

    private(set) var system = SystemOverview()
    /// The last update poll failed (the control plane restarts mid-update);
    /// the last document stays on screen.
    private(set) var updatesDisconnected = false
    @ObservationIgnored private var updateRead = 0

    /// The Backups screen's state: the summary, or what stands in for it.
    private(set) var backups: BackupsState = .unknown

    /// Every account on the cluster (admins only), oldest first.
    private(set) var users: [User]?

    /// The newest usage sample per pool name.
    private(set) var poolUsage: [String: DatabasePoolMetrics.Current] = [:]
    /// Each opened pool's instances, databases and incidents, by name.
    private(set) var poolDetails: [String: DatabasePoolDetail] = [:]

    /// Every bucket on the object store with its usage; nil until read,
    /// or when the master did not answer.
    private(set) var objectStoreBuckets: ObjectStoreBuckets?

    /// Current CPU, memory and disk per node name.
    private(set) var nodeUsage: [String: NodeUsage] = [:]

    /// The account's sessions on this cluster, newest first.
    private(set) var sessions: [Session]?
    private(set) var sessionsError: String?

    /// The environment last shown per project id, so going back and
    /// opening the project again shows the same one.
    var environmentChoices: [String: String] = [:]

    /// The projects pinned to the top of the list and to the iPad
    /// sidebar, by id, in the order they were pinned. Kept per account on
    /// this device; demo sessions keep them in memory only.
    private(set) var pinnedProjectIDs: [String] {
        didSet { pinDefaults?.set(pinnedProjectIDs, forKey: Self.pinKey(for: account.id)) }
    }
    /// The projects opened lately, by id, the latest first. Kept like the
    /// pins, and longer than the sidebar shows, so unpinning one or
    /// losing one to a deletion still leaves enough.
    private(set) var recentProjectIDs: [String] {
        didSet { pinDefaults?.set(recentProjectIDs, forKey: Self.recentKey(for: account.id)) }
    }
    private let pinDefaults: UserDefaults?

    /// Every account's name by id, for the actors of runs; read once.
    private(set) var directory: [String: DirectoryUser] = [:]
    private var directoryLoaded = false

    private let reauthenticate: () async throws -> Void
    private let onUnauthorized: () -> Void

    init(
        account: ClusterAccount, api: any ClusterAPI,
        reauthenticate: @escaping () async throws -> Void,
        onUnauthorized: @escaping () -> Void,
        pinDefaults: UserDefaults? = nil
    ) {
        self.account = account
        self.api = api
        self.user = account.user
        self.pinDefaults = pinDefaults
        self.pinnedProjectIDs = pinDefaults?.stringArray(forKey: Self.pinKey(for: account.id)) ?? []
        self.recentProjectIDs = pinDefaults?.stringArray(forKey: Self.recentKey(for: account.id)) ?? []
        self.reauthenticate = reauthenticate
        self.onUnauthorized = onUnauthorized
    }

    // MARK: Loading

    func loadProjects() async {
        async let meta = try? api.systemMeta()
        async let session = try? api.currentSession()
        do {
            let loaded = try await api.projects()
            projects = loaded
            projectsError = nil
            prunePins(keeping: loaded)
        } catch {
            if handleUnauthorized(error) { return }
            projectsError = error.localizedDescription
        }
        if let meta = await meta { self.meta = meta }
        if let session = await session { user = session.user }
    }

    /// The admin overview behind the Settings rows. Every part degrades on
    /// its own: a failed read shows as unavailable, not as an error page.
    func loadSystem() async {
        async let meta = try? api.systemMeta()
        guard user.isAdmin else {
            if let meta = await meta { self.meta = meta }
            return
        }
        async let nodes = try? api.nodes()
        async let users = try? api.users()
        async let pools = try? api.databasePools()
        async let updates: Void = refreshUpdates()
        async let backup = Result { try await api.backupTarget() }
        async let objectStore = Result { try await api.objectStore() }
        let target: SystemOverview.Backup = switch await backup {
        case .success(let target?): .set(target)
        case .success(nil): .none
        case .failure: .unavailable
        }
        system.nodes = await nodes
        system.pools = await pools
        system.backup = target
        await updates
        if let users = await users { self.users = users }
        if let meta = await meta { self.meta = meta }
        // The object store reads the master live, by far the slowest of
        // these: the other rows do not wait for it.
        system.objectStore = SystemOverview.ObjectStorage(await objectStore)
    }

    /// The account screen: the user (2FA state can change elsewhere) and
    /// the session list.
    func loadAccount() async {
        async let current = try? api.currentSession()
        do {
            sessions = try await api.sessions()
            sessionsError = nil
        } catch {
            if handleUnauthorized(error) { return }
            sessionsError = error.localizedDescription
        }
        if let current = await current { user = current.user }
    }

    /// The nodes screens: the nodes, their current usage (the newest
    /// bucket of the shortest window) and disk, and the update document,
    /// which carries each node's host agent version.
    func loadNodes() async {
        async let nodes = try? api.nodes()
        async let metrics = try? api.nodeMetrics(window: .hour)
        async let storage = try? api.nodeStorage()
        async let updates: Void = refreshUpdates()
        if let nodes = await nodes { system.nodes = nodes }
        let metricsValue = await metrics
        let storageValue = await storage
        if metricsValue != nil || storageValue != nil {
            nodeUsage = NodeUsage.byNode(metrics: metricsValue, storage: storageValue)
        }
        await updates
    }

    /// The pools and their newest usage sample (one metrics read per pool;
    /// a cluster runs a handful).
    func loadPools() async {
        do {
            let pools = try await api.databasePools()
            system.pools = pools
            let api = self.api
            let samples = await withTaskGroup(of: (String, DatabasePoolMetrics.Current?).self) { group in
                for pool in pools {
                    group.addTask { (pool.name, try? await api.databasePoolMetrics(name: pool.name, window: .hour).current) }
                }
                var samples: [String: DatabasePoolMetrics.Current] = [:]
                for await (name, current) in group { samples[name] = current }
                return samples
            }
            poolUsage = samples
        } catch {
            _ = handleUnauthorized(error)
        }
    }

    /// One pool with its instances and databases.
    func loadPool(_ name: String) async {
        async let detail = try? api.databasePool(name: name)
        async let metrics = try? api.databasePoolMetrics(name: name, window: .hour)
        if let detail = await detail { poolDetails[name] = detail }
        if let current = await metrics?.current { poolUsage[name] = current }
    }

    /// The object store and its buckets. A failed read keeps what is on
    /// screen; the store's absence is remembered.
    func loadObjectStorage() async {
        async let buckets = try? api.objectStoreBuckets()
        do {
            system.objectStore = SystemOverview.ObjectStorage(.success(try await api.objectStore()))
        } catch is CancellationError {
        } catch {
            if handleUnauthorized(error) { return }
            if case .unknown = system.objectStore { system.objectStore = .unavailable }
        }
        if let buckets = await buckets { objectStoreBuckets = buckets }
    }

    /// Sets the volume size limit; nil returns it to the default. The
    /// masters restart to apply it.
    func saveVolumeSize(_ megabytes: Int?) async throws {
        let store = try await gated {
            try await self.api.saveObjectStorageSettings(.init(volumeSizeLimitMb: megabytes))
        }
        system.objectStore = .set(store)
    }

    /// Every three seconds while an update runs (the control plane restarts
    /// along the way), once a minute otherwise; only while on screen.
    func pollUpdates() async {
        while !Task.isCancelled {
            let running = system.updates?.summary.state == .updating
            try? await Task.sleep(for: .seconds(running || updatesDisconnected ? 3 : 60))
            guard !Task.isCancelled else { return }
            await refreshUpdates()
        }
    }

    /// Re-reads the update document, keeping the last one when the cluster
    /// does not answer.
    func refreshUpdates() async {
        updateRead += 1
        let request = updateRead
        do {
            let status = try await api.updateStatus()
            guard request == updateRead, !Task.isCancelled else { return }
            system.updates = status
            updatesDisconnected = false
        } catch is CancellationError {
        } catch {
            guard request == updateRead, !Task.isCancelled else { return }
            if handleUnauthorized(error) { return }
            updatesDisconnected = true
        }
    }

    /// The target's summary; without one (no target, API-only mode, an
    /// older daemon), the stored target alone, or that there is none.
    func loadBackups() async {
        do {
            if let summary = try await api.backupSummary() {
                backups = .summary(summary)
                system.backup = .set(summary.target)
            } else if let target = try await api.backupTarget() {
                backups = .targetOnly(target)
                system.backup = .set(target)
            } else {
                backups = .notConfigured
                system.backup = .none
            }
        } catch is CancellationError {
        } catch {
            if handleUnauthorized(error) { return }
            if case .unknown = backups { backups = .failed(error.localizedDescription) }
        }
    }

    func saveBackupTarget(_ input: BackupTargetInput) async throws {
        let target = try await gated { try await self.api.saveBackupTarget(input) }
        system.backup = .set(target)
        await loadBackups()
    }

    /// Snapshots already in the bucket stay where they are.
    func removeBackupTarget() async throws {
        try await gated { try await self.api.removeBackupTarget() }
        backups = .notConfigured
        system.backup = .none
    }

    /// The user directory, once per session; a failed read leaves ids
    /// unresolved and is tried again next time.
    func loadDirectory() async {
        guard !directoryLoaded else { return }
        guard let users = try? await api.userDirectory() else { return }
        directory = Dictionary(users.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        directoryLoaded = true
    }

    func loadUsers() async {
        do {
            users = try await api.users()
        } catch {
            _ = handleUnauthorized(error)
        }
    }

    // MARK: Pins and recents

    /// The pinned projects the list has, in pin order.
    var pinnedProjects: [Project] {
        guard let projects else { return [] }
        return pinnedProjectIDs.compactMap { id in projects.first { $0.id == id } }
    }

    func isPinned(_ project: Project) -> Bool {
        pinnedProjectIDs.contains(project.id)
    }

    func setPinned(_ pinned: Bool, _ project: Project) {
        if pinned {
            guard !isPinned(project) else { return }
            pinnedProjectIDs.append(project.id)
        } else {
            pinnedProjectIDs.removeAll { $0 == project.id }
        }
    }

    /// The projects opened lately that are not pinned, the latest first:
    /// the pins already have their own place.
    var recentProjects: [Project] {
        guard let projects else { return [] }
        let recent = recentProjectIDs.filter { !pinnedProjectIDs.contains($0) }
        return Array(recent.compactMap { id in projects.first { $0.id == id } }.prefix(Self.recentShown))
    }

    /// Notes that the project was opened: it leads the recent projects.
    func noteOpened(_ project: Project) {
        guard recentProjectIDs.first != project.id else { return }
        var ids = recentProjectIDs.filter { $0 != project.id }
        ids.insert(project.id, at: 0)
        recentProjectIDs = Array(ids.prefix(Self.recentKept))
    }

    /// How many recent projects the sidebar and search show, and how many
    /// are remembered.
    static let recentShown = 5
    private static let recentKept = 20

    /// Forgets the pins and recents of projects that are gone (deleted, or
    /// no longer visible to the account) once a list has been read.
    private func prunePins(keeping projects: [Project]) {
        let ids = Set(projects.map(\.id))
        let pins = pinnedProjectIDs.filter(ids.contains)
        if pins != pinnedProjectIDs { pinnedProjectIDs = pins }
        let recents = recentProjectIDs.filter(ids.contains)
        if recents != recentProjectIDs { recentProjectIDs = recents }
    }

    static func pinKey(for account: ClusterAccount.ID) -> String {
        "projects.pinned.\(account.uuidString)"
    }

    static func recentKey(for account: ClusterAccount.ID) -> String {
        "projects.recent.\(account.uuidString)"
    }

    // MARK: Changes

    func createUser(_ new: NewUser) async throws -> User {
        let user = try await gated { try await self.api.createUser(new) }
        users?.append(user)
        return user
    }

    func updateUser(id: String, _ patch: UserPatch) async throws {
        let user = try await gated { try await self.api.updateUser(id: id, patch) }
        if let index = users?.firstIndex(where: { $0.id == id }) { users?[index] = user }
        if user.id == self.user.id { self.user = user }
    }

    func deleteUser(id: String) async throws {
        try await gated { try await self.api.deleteUser(id: id) }
        users?.removeAll { $0.id == id }
    }

    /// Signs the user out everywhere.
    func resetPassword(userID: String, newPassword: String) async throws {
        try await gated { try await self.api.resetPassword(userID: userID, newPassword: newPassword) }
    }

    // A read started before the mutation must not replace the new status.
    private func acceptUpdate(_ status: UpdateStatus) {
        updateRead += 1
        system.updates = status
        updatesDisconnected = false
    }

    func scanForUpdates() async throws {
        acceptUpdate(try await gated { try await self.api.scanForUpdates() })
    }

    /// Starts (or finishes) the update to the summary's target release.
    func applyUpdate(version: String, approval: String?) async throws {
        acceptUpdate(try await gated { try await self.api.applyUpdate(version: version, approval: approval) })
    }

    func resumeUpdate(approval: String? = nil) async throws {
        acceptUpdate(try await gated { try await self.api.resumeUpdate(approval: approval) })
    }

    func saveUpdateSettings(_ settings: UpdateSettings) async throws {
        acceptUpdate(try await gated { try await self.api.saveUpdateSettings(settings) })
    }

    /// Signs another session out; revoking is never sudo-gated.
    func revoke(_ session: Session) async throws {
        try await gated { try await self.api.revokeSession(id: session.id) }
        sessions?.removeAll { $0.id == session.id }
    }

    /// The daemon signs every other session out, so the list is re-read.
    func changePassword(current: String, new: String) async throws {
        try await gated { try await self.api.changePassword(current: current, new: new) }
        await loadAccount()
    }

    func enableTwoFactor() async throws -> TwoFactorEnrollment {
        try await gated { try await self.api.enableTwoFactor() }
    }

    func confirmTwoFactor(code: String) async throws {
        try await gated { try await self.api.confirmTwoFactor(code: code) }
        await loadAccount()
    }

    func disableTwoFactor() async throws {
        try await gated { try await self.api.disableTwoFactor() }
        await loadAccount()
    }

    func regenerateBackupCodes() async throws -> [String] {
        try await gated { try await self.api.regenerateBackupCodes() }
    }

    /// Runs a call, confirming the session in the browser first when the
    /// daemon asks for a recent sign-in (403 `reauth_required`), then once more.
    func gated<Result>(_ call: () async throws -> Result) async throws -> Result {
        do {
            do {
                return try await call()
            } catch let error as APIError where error.isReauthRequired {
                try await reauthenticate()
                return try await call()
            }
        } catch {
            _ = handleUnauthorized(error)
            throw error
        }
    }

    /// A revoked or expired session sends the app back to sign-in.
    func handleUnauthorized(_ error: Error) -> Bool {
        guard let error = error as? APIError, error.isUnauthorized else { return false }
        onUnauthorized()
        return true
    }
}

/// What the Backups screen shows.
enum BackupsState {
    case unknown
    case notConfigured
    case summary(BackupSummary)
    /// The daemon offers no summary (API-only mode, an older release).
    case targetOnly(BackupTarget)
    case failed(String)
}

/// What the Settings rows summarize for an instance admin.
struct SystemOverview {
    enum Backup {
        case unknown, unavailable, none
        case set(BackupTarget)
    }

    /// The object store: unknown before the first read, none on an
    /// installation without the object-storage capability.
    enum ObjectStorage {
        case unknown, unavailable, none
        case set(ObjectStore)

        init(_ result: Result<ObjectStore?, any Error>) {
            switch result {
            case .success(let store?): self = .set(store)
            case .success(nil): self = .none
            case .failure: self = .unavailable
            }
        }

        var store: ObjectStore? {
            if case .set(let store) = self { return store }
            return nil
        }
    }

    var nodes: [ClusterNode]?
    var pools: [DatabasePool]?
    var updates: UpdateStatus?
    var backup: Backup = .unknown
    var objectStore: ObjectStorage = .unknown
}

private extension Result where Failure == any Error {
    init(catching body: () async throws -> Success) async {
        do { self = .success(try await body()) } catch { self = .failure(error) }
    }
}
