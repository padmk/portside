import AppKit
import Foundation
import Observation

/// Live daemon state for the menu bar and window, fed by the events
/// WebSocket. What the app knows about the daemon is `DaemonModel`'s; this
/// class runs the model's effects (the connection loop's steps and daemon
/// commands) and feeds their results back as events.
@MainActor
@Observable
final class Store {
    /// The daemon as the dashboard window presents it.
    enum DaemonStatus: Equatable {
        case connected
        case connecting
        case stopped
        case configError(String)
        case unreachable(String)

        /// No daemon comes back until the user starts one or fixes the config.
        var needsUser: Bool {
            switch self {
            case .stopped, .configError: return true
            default: return false
            }
        }
    }

    private(set) var daemon = DaemonModel()
    private(set) var servers: [Server] = []
    /// Project icons by server name, fetched once for servers that have one.
    private(set) var icons: [String: NSImage] = [:]
    @ObservationIgnored private var iconRequests: [String: IconRequest] = [:]
    private(set) var groups: [String] = []
    /// What each group's actions apply to, as the daemon sent it.
    private(set) var groupActions: [String: GroupActions] = [:]
    /// Containers that need attention, by server.
    private(set) var containerIssues: [String: [Container]] = [:]
    private(set) var configPath: String?
    private(set) var stateDir: String?
    /// Mirrors the config's notify setting.
    private(set) var notifyOnCrash = true
    private(set) var bundledVersion: String?
    /// The other computer the dashboard shows, as the last state said.
    private var stateRemote: RemoteInfo?
    var lastError: String?

    /// Called once per crash the daemon gave up on.
    var onCrash: ((Server) -> Void)?
    /// Called when containers of a server start needing attention.
    var onContainerIssue: ((String, [Container]) -> Void)?
    /// Called when a device pairs with this computer.
    var onDevicePaired: ((PairedDevice) -> Void)?
    /// Called when a paired device connects after being away (the daemon decides).
    var onDeviceConnected: ((PairedDevice) -> Void)?
    /// Called whenever the summary or its words (`summaryParts`) change.
    var onSummaryChange: ((Summary, [String]) -> Void)?
    /// Called whenever `daemonStatus` changes.
    var onStatusChange: ((DaemonStatus) -> Void)?
    /// Called when the events connection reaches another daemon process than
    /// before (a restart or an upgrade): after a cold start the dashboard has
    /// a new host, so the dashboard window signs in again.
    var onDaemonRestart: (() -> Void)?

    private var task: URLSessionWebSocketTask?
    /// Whether the connected daemon takes `{"usage": bool}`; such a daemon
    /// counts this connection (`usage=0`) as not showing usage until told.
    private var takesUsage = false
    /// Whether the panel shows CPU and memory now; the daemon samples them
    /// more often while a client does.
    var showsUsage = false {
        didSet { if showsUsage != oldValue { sendUsage() } }
    }
    /// The connection loop's step under way.
    @ObservationIgnored private var step: Task<Void, Never>?
    /// Daemon commands, run in the order the user gave them, each after the
    /// loop's step it ended.
    @ObservationIgnored private let daemonCommands = SerialJobs()
    /// Events that arrive while effects run wait their turn.
    @ObservationIgnored private var queued: [DaemonModel.Event] = []
    @ObservationIgnored private var reducing = false
    /// The last crash reported per server (exit time and note).
    private var notifiedCrash: [String: String] = [:]
    /// Containers with an issue per server, as last seen.
    private var knownIssues: [String: Set<String>] = [:]
    /// The announced connection start of each paired device, as last seen
    /// ("" before its first); a device missing here is new.
    private var knownDevices: [String: String] = [:]
    /// False until the first state arrives; problems that already exist then are not announced.
    private var seeded = false

    struct Summary: Equatable {
        var running = 0
        var unready = 0
        var starting = 0
        var crashed = 0
        var external = 0
        /// Servers with a container that needs attention.
        var containerIssues = 0
        var total = 0
        var offline = false
    }

    /// Counts servers only: a task (`oneshot`) runs to completion, so a
    /// running one is not a server still starting, and only its failure
    /// counts.
    var summary: Summary {
        var s = Summary(containerIssues: containerIssues.count, offline: !connected)
        for v in servers {
            if v.oneshot == true {
                if v.display == .crashed || v.display == .blocked { s.crashed += 1 }
                continue
            }
            s.total += 1
            switch v.display {
            case .running: s.running += 1
            case .unready: s.unready += 1
            case .starting, .stopping: s.starting += 1
            case .crashed, .blocked: s.crashed += 1
            case .external: s.external += 1
            case .stopped, .exited, .done, .unknown: break
            }
        }
        return s
    }

