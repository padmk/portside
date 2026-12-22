import Foundation

// JSON shapes from the daemon, declared in Go in internal/api. Only the
// fields the app uses are decoded.

// Mirrors api.State (internal/api).
struct DaemonState: Decodable {
    let daemon: Health
    let config: ConfigInfo
    /// The servers, read only from a daemon whose API the app drives
    /// (`Health.drivable`); empty from an older one, which the app does not show.
    let servers: [Server]
    /// For each group the servers are in ("" for those without one), how
    /// many members each group action applies to, as the daemon picks them.
    let groupActions: [String: GroupActions]?
    let docker: DockerState?
    /// The daemon-wide connection to another computer, which the dashboard shows instead of this one.
    let remote: RemoteInfo?
    /// Devices paired with this computer (see internal/share/presence.go).
    let paired: [PairedDevice]?

    private enum CodingKeys: String, CodingKey {
        case daemon, config, servers, groupActions, docker, remote, paired
    }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        daemon = try c.decode(Health.self, forKey: .daemon)
        config = try c.decode(ConfigInfo.self, forKey: .config)
        servers = daemon.drivable ? try c.decode([Server].self, forKey: .servers) : []
        groupActions = daemon.drivable ? try c.decodeIfPresent([String: GroupActions].self, forKey: .groupActions) : nil
        docker = try c.decodeIfPresent(DockerState.self, forKey: .docker)
        remote = try c.decodeIfPresent(RemoteInfo.self, forKey: .remote)
        paired = try c.decodeIfPresent([PairedDevice].self, forKey: .paired)
    }
}

/// How many members of a group each group action applies to
/// (`GroupActions` in internal/api/view.go).
struct GroupActions: Decodable, Equatable {
    let start: Int
    let stop: Int
}

struct PairedDevice: Decodable {
    let id: String
    let name: String
    /// When the daemon announced the device's current connection; each new
    /// value is one notification.
    let since: String?
}

struct RemoteInfo: Decodable, Hashable {
    struct Peer: Decodable, Hashable {
        let name: String
        let dnsName: String
        let label: String
    }

    let peer: Peer
    let localPort: Int
    let since: String
    let status: String
}

struct DockerState: Decodable {
    let containers: [Container]?
}

struct Container: Decodable, Hashable {
    let name: String
    let service: String?
    let state: String
    let health: String?
    /// Servers this container needs attention for; the daemon decides.
    let issueFor: [String]?

    /// The compose service it runs, else its name.
    var shortName: String { service ?? name }

    /// What is wrong with it, in a word.
    var problem: String {
        if state == "restarting" { return "restarting" }
        if state == "running" && health == "unhealthy" { return "unhealthy" }
        return "crashed"
    }
}

// Mirrors api.Daemon (internal/api).
struct Health: Decodable {
    let version: String
    /// The API version the daemon serves; absent from one older than API versions.
    let api: Int?
    /// Set by daemons that take `{"usage": bool}` on the events stream.
    let idleSampleIntervalMs: Int?

    /// The oldest daemon API (`APIVersion` in internal/api/version.go)
    /// the app reads and drives. An older daemon needs a restart or an
    /// upgrade, which `DaemonModel` offers instead of showing its servers.
    static let minimumAPI = 2

    /// Whether the app reads and drives this daemon.
    var drivable: Bool { (api ?? 0) >= Self.minimumAPI }
}

// Mirrors api.ConfigInfo (internal/api).
struct ConfigInfo: Decodable {
    let path: String
    let error: String?
    let notify: Bool?
}

/// The process holding a server's port (`ports.Listener`).
struct PortHolder: Decodable, Hashable {
    let port: Int?
    let pid: Int?
    let command: String?
    /// The process's identity token, opaque to clients, which a kill
    /// action names it by when echoed back.
    let start: String?

    /// Whether the daemon names the process well enough to stop it.
    var known: Bool { (pid ?? 0) > 0 && !(start ?? "").isEmpty }
}

