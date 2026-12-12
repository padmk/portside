import Foundation
import Testing
@testable import Portside

/// Random sequences of user commands, `daemon info` answers, upgrades,
/// states, failures and finished commands, with stale step and command ids
/// kept from earlier steps, checked after every step against what the app
/// promises about the daemon.
struct DaemonModelTests {
    typealias Model = DaemonModel

    static let apis = [7878, 7979].map { APIClient(base: URL(string: "http://127.0.0.1:\($0)")!, token: "t") }
    static let versions: [String?] = ["0.12.1", "0.12.2", "0.13.0", nil]
    static let epochs = ["e1", "e2", "e3"]
    static let configDates = [Date(timeIntervalSince1970: 1), Date(timeIntervalSince1970: 2)]

    /// A state from a daemon that serves `api` (nil: one older than API
    /// versions, which sends none), with a server in it as that daemon sends
    /// it: an older one without the rules.
    static func state(version: String, configError: String?, api: Int? = Health.minimumAPI) -> DaemonState {
        let error = configError.map { #","error":"\#($0)""# } ?? ""
        let apiField = api.map { #","api":\#($0)"# } ?? ""
        let rules = api == nil ? "" : #","display":"running","hasProcess":true,"isUp":true,"canStart":false,"canStop":true,"canRestart":true,"heldWhileRetrying":false"#
        let server = #"{"name":"web","dirDisplay":"~/web","port":3000,"cpu":0,"mem":0\#(rules)}"#
        let json = #"{"daemon":{"version":"\#(version)"\#(apiField)},"config":{"path":"/c"\#(error)},"servers":[\#(server)]}"#
        return try! JSONDecoder().decode(DaemonState.self, from: Data(json.utf8))
    }

    /// A daemon older than the app's API is not driven: its servers are not
    /// read, and the app offers a restart for it after the upgrade in place
    /// an outdated release gets, as for one that refuses the app.
    @Test func daemonBelowTheMinimumAPINeedsARestart() {
        let old = Self.state(version: "0.12.1", configError: nil, api: nil)
        #expect(old.servers.isEmpty && !old.daemon.drivable)
        #expect(Self.state(version: "0.13.0", configError: nil).servers.map(\.canStop) == [true])

        for outdated in [true, false] {
            var m = Model()
            let daemon = Model.Running(api: Self.apis[0], verified: true, version: "0.12.1", outdated: outdated, newer: false)
            _ = m.reduce(.launched)
            var effects = m.reduce(.infoAnswered(step: m.awaitedStep!, .running(daemon)))
            if outdated {
                guard case .upgrade = effects.first else {
                    Issue.record("the outdated daemon was not upgraded in place: \(effects)")
                    continue
                }
                _ = m.reduce(.upgradeFinished(step: m.awaitedStep!, error: "too old to restart in place"))
                effects = m.reduce(.infoAnswered(step: m.awaitedStep!, .running(daemon)))
            }
            guard case .listen = effects.first else {
                Issue.record("the daemon's events were not followed: \(effects)")
                continue
            }
            effects = m.reduce(.stateReceived(step: m.awaitedStep!, epoch: "e1", old))
            #expect(m.phase == .refused(version: "0.12.1"), "outdated \(outdated): phase \(m.phase)")
            #expect(m.api == nil)
            #expect(!effects.contains { if case .applyState = $0 { true } else { false } }, "the older daemon's state was applied")
            #expect(m.banner(bundledVersion: "0.13.0") == .refused(version: "0.12.1"))
            guard effects.count == 1, case .query(_, false, _) = effects[0] else {
                Issue.record("the loop did not try again: \(effects)")
                continue
            }
            effects = m.reduce(.userRestart)
            guard effects.count == 1, case .command(_, ["daemon", "restart"]) = effects[0] else {
                Issue.record("Restart did not restart the daemon: \(effects)")
                continue
            }
        }
    }

    /// A start that failed on the config: no daemon starts again for the same
    /// file, until Start or a start that succeeds forgets it.
    @Test func failedConfigIsForgotten() {
        let bad = Model.Info.notRunning(stopped: false, configError: "bad", configDate: Self.configDates[0])
        let running = Model.Info.running(.init(api: Self.apis[0], verified: true, version: "0.12.2", outdated: false, newer: false))
        var m = Model()
        /// Answers the loop's step; returns whether the answer starts a daemon.
        func answer(_ info: Model.Info) -> Bool {
            guard let id = m.awaitedStep else { return false }
            return m.reduce(.infoAnswered(step: id, info)).contains { if case .query(_, true, _) = $0 { true } else { false } }
        }
        _ = m.reduce(.launched)
        #expect(answer(bad))
        _ = answer(bad)
        #expect(!answer(bad), "a second start for the config that failed")

        // Start forgets it; another process starts the daemon meanwhile.
        _ = m.reduce(.userStart)
        _ = answer(running)
        _ = m.reduce(.connectionFailed(step: m.awaitedStep ?? 0, refused: false, message: "gone"))
        #expect(answer(bad), "Start did not forget the config that failed")

        // A start that succeeds, after the file changed, forgets it.
        _ = answer(bad)
        #expect(!answer(bad))
        #expect(answer(.notRunning(stopped: false, configError: "bad", configDate: Self.configDates[1])))
        _ = answer(running)
        _ = m.reduce(.connectionFailed(step: m.awaitedStep ?? 0, refused: false, message: "gone"))
        #expect(answer(bad), "a daemon that started did not forget the config that failed")
    }

    @Test func randomEventsKeepTheGuarantees() {
        for seed in UInt64(1)...300 {
            if let failure = run(seed: seed, steps: 100) {
                Issue.record(Comment(rawValue: failure))
                return
            }
        }
    }

    /// One run; returns the seed, the trace and what broke, or nil.
    func run(seed: UInt64, steps: Int) -> String? {
        var rng = DashboardModelTests.SeededRandom(state: seed)
        var model = Model()
        var trace: [String] = []
        /// Every step and command id an effect named.
        var issued: [Int] = []
        /// The ids of the commands that have not finished.
        var commands: Set<Int> = []
        /// Stopped from the app, and no Start, Restart or running daemon since.
        var userStopped = false
        /// Start asked for, and no start issued since.
        var startAsked = false
        /// The config file's date when the last start failed on it.
        var failedConfig: Date?
        var upgradedVersions: Set<String> = []
        var lastEpoch: String?
        /// The wait before the loop's next try after a failure.
        var backoff = Model.shortestWait
        /// Why upgrading a version in place failed last.
        var upgradeFailure: Model.UpgradeFailure?

        func pick<T>(_ xs: [T]) -> T { xs[Int.random(in: 0..<xs.count, using: &rng)] }
        func chance(_ n: Int) -> Bool { Int.random(in: 0..<n, using: &rng) == 0 }
        /// Mostly the step the loop waits for, else one kept from earlier.
        func stepID() -> Int {
            if let current = model.awaitedStep, !chance(4) { return current }
            return issued.isEmpty ? 0 : pick(issued)
        }
        func commandID() -> Int {
            if !commands.isEmpty, !chance(4) { return pick(commands.sorted()) }
            return issued.isEmpty ? 0 : pick(issued)
        }
        /// A start that finds no daemon running failed on the config, as `daemon info` reports it.
        func info() -> Model.Info {
            let start = if case .loop(_, .info(start: true)) = model.runner { true } else { false }
            if !chance(start ? 2 : 3) {
                // After an upgrade in place that failed, mostly the same version still runs.
                let version = upgradeFailure != nil && chance(2) ? upgradeFailure?.version : pick(Self.versions)
                return .running(.init(api: pick(Self.apis), verified: !chance(8), version: version,
                                      outdated: chance(3), newer: chance(8)))
            }
            return .notRunning(stopped: chance(2), configError: start || chance(2) ? "bad" : nil,
                               configDate: chance(4) ? Self.configDates[1] : Self.configDates[0])
        }
        /// Events by weight.
        let kinds = [(0, 1), (1, 2), (2, 2), (3, 2), (4, 8), (5, 2), (6, 6), (7, 3), (8, 4)]
            .flatMap { Array(repeating: $0.0, count: $0.1) }
        func isQuery(_ effects: [Model.Effect], start: Bool, after: TimeInterval) -> Bool {
            guard effects.count == 1, case let .query(_, s, a) = effects[0] else { return false }
            return s == start && a == after
        }

        for step in 0..<steps {
            let event: Model.Event
            /// Half the time the event the awaited step produces, as `Store` sends it.
            var kind = step == 0 ? 0 : pick(kinds)
            if chance(2), case .loop(_, let awaited) = model.runner {
                switch awaited {
                case .info: kind = 4
                case .upgrade: kind = 5
                case .listen: kind = chance(4) ? 7 : 6
                }
            }
            switch kind {
            case 0: event = .launched
            case 1: event = .userStart
            case 2: event = .userStop
            case 3: event = .userRestart
            case 4: event = .infoAnswered(step: stepID(), info())
            case 5: event = .upgradeFinished(step: stepID(), error: chance(2) ? "refused" : nil)
            case 6:
                // Mostly the version `daemon info` reported for the daemon listened to.
                var version = pick(Self.versions) ?? "0.12.2"
                if case .loop(_, .listen(let r)) = model.runner, let v = r.version, !chance(4) { version = v }
                event = .stateReceived(step: stepID(), epoch: pick(Self.epochs),
                                       Self.state(version: version, configError: chance(4) ? "bad" : nil, api: chance(6) ? nil : Health.minimumAPI))
            case 7: event = .connectionFailed(step: stepID(), refused: chance(2), message: "refused")
            default: event = .commandFinished(commandID())
            }

            let before = model
            let upgradedBefore = upgradedVersions
            let (stoppedBefore, startAskedBefore, failedConfigBefore) = (userStopped, startAsked, failedConfig)
            let effects = model.reduce(event)
            trace.append("\(step): \(event)\n    -> \(effects)\n    phase \(model.phase), intent \(model.intent), runner \(model.runner)")
            func fail(_ what: String) -> String {
                "seed \(seed): \(what)\n" + trace.joined(separator: "\n")
            }
            let unchanged = "\(before)" == "\(model)" && effects.isEmpty
            var starts = 0, loopSteps = 0
            for effect in effects {
                switch effect {
                case let .query(id, start, _):
                    issued.append(id)
                    loopSteps += 1
                    if start { starts += 1 }
                case .upgrade(let id), .listen(let id, _):
                    issued.append(id)
                    loopSteps += 1
                case .command(let id, _):
                    issued.append(id)
                    commands.insert(id)
                case .applyState, .clearServers, .daemonRestarted:
                    break
                }
            }

            // Only the answer the loop waits for, or a command that runs, changes anything.
            var finished = false
            switch event {
            case .infoAnswered(let id, _), .upgradeFinished(let id, _), .stateReceived(let id, _, _), .connectionFailed(let id, _, _):
                if id != before.awaitedStep, !unchanged { return fail("step \(id) was not the one waited for") }
            case .commandFinished(let id):
                finished = commands.remove(id) != nil
                if !finished, !unchanged { return fail("command \(id) was not running") }
            case .launched, .userStart, .userStop, .userRestart:
                break
            }
            /// Commands run after this event, as the effects say.
            let pending = !commands.isEmpty
            // The loop starts again exactly once, when the last command finishes.
            if finished, !pending,
               !effects.contains(where: { if case .query(_, false, _) = $0 { true } else { false } }) || loopSteps != 1 {
                return fail("the last command did not start the loop exactly once")
            }

            // No step of the loop runs, and no daemon starts, while a command does.
            if pending, loopSteps > 0 { return fail("a loop step started while a command runs") }

            // A daemon starts only for a not-running answer to a check.
            let accepted = { (id: Int) in id == before.awaitedStep }
            if starts > 0 {
                guard case let .infoAnswered(id, .notRunning(stopped, configError, date)) = event, accepted(id),
                      case .loop(_, .info(start: false)) = before.runner else {
                    return fail("a start not asked by a check that found no daemon")
                }
                if userStopped { return fail("a start after the user stopped the daemon") }
                if stopped, !startAsked { return fail("a start of a daemon stopped on purpose") }
                if configError != nil, let failedConfig, failedConfig == date, !startAsked {
                    return fail("a second start for a config that failed")
                }
                startAsked = false
            }

            // An upgrade in place at most once per version.
            if effects.contains(where: { if case .upgrade = $0 { true } else { false } }) {
                guard case let .infoAnswered(_, .running(r)) = event, let v = r.version else { return fail("an upgrade without a version") }
                if !upgradedVersions.insert(v).inserted { return fail("upgraded \(v) twice") }
            }

            // The restart notification on a new epoch only.
            if case let .stateReceived(id, epoch, state) = event, state.daemon.drivable, case .loop(id, .listen) = before.runner {
                let restarted = effects.contains(where: { if case .daemonRestarted = $0 { true } else { false } })
                if restarted != (lastEpoch != nil && lastEpoch != epoch) { return fail("restart notification \(restarted) for epoch \(epoch)") }
                lastEpoch = epoch
            }

            // Servers go only once the daemon is known not to run.
            if effects.contains(where: { if case .clearServers = $0 { true } else { false } }) {
                switch model.phase {
                case .stopped, .notRunning: break
                default: return fail("servers cleared in \(model.phase)")
                }
            }

            // The API only for the daemon the loop listens to.
            if let api = model.api {
                guard case .loop(_, .listen(let r)) = model.runner, r.api == api else { return fail("an API while not listening") }
            }

            // While a command runs, no banner offers a restart.
            if pending, let b = model.banner(bundledVersion: "0.12.2"), b != .stopped {
                return fail("banner \(b) while a command runs")
            }

            // What each event asks of the daemon and the loop.
            switch event {
            case .launched:
                if case .idle = before.runner {
                    if !isQuery(effects, start: false, after: 0) { return fail("launching did not look for the daemon") }
                } else if !unchanged {
                    return fail("a second launch changed something")
                }
            case .userStop:
                guard effects.count == 2, case .clearServers = effects[0], case .command(_, ["daemon", "stop"]) = effects[1],
                      model.phase == .stopped else {
                    return fail("Stop did not clear the servers and stop the daemon")
                }
            case .userRestart:
                guard effects.count == 1, case .command(_, ["daemon", "restart"]) = effects[0], model.phase == .connecting else {
                    return fail("Restart did not restart the daemon")
                }
            case .userStart:
                if case .connected = before.phase {
                    if !unchanged { return fail("Start with a daemon connected changed something") }
                    break
                }
                if case .loop(_, .upgrade) = before.runner { break }
                if model.phase != .connecting { return fail("Start left the phase \(model.phase)") }
                if case .commands = before.runner {
                    if !effects.isEmpty { return fail("Start during a command did more than wait for it") }
                } else if !isQuery(effects, start: false, after: 0) {
                    return fail("Start did not look for the daemon")
                }
            case let .infoAnswered(id, .running(r)) where accepted(id):
                guard case .loop(_, .info) = before.runner else { break }
                switch model.phase {
                case .stopped, .notRunning: return fail("a running daemon left the phase \(model.phase)")
                default: break
                }
                if !r.verified {
                    guard model.phase == .refused(version: r.version), isQuery(effects, start: false, after: backoff) else {
                        return fail("an unverified daemon was not refused and tried again after \(backoff)")
                    }
                    backoff = min(backoff * 2, Model.longestWait)
                } else if r.outdated, let v = r.version, !upgradedBefore.contains(v) {
                    guard effects.count == 1, case .upgrade = effects[0], model.phase == .connecting else {
                        return fail("the outdated daemon \(v) was not upgraded")
                    }
                } else {
                    guard effects.count == 1, case .listen(_, let api) = effects[0], api == r.api else {
                        return fail("the events of \(r.api.base) were not followed")
                    }
                }
            case let .infoAnswered(id, .notRunning(stopped, configError, date)) where accepted(id):
                guard case .loop(_, .info(let started)) = before.runner else { break }
                let startWanted = !started && !stoppedBefore
                    && (startAskedBefore || (!stopped && !(configError != nil && failedConfigBefore == date)))
                if startWanted {
                    if !isQuery(effects, start: true, after: 0) { return fail("a daemon that should start was not started") }
                    break
                }
                guard effects.count == 2, case .clearServers = effects[0], isQuery([effects[1]], start: false, after: Model.notRunningWait) else {
                    return fail("no daemon running did not clear the servers and check again")
                }
                let phase: Model.Phase = if started, let configError {
                    .notRunning(configError: configError)
                } else if stopped || stoppedBefore {
                    .stopped
                } else {
                    .notRunning(configError: configError)
                }
                if model.phase != phase { return fail("no daemon running gave the phase \(model.phase), not \(phase)") }
            case let .upgradeFinished(id, error) where accepted(id):
                guard case .loop(_, .upgrade(let version)) = before.runner else { break }
                upgradeFailure = error.map { Model.UpgradeFailure(version: version, message: $0) }
                if !isQuery(effects, start: false, after: 0) { return fail("the loop did not go on after an upgrade") }
            case let .stateReceived(id, _, state) where accepted(id) && !state.daemon.drivable:
                guard case .loop(_, .listen) = before.runner else { break }
                guard model.phase == .refused(version: state.daemon.version), isQuery(effects, start: false, after: backoff) else {
                    return fail("a daemon below the minimum API gave \(model.phase) and \(effects), not refused after \(backoff)")
                }
                backoff = min(backoff * 2, Model.longestWait)
            case let .stateReceived(id, epoch, state) where accepted(id):
                guard case .loop(_, .listen(let r)) = before.runner else { break }
                let session = Model.Session(api: r.api, epoch: epoch, version: state.daemon.version,
                                            configError: state.config.error, newer: r.newer)
                guard model.phase == .connected(session), case .applyState? = effects.first else {
                    return fail("a state did not connect \(session)")
                }
            case let .connectionFailed(id, refused, message) where accepted(id):
                if case .connected = before.phase { backoff = Model.shortestWait }
                let version: String? = if case .loop(_, .listen(let r)) = before.runner { r.version } else { nil }
                let phase: Model.Phase = refused ? .refused(version: version) : .unreachable(message)
                guard model.phase == phase, isQuery(effects, start: false, after: backoff) else {
                    return fail("a failure gave \(model.phase) and \(effects), not \(phase) after \(backoff)")
                }
                backoff = min(backoff * 2, Model.longestWait)
            default:
                break
            }
            if case .userRestart = event { upgradeFailure = nil }

            // The banner and the window's status follow the phase.
            let bundled = "0.12.2"
            let banner = model.banner(bundledVersion: bundled)
            switch model.phase {
            case .connecting:
                if banner != nil || model.status != .connecting { return fail("connecting shows \(String(describing: banner))") }
            case .stopped:
                if banner != .stopped || model.status != .stopped { return fail("stopped shows \(String(describing: banner))") }
            case .notRunning(let err?):
                if banner != .configError(err) || model.status != .configError(err) { return fail("a config error shows \(String(describing: banner))") }
            case .notRunning(nil):
                if banner != .starting(Model.notRunningMessage) || model.status != .unreachable(Model.notRunningMessage) {
                    return fail("no daemon shows \(String(describing: banner))")
                }
            case .unreachable(let msg):
                if banner != .starting(msg) || model.status != .unreachable(msg) { return fail("unreachable shows \(String(describing: banner))") }
            case .refused(let v):
                if banner != .refused(version: v) || model.status != .unreachable(Model.refusedMessage) {
                    return fail("refused shows \(String(describing: banner))")
                }
            case .connected(let s):
                let want: Model.Banner? = if let err = s.configError {
                    .configError(err)
                } else if Model.versionsDiffer(s.version, bundled) {
                    s.newer ? .newer(version: s.version)
                        : .differs(version: s.version, upgradeFailure: upgradeFailure?.version == s.version ? upgradeFailure?.message : nil)
                } else {
                    nil
                }
                if banner != want || model.status != .connected { return fail("connected shows \(String(describing: banner)), not \(String(describing: want))") }
            }

            // What the test knows of the user's intent and the failed config.
            switch event {
            case .userStop:
                userStopped = true
                startAsked = false
            case .userStart:
                if case .connected = before.phase { break }
                if case .loop(_, .upgrade) = before.runner {
                    if !unchanged { return fail("a Start cut an upgrade in place short") }
                    break
                }
                userStopped = false
                startAsked = true
                failedConfig = nil
            case .userRestart:
                userStopped = false
                startAsked = false
            case let .infoAnswered(id, answer) where accepted(id):
                guard case .loop(_, .info(let started)) = before.runner else { break }
                switch answer {
                case .running:
                    userStopped = false
                    startAsked = false
                    if started { failedConfig = nil }
                case let .notRunning(_, configError, date):
                    if started { failedConfig = configError != nil ? date : nil }
                }
            default:
                break
            }
        }
        return nil
    }
}