    /// The summary in words, as the panel's header and the status item's
    /// accessibility label say it.
    var summaryParts: [String] {
        switch daemon.phase {
        case .connecting: return ["Connecting..."]
        case .stopped: return ["Daemon stopped"]
        case .notRunning(configError: _?): return ["Config error"]
        case .notRunning(configError: nil), .refused, .unreachable: return ["Daemon not reachable"]
        case .connected: break
        }
        if servers.isEmpty { return ["No servers yet"] }
        let s = summary
        // Tasks only (oneshot): no servers to count as running.
        var parts = [s.total > 0
            ? "\(s.running) of \(s.total) running"
            : (servers.count == 1 ? "1 task" : "\(servers.count) tasks")]
        if s.crashed > 0 { parts.append("\(s.crashed) crashed") }
        if s.containerIssues > 0 { parts.append("\(s.containerIssues) with container problems") }
        if s.unready > 0 { parts.append("\(s.unready) not responding") }
        if s.starting > 0 { parts.append("\(s.starting) starting") }
        return parts
    }

    var connected: Bool { daemon.session != nil }

    var daemonStatus: DaemonStatus { daemon.status }

    /// The banner about the daemon, at most one.
    var banner: DaemonModel.Banner? { daemon.banner(bundledVersion: bundledVersion) }

    /// The API of the connected daemon; nil while none is connected.
    var api: APIClient? { daemon.api }

    /// The other computer the dashboard shows, while the daemon is connected.
    var remote: RemoteInfo? { connected ? stateRemote : nil }

    /// The server's port carries the other computer's server, forwarded here.
    func forwardedFrom(_ v: Server) -> String? {
        if let from = v.forwardedFrom { return from }
        guard !v.hasProcess, let remote, remote.mirrors(v.port) else { return nil }
        return remote.peer.name
    }

    func start() {
        Task { bundledVersion = await DaemonCLI.bundledVersion() }
        send(.launched)
    }

    private func send(_ event: DaemonModel.Event) {
        queued.append(event)
        guard !reducing else { return }
        reducing = true
        defer { reducing = false }
        while !queued.isEmpty {
            daemon.reduce(queued.removeFirst()).forEach(run)
        }
        notifyChange()
    }

    private func run(_ effect: DaemonModel.Effect) {
        switch effect {
        case let .query(id, start, wait):
            runStep { [weak self] in
                if wait > 0 { try? await Task.sleep(for: .seconds(wait)) }
                if Task.isCancelled { return }
                do {
                    let info = try await DaemonCLI.info(start: start)
                    // A Stop or Restart cancels the step; a Start meanwhile
                    // is for the step after it.
                    if Task.isCancelled { return }
                    self?.answer(id, info)
                } catch {
                    if Task.isCancelled { return }
                    self?.send(.connectionFailed(step: id, refused: false, message: error.localizedDescription))
                }
            }
        case .upgrade(let id):
            runStep { [weak self] in
                let failure = await Self.upgradeOutdated()
                if Task.isCancelled { return }
                self?.send(.upgradeFinished(step: id, error: failure))
            }
        case let .listen(id, api):
            runStep { [weak self] in
                do {
                    try await self?.listen(api, step: id)
                } catch {
                    if Task.isCancelled { return }
                    self?.send(.connectionFailed(step: id, refused: (error as? DaemonError)?.needsRestart ?? false,
                                                 message: error.localizedDescription))
                }
            }
        case let .command(id, args):
            task?.cancel(with: .goingAway, reason: nil)
            let running = step
            running?.cancel()
            step = nil
            // The loop's step (and any `daemon info` that could start a
            // daemon) and the command before this one finish first, so
            // neither races the command.
            daemonCommands.add(after: running) { [self] in
                do { _ = try await DaemonCLI.run(args) } catch { lastError = error.localizedDescription }
                send(.commandFinished(id))
            }
        case .applyState(let state):
            apply(state)
        case .clearServers:
            servers = []
            containerIssues = [:]
            stateRemote = nil
        case .daemonRestarted:
            onDaemonRestart?()
        }
    }

    /// Runs the loop's next step once the one before it has ended, so two
    /// never overlap; a step replaced before it ended is cancelled.
    private func runStep(_ body: @escaping @MainActor () async -> Void) {
        let previous = step
        previous?.cancel()
        step = Task { @MainActor in
            await previous?.value
            await body()
        }
    }