/// The status a client shows for a server (`Display` in
/// internal/api/view.go): its status, or `external`, `unready` or
/// `done`, which the status alone does not tell.
enum DisplayStatus: Hashable {
    case running, unready, starting, stopping, stopped, crashed, blocked, exited, done, external
    /// A status of a newer daemon.
    case unknown(String)

    init(_ raw: String) {
        switch raw {
        case "running": self = .running
        case "unready": self = .unready
        case "starting": self = .starting
        case "stopping": self = .stopping
        case "stopped": self = .stopped
        case "crashed": self = .crashed
        case "blocked": self = .blocked
        case "exited": self = .exited
        case "done": self = .done
        case "external": self = .external
        default: self = .unknown(raw)
        }
    }
}

extension DisplayStatus {
    /// The status in words.
    var label: String {
        switch self {
        case .running: return "running"
        case .unready: return "not responding"
        case .starting: return "starting"
        case .stopping: return "stopping"
        case .crashed: return "crashed"
        case .blocked: return "blocked"
        case .exited: return "exited"
        case .done: return "done"
        case .external: return "external"
        case .stopped: return "stopped"
        case .unknown(let raw): return raw
        }
    }
}

extension DisplayStatus: Decodable {
    init(from decoder: Decoder) throws {
        self.init(try decoder.singleValueContainer().decode(String.self))
    }
}

// Mirrors api.View (internal/api).
/// A server as the daemon sends it: its fields and what the daemon decides
/// for it (`Rules`), both read through dynamic member lookup.
@dynamicMemberLookup
struct Server: Decodable, Identifiable, Hashable {
    struct Fields: Decodable, Hashable {
        let name: String
        let group: String?
        let dirDisplay: String
        let port: Int
        let url: String?
        let alias: String?
        let note: String?
        let external: PortHolder?
        let stale: Bool?
        let cpu: Double
        let mem: Int64
        let exitedAt: String?
        /// True while a crashed or exited server waits for an automatic restart.
        let restartPending: Bool?
        /// The computer whose server holds this port through a forward, if any.
        let forwardedFrom: String?
        /// Whether the project has an icon the daemon serves at /api/servers/<name>/icon.
        let hasIcon: Bool?
        /// May be reachable from the network although the config does not set `lan = true`.
        let networkWarning: Bool?
        /// A task (`oneshot = true`), which runs to completion.
        let oneshot: Bool?
    }

    /// What the daemon decides for the server (View in internal/api/view.go;
    /// the offers come from the lifecycle loop's view), which every daemon
    /// the app drives sends.
    struct Rules: Decodable, Hashable {
        let display: DisplayStatus
        /// A process runs, stops, or starts with its process launched; a
        /// start still waiting for its dependencies has none.
        let hasProcess: Bool
        /// The process runs and is not stopping: its address opens.
        let isUp: Bool
        /// The daemon takes a start and it has something to do: no process
        /// runs, no start is under way and nothing stops.
        let canStart: Bool
        /// A process runs that is not stopping, a start, restart or
        /// automatic restart is to follow, which the stop cancels, or a
        /// process outlived its stop's deadline.
        let canStop: Bool
        /// The process runs and the daemon takes a restart now: not while
        /// the server or a server it depends on is starting, stopping or
        /// restarting.
        let canRestart: Bool
        /// Another process holds the port of a server waiting for its
        /// automatic restart or retry: taking the port over starts it.
        let heldWhileRetrying: Bool
    }

    let fields: Fields
    let rules: Rules

    init(from decoder: Decoder) throws {
        fields = try Fields(from: decoder)
        rules = try Rules(from: decoder)
    }

    subscript<T>(dynamicMember path: KeyPath<Fields, T>) -> T { fields[keyPath: path] }
    subscript<T>(dynamicMember path: KeyPath<Rules, T>) -> T { rules[keyPath: path] }

    var id: String { fields.name }

    /// Whether the daemon restarts it on its own, so its crash is not final.
    var waitsForRestart: Bool { fields.restartPending == true }
}

