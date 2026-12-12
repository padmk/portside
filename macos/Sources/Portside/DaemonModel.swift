import Foundation

/// The app's connection to the daemon as a value: what the app knows about
/// the daemon (`Phase`), what the user asked for (`Intent`), and what runs
/// (`Runner`: one step of the connection loop, or the daemon commands the
/// loop waits for). `reduce` is the only code that changes it; `Store` runs
/// the effects it returns and feeds their results back as events. Every step
/// of the loop gets a new id, and an answer whose id the runner no longer
/// waits for changes nothing, so a reply from a cancelled loop neither starts
/// a daemon nor marks one connected.
struct DaemonModel {
    /// The daemon the events connection reached.
    struct Session: Equatable {
        let api: APIClient
        let epoch: String
        let version: String
        /// The config file does not load; the daemon keeps the last one that did.
        let configError: String?
        /// The daemon runs a release newer than the bundled helper.
        let newer: Bool
    }

    enum Phase: Equatable {
        /// Looking for the daemon, starting or upgrading it, or waiting for a command.
        case connecting
        case connected(Session)
        /// Stopped on purpose; nothing starts it until the user does.
        case stopped
        /// No daemon runs, with the config's error when that keeps one from starting.
        case notRunning(configError: String?)
        /// A daemon answers but cannot prove itself to this app, refuses its
        /// requests, or serves an API older than the app drives
        /// (`Health.minimumAPI`); a restart replaces it.
        case refused(version: String?)
        /// The daemon did not answer; the loop tries again.
        case unreachable(String)
    }

    /// What the user asked for last.
    enum Intent {
        /// Start a daemon that is not running, except after a deliberate stop
        /// or for a config that already failed to start.
        case follow
        /// Start, also after a deliberate stop or a failed config.
        case startRequested
        /// Stopped from this app: start nothing.
        case stoppedByUser
    }

    /// What `daemon info` answered, with what the app read for it.
    enum Info {
        case running(Running)
        /// `stopped`: stopped on purpose, nothing started it since. `configDate`:
        /// the config file's modification date.
        case notRunning(stopped: Bool, configError: String?, configDate: Date?)
    }

    struct Running {
        let api: APIClient
        /// False when what answers cannot prove it holds the token.
        let verified: Bool
        let version: String?
        /// A release older than the bundled helper, upgraded in place.
        let outdated: Bool
        /// A release newer than the bundled helper, which a restart would downgrade.
        let newer: Bool
    }

    /// A step of the connection loop, with what its answer needs.
    enum Step {
        case info(start: Bool)
        case upgrade(version: String)
        case listen(Running)
    }

    enum Runner {
        /// Not started yet.
        case idle
        /// The loop waits for the answer of this step.
        case loop(id: Int, Step)
        /// Daemon commands run; the loop starts again after the last.
        case commands(Set<Int>)
    }

    struct UpgradeFailure: Equatable {
        let version: String
        let message: String
    }

    enum Event {
        case launched
        case userStart
        case userStop
        case userRestart
        case infoAnswered(step: Int, Info)
        case upgradeFinished(step: Int, error: String?)
        case stateReceived(step: Int, epoch: String, DaemonState)
        /// The step's request or connection failed; `refused` when the daemon
        /// answered but cannot prove itself or refused this app.
        case connectionFailed(step: Int, refused: Bool, message: String)
        case commandFinished(Int)
    }

    enum Effect {
        /// Asks `daemon info` after a wait; with `start` it starts a daemon that is not running.
        case query(step: Int, start: Bool, after: TimeInterval)
        /// Replaces the outdated daemon in place (`daemon restart --in-place`).
        case upgrade(step: Int)
        /// Follows the daemon's events.
        case listen(step: Int, api: APIClient)
        /// Ends the loop's step and runs a daemon command after it and the commands before it.
        case command(id: Int, [String])
        case applyState(DaemonState)
        /// The daemon is known not to run: its servers go.
        case clearServers
        /// The events connection reached another daemon process than before.
        case daemonRestarted
    }

    static let shortestWait: TimeInterval = 0.5
    static let longestWait: TimeInterval = 8
    /// Between checks while no daemon runs, for an external start or a config edit.
    static let notRunningWait: TimeInterval = 2