    /// Feeds what `daemon info` said to the model, with the token and the
    /// config file's date read for it.
    private func answer(_ id: Int, _ info: DaemonInfo) {
        guard daemon.awaitedStep == id else { return }
        if let c = info.config { configPath = c }
        if let s = info.stateDir { stateDir = s }
        guard info.running == true else {
            send(.infoAnswered(step: id, .notRunning(stopped: info.stopped == true, configError: info.configError,
                                                     configDate: Self.modificationDate(info.config))))
            return
        }
        guard let url = info.url.flatMap(URL.init(string:)) else {
            send(.connectionFailed(step: id, refused: false, message: "daemon info named no address"))
            return
        }
        send(.infoAnswered(step: id, .running(.init(api: APIClient(base: url, token: info.token), verified: info.verified != false,
                                                    version: info.version, outdated: info.outdated == true, newer: info.newer == true))))
    }

    private static func modificationDate(_ path: String?) -> Date? {
        guard let path else { return nil }
        return (try? FileManager.default.attributesOfItem(atPath: path))?[.modificationDate] as? Date
    }

    /// Replaces a daemon older than the bundled helper with it in place, as
    /// after `brew upgrade`; its servers keep running. The helper refuses
    /// rather than restarting the servers when that is not possible, and the
    /// version banner then offers a restart with the reason, which this returns.
    private static func upgradeOutdated() async -> String? {
        do {
            _ = try await DaemonCLI.run(["daemon", "restart", "--in-place"])
            return nil
        } catch {
            let msg = error.localizedDescription
            return msg.hasPrefix("error: ") ? String(msg.dropFirst("error: ".count)) : msg
        }
    }

    /// Follows the daemon's events until the connection ends (it throws) or
    /// the step is cancelled (it returns). The daemon proves itself before
    /// the signed upgrade and again in its reply; an upgrade refused for an
    /// old epoch (the daemon restarted) is tried once more after a new handshake.
    private func listen(_ api: APIClient, step id: Int) async throws {
        let base = api.base, token = api.token
        var comps = URLComponents(url: base, resolvingAgainstBaseURL: false)!
        comps.scheme = "ws"
        comps.path = "/api/events"
        // usage=0: the panel is closed until told otherwise (daemons without
        // usage sampling ignore it).
        comps.queryItems = [URLQueryItem(name: "notifier", value: "1"), URLQueryItem(name: "usage", value: "0")]
        var retried = false
        while true {
            let epoch = try await DaemonHandshake.shared.epoch(base: base, token: token)
            // Cancelled during the handshake: no socket may open for a step that ended.
            if Task.isCancelled { return }
            var req = URLRequest(url: comps.url!)
            guard let challenge = RequestSigner.sign(&req, token: token, epoch: epoch) else { throw DaemonError.unverified }
            let ws = DaemonSession.shared.webSocketTask(with: req)
            ws.maximumMessageSize = 32 << 20
            task = ws
            takesUsage = false
            ws.resume()
            defer { ws.cancel(with: .goingAway, reason: nil) }
            var msg: URLSessionWebSocketTask.Message
            do {
                msg = try await Self.receive(ws)
            } catch {
                guard (ws.response as? HTTPURLResponse)?.statusCode == 401 else { throw error }
                if !retried, await DaemonHandshake.shared.renewed(base: base, token: token, after: epoch) {
                    retried = true
                    continue
                }
                throw DaemonError.refused
            }
            guard let http = ws.response as? HTTPURLResponse,
                  RequestSigner.proven(http, token: token, challenge: challenge) != nil else {
                await DaemonHandshake.shared.forget(base)
                throw DaemonError.unverified
            }
            while true {
                if Task.isCancelled { return }
                let data: Data
                switch msg {
                case .string(let s): data = Data(s.utf8)
                case .data(let d): data = d
                @unknown default: data = Data()
                }
                if let state = try? JSONDecoder().decode(DaemonState.self, from: data) {
                    send(.stateReceived(step: id, epoch: epoch, state))
                }
                if Task.isCancelled { return }
                msg = try await Self.receive(ws)
            }
        }
    }

    /// The socket's next message. Cancelling the task closes the socket, since
    /// a pending receive does not end on cancellation by itself.
    private static func receive(_ ws: URLSessionWebSocketTask) async throws -> URLSessionWebSocketTask.Message {
        try await withTaskCancellationHandler {
            try await ws.receive()
        } onCancel: {
            ws.cancel(with: .goingAway, reason: nil)
        }
    }