/// What `daemon info` reports (see internal/cli/daemoncmds.go).
struct DaemonInfo: Decodable {
    let running: Bool?
    /// False when the daemon answering cannot prove it holds the token (one from before verified requests).
    let verified: Bool?
    let url: String?
    let version: String?
    let config: String?
    let stateDir: String?
    let tokenFile: String?
    /// The daemon was stopped on purpose and nothing started it since.
    let stopped: Bool?
    /// The config file does not load, so no daemon can start.
    let configError: String?
    /// The verified daemon runs a release newer than the bundled helper, so
    /// restarting it from this app would be a downgrade, which is refused.
    let newer: Bool?

    /// The API token, read from its private file (never passed through argv or logs).
    var token: String? {
        guard let tokenFile, let s = try? String(contentsOfFile: tokenFile, encoding: .utf8) else { return nil }
        let t = s.trimmingCharacters(in: .whitespacesAndNewlines)
        return t.isEmpty ? nil : t
    }
}

enum DaemonError: LocalizedError {
    case helperMissing
    case failed(String)
    /// What answers on the daemon's port cannot prove it holds this account's token.
    case unverified
    /// The daemon refused this app's signed requests.
    case refused

    var errorDescription: String? {
        switch self {
        case .helperMissing: return "The bundled command-line tool is missing from the app."
        case .failed(let msg): return msg
        case .unverified:
            return "What answers on the daemon's port cannot prove it is your daemon."
        case .refused:
            return "The daemon does not accept this app's requests."
        }
    }

    /// The daemon answers but this app cannot talk to it; a restart replaces a daemon too old for this app.
    var needsRestart: Bool {
        switch self {
        case .unverified, .refused: return true
        default: return false
        }
    }
}

/// Runs the bundled `portside` binary.
enum DaemonCLI {
    static var helperURL: URL {
        Bundle.main.bundleURL.appendingPathComponent("Contents/Helpers/portside")
    }

    struct Output {
        let status: Int32
        let stdout: Data
        let stderr: String
    }

    /// Runs the helper with arguments and returns its exit status and output.
    static func exec(_ args: [String]) async throws -> Output {
        try await exec(helper: helperURL, args)
    }

    /// Runs the executable at `url` with arguments; cancelling the calling
    /// task keeps it from starting or terminates it.
    static func exec(helper url: URL, _ args: [String]) async throws -> Output {
        guard FileManager.default.isExecutableFile(atPath: url.path) else { throw DaemonError.helperMissing }
        let launch = CancellableLaunch()
        let p = launch.process
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { cont in
            p.executableURL = url
            p.arguments = args
            let out = Pipe(), err = Pipe()
            p.standardOutput = out
            p.standardError = err
            p.standardInput = FileHandle.nullDevice
            // Both pipes are read while the helper runs: a helper that fills
            // one would otherwise block before it exits and never finish.
            let done = DispatchGroup()
            let output = DrainedOutput()
            done.enter()
            p.terminationHandler = { _ in done.leave() }
            var failure: Error?
            do {
                if try !launch.run() { failure = CancellationError() }
            } catch {
                failure = error
            }
            if let failure {
                // No process ends, so nothing else would leave the group.
                p.terminationHandler = nil
                done.leave()
                cont.resume(throwing: failure)
                return
            }
            output.drain(out.fileHandleForReading, into: \.stdout, group: done)
            output.drain(err.fileHandleForReading, into: \.stderr, group: done)
            done.notify(queue: .global()) {
                let msg = String(data: output.stderr, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
                cont.resume(returning: Output(status: launch.process.terminationStatus, stdout: output.stdout, stderr: msg))
            }
            }
        } onCancel: {
            // A cancelled call must not keep going (e.g. start a daemon the user just stopped).
            launch.cancel()
        }
    }

    /// A helper's output, each stream read to its end on its own thread;
    /// the group's notify orders the reads before the result is used.
    private final class DrainedOutput: @unchecked Sendable {
        var stdout = Data()
        var stderr = Data()

        func drain(_ handle: FileHandle, into field: ReferenceWritableKeyPath<DrainedOutput, Data>, group: DispatchGroup) {
            group.enter()
            DispatchQueue.global().async {
                self[keyPath: field] = handle.readDataToEndOfFile()
                group.leave()
            }
        }
    }