    private(set) var phase = Phase.connecting
    private(set) var intent = Intent.follow
    private(set) var runner = Runner.idle
    /// Why upgrading a version in place failed; shown while that version runs.
    private(set) var upgradeFailure: UpgradeFailure?
    /// Versions already upgraded in place (or tried), never tried twice.
    private var upgraded: Set<String> = []
    /// The config file's modification date when a start failed on it; no
    /// daemon starts again for it until the file changes.
    private var failedConfig: Date?
    /// The epoch of the daemon the events connection last reached.
    private var lastEpoch: String?
    /// The wait before the next try after a failure.
    private var backoff = Self.shortestWait
    private var lastID = 0

    /// The step whose answer the loop waits for.
    var awaitedStep: Int? {
        if case .loop(let id, _) = runner { return id }
        return nil
    }

    var session: Session? {
        if case .connected(let s) = phase { return s }
        return nil
    }

    var api: APIClient? { session?.api }

    mutating func reduce(_ event: Event) -> [Effect] {
        switch event {
        case .launched:
            guard case .idle = runner else { return [] }
            return query(start: false, after: 0)

        case .userStart:
            // A daemon runs: nothing to start, and an upgrade in place is not cut short.
            if case .connected = phase { return [] }
            if case .loop(_, .upgrade) = runner { return [] }
            intent = .startRequested
            failedConfig = nil
            phase = .connecting
            // During a command the loop starts after it, for this request.
            if case .commands = runner { return [] }
            return query(start: false, after: 0)

        case .userStop:
            intent = .stoppedByUser
            phase = .stopped
            return [.clearServers] + command(["daemon", "stop"])

        case .userRestart:
            intent = .follow
            upgradeFailure = nil
            phase = .connecting
            return command(["daemon", "restart"])

        case .commandFinished(let id):
            guard case .commands(var ids) = runner, ids.remove(id) != nil else { return [] }
            guard ids.isEmpty else {
                runner = .commands(ids)
                return []
            }
            return query(start: false, after: 0)

        case let .infoAnswered(id, info):
            guard case .loop(id, .info(let started)) = runner else { return [] }
            return answered(info, started: started)

        case let .upgradeFinished(id, error):
            guard case .loop(id, .upgrade(let version)) = runner else { return [] }
            upgradeFailure = error.map { UpgradeFailure(version: version, message: $0) }
            return query(start: false, after: 0)

        case let .stateReceived(id, epoch, state):
            guard case .loop(id, .listen(let daemon)) = runner else { return [] }
            // A daemon too old for the app is not driven: its state is not
            // applied, and it needs a restart (after the upgrade in place an
            // outdated release already got), as one that refuses the app.
            guard state.daemon.drivable else {
                phase = .refused(version: state.daemon.version)
                return retry()
            }
            phase = .connected(Session(api: daemon.api, epoch: epoch, version: state.daemon.version,
                                       configError: state.config.error, newer: daemon.newer))
            let restarted = lastEpoch != nil && lastEpoch != epoch
            lastEpoch = epoch
            return [.applyState(state)] + (restarted ? [.daemonRestarted] : [])

        case let .connectionFailed(id, refused, message):
            guard case .loop(id, let step) = runner else { return [] }
            // A connection that worked starts the next attempt from the shortest wait.
            if case .connected = phase { backoff = Self.shortestWait }
            if refused {
                if case .listen(let daemon) = step { phase = .refused(version: daemon.version) } else { phase = .refused(version: nil) }
            } else {
                phase = .unreachable(message)
            }
            return retry()
        }
    }

    private mutating func answered(_ info: Info, started: Bool) -> [Effect] {
        switch info {
        case .running(let daemon):
            // A daemon runs: nothing left to start, and no longer stopped,
            // also when the connection below fails.
            intent = .follow
            if started { failedConfig = nil }
            switch phase {
            case .stopped, .notRunning: phase = .connecting
            case .connecting, .connected, .refused, .unreachable: break
            }
            guard daemon.verified else {
                phase = .refused(version: daemon.version)
                return retry()
            }
            if daemon.outdated, let v = daemon.version, upgraded.insert(v).inserted {
                phase = .connecting
                let id = nextID()
                runner = .loop(id: id, .upgrade(version: v))
                return [.upgrade(step: id)]
            }
            let id = nextID()
            runner = .loop(id: id, .listen(daemon))
            return [.listen(step: id, api: daemon.api)]

        case let .notRunning(stopped, configError, configDate):
            if started {
                failedConfig = configError != nil ? configDate : nil
            } else if shouldStart(stopped: stopped, configError: configError, configDate: configDate) {
                intent = .follow
                return query(start: true, after: 0)
            }
            if started, let configError {
                phase = .notRunning(configError: configError)
            } else if stopped || intent == .stoppedByUser {
                phase = .stopped
            } else {
                phase = .notRunning(configError: configError)
            }
            return [.clearServers] + query(start: false, after: Self.notRunningWait)
        }
    }