    private func sendUsage() {
        guard takesUsage, let task else { return }
        task.send(.string(showsUsage ? #"{"usage":true}"# : #"{"usage":false}"#)) { _ in }
    }

    private func apply(_ state: DaemonState) {
        if !takesUsage, state.daemon.idleSampleIntervalMs != nil {
            takesUsage = true
            if showsUsage { sendUsage() }
        }
        configPath = state.config.path
        notifyOnCrash = state.config.notify ?? true
        groups = state.groups ?? []
        groupActions = state.groupActions ?? [:]
        servers = state.servers
        stateRemote = state.remote
        loadIcons()
        var issues: [String: [Container]] = [:]
        for c in state.docker?.containers ?? [] {
            for name in c.issueFor ?? [] { issues[name, default: []].append(c) }
        }
        containerIssues = issues
        announce(state.servers, issues, state.paired ?? [])
    }

    /// Notifies once per crash the daemon gave up on (not while it restarts
    /// the server on its own), when containers start needing attention, and
    /// when a device pairs or connects. Exit time and note identify a crash,
    /// so batched updates miss none.
    private func announce(_ list: [Server], _ issues: [String: [Container]], _ devices: [PairedDevice]) {
        let notify = seeded && notifyOnCrash
        for v in list where v.display == .crashed && !v.waitsForRestart {
            let key = (v.exitedAt ?? "") + "|" + (v.note ?? "")
            if notifiedCrash[v.name] != key {
                notifiedCrash[v.name] = key
                if notify { onCrash?(v) }
            }
        }
        for (name, containers) in issues {
            let fresh = containers.filter { !(knownIssues[name]?.contains($0.name) ?? false) }
            if notify, !fresh.isEmpty { onContainerIssue?(name, fresh) }
        }
        knownIssues = issues.mapValues { Set($0.map(\.name)) }
        var devicesNow: [String: String] = [:]
        for d in devices {
            let since = d.since ?? ""
            devicesNow[d.id] = since
            guard notify else { continue }
            if let before = knownDevices[d.id] {
                if !since.isEmpty, since != before { onDeviceConnected?(d) }
            } else {
                onDevicePaired?(d)
            }
        }
        knownDevices = devicesNow
        seeded = true
    }

    private var lastSummary: Summary?
    private var lastSummaryParts: [String]?
    private var lastStatus: DaemonStatus?
    private func notifyChange() {
        let s = summary, parts = summaryParts
        if s != lastSummary || parts != lastSummaryParts {
            lastSummary = s
            lastSummaryParts = parts
            onSummaryChange?(s, parts)
        }
        let st = daemonStatus
        if st != lastStatus {
            lastStatus = st
            onStatusChange?(st)
        }
    }

    struct Section {
        let id: String
        /// nil for the ungrouped servers.
        let group: String?
        let servers: [Server]
        /// How many members each of the group's actions applies to, as the
        /// daemon picks them; none for the ungrouped section, which has no
        /// group actions.
        let actions: GroupActions
    }

    /// Servers grouped as the dashboard shows them: groups first, ungrouped last.
    var sections: [Section] {
        var out: [Section] = []
        for g in groups {
            let members = servers.filter { $0.group == g }
            if !members.isEmpty { out.append(Section(id: "group:" + g, group: g, servers: members, actions: groupActions[g] ?? .none)) }
        }
        // Ungrouped, and servers of a group no longer in the config (one still stopping after its removal).
        let rest = servers.filter { !groups.contains($0.group ?? "") }
        if !rest.isEmpty { out.append(Section(id: "ungrouped", group: nil, servers: rest, actions: .none)) }
        return out
    }

    /// An icon fetch: the epoch of the daemon asked and, after a failure, when it failed.
    private struct IconRequest {
        let epoch: String
        var failedAt: Date?
    }

    private static let iconRetryDelay: TimeInterval = 60

    /// Fetches the icons of local servers that have one and are not loaded
    /// yet; a server whose icon fails keeps its initials tile until a later
    /// state asks again, a minute after the failure or from another daemon.
    private func loadIcons() {
        guard stateRemote == nil, let session = daemon.session else { return }
        let now = Date()
        for v in servers where v.hasIcon == true && icons[v.name] == nil {
            if let r = iconRequests[v.name], r.epoch == session.epoch {
                guard let failed = r.failedAt, now.timeIntervalSince(failed) >= Self.iconRetryDelay else { continue }
            }
            let name = v.name, epoch = session.epoch, api = session.api
            iconRequests[name] = IconRequest(epoch: epoch)
            Task { [weak self] in
                let image = (try? await api.get("api/servers/\(name)/icon")).flatMap(NSImage.init(data:))
                guard let self else { return }
                // Only for the daemon asked, while the dashboard shows this computer.
                let current = self.daemon.session?.epoch == epoch && self.stateRemote == nil
                if current, let image {
                    self.icons[name] = image
                } else if current {
                    self.iconRequests[name]?.failedAt = Date()
                } else if self.iconRequests[name]?.epoch == epoch {
                    // Dropped: the next state asks again.
                    self.iconRequests[name] = nil
                }
            }
        }
    }

    // MARK: actions

    /// The connected daemon's API, or nil after saying that none is running.
    private func requireAPI() -> APIClient? {
        if let api { return api }
        lastError = daemon.phase == .stopped
            ? "The daemon is stopped. Start it first."
            : DaemonModel.notRunningMessage
        return nil
    }

    /// Runs a request in the background; its failure is the error shown.
    private func report(_ request: @escaping @MainActor () async throws -> Void) {
        Task {
            do { try await request() } catch { lastError = error.localizedDescription }
        }
    }

    func perform(_ action: String, _ name: String) {
        guard let api = requireAPI() else { return }
        report { try await api.post("api/servers/\(name)/\(action)") }
    }

    /// Has the daemon free the port of `v` that `holder` holds and then
    /// start `v`. It throws the daemon's answer when it is neither free nor
    /// busy, and a missing daemon.
    func freePort(_ v: Server, holder: PortHolder, force: Bool) async throws -> APIClient.FreeResult {
        guard let api else { throw DaemonError.failed(DaemonModel.notRunningMessage) }
        return try await api.freePort(holder, port: holder.port ?? v.port, force: force, thenStart: v.name)
    }

    /// Runs an action on a group's members, which the daemon picks, or on
    /// every server.
    func bulk(_ action: String, group: String? = nil) {
        guard let api = requireAPI() else { return }
        var body: [String: Any] = ["action": action]
        if let group { body["groups"] = [group] } else { body["all"] = true }
        report { [self] in
            let data = try await api.post("api/bulk", body: body)
            // The request succeeds as a whole; individual servers can still fail.
            let results = (try? JSONSerialization.jsonObject(with: data) as? [String: Any])?["results"] as? [[String: Any]] ?? []
            let failures = results.compactMap { r -> String? in
                guard let err = r["error"] as? String, !err.isEmpty, let name = r["name"] as? String else { return nil }
                return "\(name): \(err)"
            }
            if !failures.isEmpty { lastError = failures.joined(separator: "\n") }
        }
    }

    /// Ends the connection to another computer, so the dashboard shows this
    /// one. True once this app's state no longer shows the remote; false
    /// after saying why not.
    func disconnectRemote() async -> Bool {
        guard let api = requireAPI() else { return false }
        let peer = remote?.peer.name
        do {
            try await api.post("api/remote/disconnect", body: [:])
        } catch {
            lastError = error.localizedDescription
            return false
        }
        for _ in 0..<20 where remote != nil {
            try? await Task.sleep(nanoseconds: 100_000_000)
        }
        guard remote == nil else {
            let name = peer ?? remote?.peer.name ?? ""
            lastError = "The dashboard still shows \(name)."
            return false
        }
        return true
    }

    func open(_ target: String, name: String? = nil) {
        guard let api else {
            // Without a daemon (stopped, or a broken config) open the files
            // directly, which is exactly when they are needed.
            openLocally(target)
            return
        }
        var body: [String: Any] = ["target": target]
        if let name { body["name"] = name }
        report { try await api.post("api/open", body: body) }
    }

    private func openLocally(_ target: String) {
        let env = ProcessInfo.processInfo.environment
        let home = FileManager.default.homeDirectoryForCurrentUser
        let config = configPath.map(URL.init(fileURLWithPath:))
            ?? env["PORTSIDE_CONFIG"].map(URL.init(fileURLWithPath:))
            ?? home.appendingPathComponent(".config/portside/portside.toml")
        let state = stateDir.map(URL.init(fileURLWithPath:))
            ?? env["PORTSIDE_STATE_DIR"].map(URL.init(fileURLWithPath:))
            ?? home.appendingPathComponent(".local/state/portside")
        switch target {
        case "config":
            if FileManager.default.fileExists(atPath: config.path) {
                NSWorkspace.shared.open(config)
            } else {
                lastError = "No config file yet at \(config.path)."
            }
        case "logs":
            NSWorkspace.shared.activateFileViewerSelecting([state.appendingPathComponent("logs")])
        default:
            _ = requireAPI()
        }
    }

    func restartDaemon() { send(.userRestart) }

    func stopDaemon() { send(.userStop) }

    func startDaemon() { send(.userStart) }
}