    /// A helper process and whether its call was cancelled, decided under one
    /// lock: a cancel before the launch keeps it from starting, one after it
    /// terminates the process.
    private final class CancellableLaunch: @unchecked Sendable {
        let process = Process()
        private let lock = NSLock()
        private var cancelled = false
        private var launched = false

        /// Starts the process unless the call was cancelled; false when it was.
        func run() throws -> Bool {
            lock.lock()
            defer { lock.unlock() }
            if cancelled { return false }
            try process.run()
            launched = true
            return true
        }

        func cancel() {
            lock.lock()
            defer { lock.unlock() }
            cancelled = true
            if launched, process.isRunning { process.terminate() }
        }
    }

    /// Runs the helper with arguments and returns stdout; a failure throws its message.
    static func run(_ args: [String]) async throws -> Data {
        let out = try await exec(args)
        guard out.status == 0 else {
            throw DaemonError.failed(out.stderr.isEmpty ? "portside \(args.joined(separator: " ")) failed" : out.stderr)
        }
        return out.stdout
    }

    /// Exit statuses of `daemon info` that still print its JSON:
    /// `infoNotRunning` and `infoConfigError` in internal/cli/daemoncmds.go.
    private static let infoNotRunning: Int32 = 3
    private static let infoConfigError: Int32 = 4

    /// Where the daemon listens. With `start` it starts one if needed;
    /// otherwise it only reports a running daemon. A daemon that is not
    /// running or a config that does not load is an answer, not an error.
    static func info(start: Bool) async throws -> DaemonInfo {
        let out = try await exec(start ? ["daemon", "info"] : ["daemon", "info", "--no-start"])
        guard [0, infoNotRunning, infoConfigError].contains(out.status), let info = try? JSONDecoder().decode(DaemonInfo.self, from: out.stdout) else {
            throw DaemonError.failed(out.stderr.isEmpty ? "Could not start the daemon." : out.stderr)
        }
        return info
    }

    static func bundledVersion() async -> String? {
        guard let data = try? await run(["version"]), let s = String(data: data, encoding: .utf8) else { return nil }
        // "portside 0.1.0 (darwin/arm64)"
        let parts = s.split(separator: " ")
        return parts.count >= 2 ? String(parts[1]) : nil
    }
}

struct APIClient: Equatable {
    let base: URL
    let token: String?

    /// How long a request refused by a restarting daemon is sent again.
    static let restartWait: TimeInterval = 10

    /// Sends a signed request to a daemon that proved itself and checks the
    /// proof on its reply. A request refused for an old epoch (the daemon
    /// restarted) is sent once more after a new handshake. A proven refusal
    /// comes back as the reply; an unproven one throws `refused` without
    /// showing its words, and a daemon that cannot prove itself throws.
    func send(within wait: TimeInterval = Self.restartWait, _ make: () throws -> URLRequest) async throws -> (Data, HTTPURLResponse) {
        var retried = false
        // A restarting daemon's port refuses connections for a moment: a
        // refused request is sent again until this deadline, which is
        // checked before every attempt.
        let restart = Date().addingTimeInterval(wait)
        var refusal: URLError?
        while true {
            if let refusal, Date() >= restart { throw refusal }
            let epoch: String
            let data: Data
            let resp: URLResponse
            var req: URLRequest
            let challenge: String
            do {
                epoch = try await DaemonHandshake.shared.epoch(base: base, token: token)
                req = try make()
                // A cached reply carries the proof for an earlier challenge.
                req.cachePolicy = .reloadIgnoringLocalCacheData
                guard let c = RequestSigner.sign(&req, token: token, epoch: epoch) else { throw DaemonError.unverified }
                challenge = c
                (data, resp) = try await DaemonSession.shared.data(for: req)
            } catch let error as URLError where error.code == .cannotConnectToHost && Date() < restart {
                refusal = error
                try await Task.sleep(for: .seconds(min(0.25, max(0, restart.timeIntervalSinceNow))))
                continue
            }
            guard let http = resp as? HTTPURLResponse else { throw DaemonError.failed("No reply from the daemon") }
            let proven = RequestSigner.provenReply(http, body: data, token: token, challenge: challenge) != nil
            if http.statusCode == 401, !proven {
                if !retried, await DaemonHandshake.shared.renewed(base: base, token: token, after: epoch) {
                    retried = true
                    continue
                }
                throw DaemonError.refused
            }
            guard proven else {
                await DaemonHandshake.shared.forget(base)
                throw DaemonError.unverified
            }
            return (data, http)
        }
    }