    /// Whether to start a daemon that is not running: not after a deliberate
    /// stop, and not again for a config that already failed, unless the user
    /// asked for it.
    private func shouldStart(stopped: Bool, configError: String?, configDate: Date?) -> Bool {
        switch intent {
        case .startRequested: return true
        case .stoppedByUser: return false
        case .follow:
            if stopped { return false }
            if configError != nil, let failedConfig, failedConfig == configDate { return false }
            return true
        }
    }

    private mutating func retry() -> [Effect] {
        let wait = backoff
        backoff = min(backoff * 2, Self.longestWait)
        return query(start: false, after: wait)
    }

    private mutating func query(start: Bool, after: TimeInterval) -> [Effect] {
        let id = nextID()
        runner = .loop(id: id, .info(start: start))
        return [.query(step: id, start: start, after: after)]
    }

    private mutating func command(_ args: [String]) -> [Effect] {
        let id = nextID()
        var ids: Set<Int> = []
        if case .commands(let running) = runner { ids = running }
        ids.insert(id)
        runner = .commands(ids)
        return [.command(id: id, args)]
    }

    private mutating func nextID() -> Int {
        lastID += 1
        return lastID
    }
}

// MARK: what the app shows

extension DaemonModel {
    /// The banner about the daemon the panel shows; one at most.
    enum Banner: Equatable {
        /// The loop tries to reach or start the daemon; why the last try failed.
        case starting(String)
        case stopped
        case configError(String)
        case refused(version: String?)
        /// The daemon is newer than this app, which needs updating.
        case newer(version: String)
        /// The daemon runs another version than the bundled helper; why upgrading it failed.
        case differs(version: String, upgradeFailure: String?)
    }

    static let notRunningMessage = L.t("The daemon is not running.", "Demon nie działa.")
    /// A refused daemon in the window; the panel's banner offers the restart.
    static let refusedMessage = L.t("The daemon cannot work with this app. Restart it from the menu bar.",
                                    "Demon nie może współpracować z tą aplikacją. Uruchom go ponownie z paska menu.")

    func banner(bundledVersion: String?) -> Banner? {
        switch phase {
        case .connecting: return nil
        case .stopped: return .stopped
        case .notRunning(let err?): return .configError(err)
        case .notRunning(nil): return .starting(Self.notRunningMessage)
        case .unreachable(let msg): return .starting(msg)
        case .refused(let version): return .refused(version: version)
        case .connected(let s):
            if let err = s.configError { return .configError(err) }
            guard Self.versionsDiffer(s.version, bundledVersion) else { return nil }
            if s.newer { return .newer(version: s.version) }
            return .differs(version: s.version, upgradeFailure: upgradeFailure?.version == s.version ? upgradeFailure?.message : nil)
        }
    }

    /// The daemon as the dashboard window presents it.
    var status: Store.DaemonStatus {
        switch phase {
        case .connected: return .connected
        case .connecting: return .connecting
        case .stopped: return .stopped
        case .notRunning(let err?): return .configError(err)
        case .notRunning(nil): return .unreachable(Self.notRunningMessage)
        case .refused: return .unreachable(Self.refusedMessage)
        case .unreachable(let msg): return .unreachable(msg)
        }
    }

    /// Whether the daemon runs a different build than the one bundled with the app.
    static func versionsDiffer(_ daemon: String?, _ bundled: String?) -> Bool {
        guard let daemon, let bundled else { return false }
        return plainVersion(daemon) != plainVersion(bundled)
    }

    private static func plainVersion(_ v: String) -> String {
        v.hasPrefix("v") ? String(v.dropFirst()) : v
    }
}