    /// A single-use link that signs a browser (or the dashboard window) in.
    /// The link is on 127.0.0.1; the daemon forwards it to the dashboard's
    /// own host (<label>.localhost), which the reply names separately.
    struct SignInLink {
        let url: URL
        let dashboardHost: String
    }

    func signInLink(next: String) async throws -> SignInLink {
        let (data, http) = try await send { try postRequest("api/auth/code", body: ["next": next]) }
        guard http.statusCode == 200, let obj = try JSONSerialization.jsonObject(with: data) as? [String: Any],
              let s = obj["url"] as? String, let url = URL(string: s), url.host == "127.0.0.1",
              let d = obj["dashboard"] as? String, let host = URL(string: d)?.host, host.hasSuffix(".localhost") else {
            throw DaemonError.failed("Could not create a sign-in link")
        }
        return SignInLink(url: url, dashboardHost: host)
    }

    /// A POST to `path` with a JSON body, if any.
    private func postRequest(_ path: String, body: [String: Any]?, timeout: TimeInterval? = nil) throws -> URLRequest {
        var req = URLRequest(url: base.appendingPathComponent(path))
        req.httpMethod = "POST"
        if let timeout { req.timeoutInterval = timeout }
        if let body {
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try JSONSerialization.data(withJSONObject: body)
        }
        return req
    }

    /// The body of a GET that answered 200.
    func get(_ path: String) async throws -> Data {
        let (data, http) = try await send { URLRequest(url: base.appendingPathComponent(path)) }
        guard http.statusCode == 200 else { throw DaemonError.failed("Request failed (\(http.statusCode))") }
        return data
    }

    @discardableResult
    func post(_ path: String, body: [String: Any]? = nil) async throws -> Data {
        let (data, http) = try await send { try postRequest(path, body: body, timeout: 120) }
        if http.statusCode >= 400 {
            let msg = (try? JSONSerialization.jsonObject(with: data) as? [String: Any])?["error"] as? String
            throw DaemonError.failed(msg ?? "Request failed (\(http.statusCode))")
        }
        return data
    }

    /// How a kill action ended (`POST /api/listeners/kill`).
    enum FreeResult: Equatable {
        /// The port is free.
        case free
        /// The process holding the port now, possibly a new one.
        case busy(PortHolder)
    }

    /// Asks the daemon to free the port `holder` holds, with SIGKILL when
    /// `force`. The daemon checks that the same process (pid and start
    /// time) still holds the port right before it signals, never escalates
    /// by itself and starts nothing.
    func freePort(_ holder: PortHolder, port: Int, force: Bool) async throws -> FreeResult {
        // Mirrors api.KillRequest and, below, api.KillReply (internal/api).
        let body: [String: Any] = ["port": port, "pid": holder.pid ?? 0, "start": holder.start ?? "", "force": force]
        let (data, http) = try await send { try postRequest("api/listeners/kill", body: body, timeout: 60) }
        return try Self.freeResult(port: port, status: http.statusCode, data: data)
    }

    static func freeResult(port: Int, status: Int, data: Data) throws -> FreeResult {
        struct Reply: Decodable {
            let code: String?
            let error: String?
            let holder: PortHolder?
        }
        let reply = try? JSONDecoder().decode(Reply.self, from: data)
        if status == 200, reply?.code == "free", reply?.error == nil { return .free }
        if status == 409, reply?.code == "port_busy", let h = reply?.holder, h.port == port, h.known { return .busy(h) }
        throw DaemonError.failed(reply?.error ?? "Request failed (\(status))")
    }
}
