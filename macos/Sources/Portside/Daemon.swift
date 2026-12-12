import Foundation

// JSON shapes from the daemon (see internal/server/routes.go and
// internal/supervisor/view.go). Only the fields the app uses are decoded.

struct DaemonState: Decodable {
    let daemon: Health
    let config: ConfigInfo
    /// The servers, read only from a daemon whose API the app drives
    /// (`Health.drivable`); empty from an older one, which the app does not show.
    let servers: [Server]
    let groups: [String]?
    /// For each group the servers are in ("" for those without one), how
    /// many members each group action applies to, as the daemon picks them.
    let groupActions: [String: GroupActions]?
    let docker: DockerState?
    /// The daemon-wide connection to another computer, which the dashboard shows instead of this one.
    let remote: RemoteInfo?
    /// Devices paired with this computer (see internal/share/presence.go).
    let paired: [PairedDevice]?

    private enum CodingKeys: String, CodingKey {
        case daemon, config, servers, groups, groupActions, docker, remote, paired
    }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        daemon = try c.decode(Health.self, forKey: .daemon)
        config = try c.decode(ConfigInfo.self, forKey: .config)
        servers = daemon.drivable ? try c.decode([Server].self, forKey: .servers) : []
        groups = try c.decodeIfPresent([String].self, forKey: .groups)
        groupActions = daemon.drivable ? try c.decodeIfPresent([String: GroupActions].self, forKey: .groupActions) : nil
        docker = try c.decodeIfPresent(DockerState.self, forKey: .docker)
        remote = try c.decodeIfPresent(RemoteInfo.self, forKey: .remote)
        paired = try c.decodeIfPresent([PairedDevice].self, forKey: .paired)
    }
}

/// How many members of a group each group action applies to
/// (`GroupActions` in internal/supervisor/view.go).
struct GroupActions: Decodable, Equatable {
    let start: Int
    let stop: Int
    let restart: Int

    static let none = GroupActions(start: 0, stop: 0, restart: 0)
}

struct PairedDevice: Decodable {
    let id: String
    let name: String
    /// When the daemon announced the device's current connection; each new
    /// value is one notification.
    let since: String?
}

struct RemoteInfo: Decodable, Equatable {
    struct Peer: Decodable, Equatable {
        let name: String
    }

    struct Mirror: Decodable, Equatable {
        let port: Int
        let state: String
    }

    let peer: Peer
    let mirrors: [Mirror]?

    /// Whether the other computer's port is forwarded to the same port here.
    func mirrors(_ port: Int) -> Bool {
        port > 0 && (mirrors ?? []).contains { $0.port == port && $0.state == "mirrored" }
    }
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
        if state == "restarting" { return L.t("restarting", "restartuje się") }
        if state == "running" && health == "unhealthy" { return L.t("unhealthy", "niesprawny") }
        return L.t("crashed", "padł")
    }
}

struct Health: Decodable {
    let version: String
    /// The API version the daemon serves; absent from one older than API versions.
    let api: Int?
    /// Set by daemons that take `{"usage": bool}` on the events stream.
    let idleSampleIntervalMs: Int?

    /// The oldest daemon API (`APIVersion` in internal/server/apiversion.go)
    /// the app reads and drives. An older daemon needs a restart or an
    /// upgrade, which `DaemonModel` offers instead of showing its servers.
    static let minimumAPI = 2

    /// Whether the app reads and drives this daemon.
    var drivable: Bool { (api ?? 0) >= Self.minimumAPI }
}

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
    /// The process's start time as the daemon identifies it, which a kill
    /// action names it by.
    let start: String?

    /// Whether the daemon names the process well enough to stop it.
    var known: Bool { (pid ?? 0) > 0 && !(start ?? "").isEmpty }
}

/// The status a client shows for a server (`Display` in
/// internal/supervisor/view.go): its status, or `external`, `unready` or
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

extension DisplayStatus: Decodable {
    init(from decoder: Decoder) throws {
        self.init(try decoder.singleValueContainer().decode(String.self))
    }
}

/// A server as the daemon sends it: its fields, read through dynamic member
/// lookup, and what the daemon decides for it (`Rules`).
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
        let enabled: Bool?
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

    /// The answers of the daemon's rules for the server (View's methods in
    /// internal/supervisor/view.go), which every daemon the app drives sends.
    struct Rules: Decodable, Hashable {
        let display: DisplayStatus
        /// A process runs, stops, or starts with its process launched; a
        /// start still waiting for its dependencies has none.
        let hasProcess: Bool
        /// The process runs and is not stopping: its address opens.
        let isUp: Bool
        /// No process runs and no start is under way.
        let canStart: Bool
        /// A process runs that is not stopping, a start is under way, or a
        /// start is to follow, which the stop cancels.
        let canStop: Bool
        /// As `canStop`, except for a stopping server, which a restart under
        /// way already starts again.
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

    var id: String { fields.name }
    var display: DisplayStatus { rules.display }
    var hasProcess: Bool { rules.hasProcess }
    var isUp: Bool { rules.isUp }
    var canStart: Bool { rules.canStart }
    var canStop: Bool { rules.canStop }
    var canRestart: Bool { rules.canRestart }
    var heldWhileRetrying: Bool { rules.heldWhileRetrying }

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
    /// The verified daemon runs a release older than the bundled helper
    /// (the helper compares; development builds never count).
    let outdated: Bool?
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
            return L.t("What answers on the daemon's port cannot prove it is your daemon.",
                       "To, co odpowiada na porcie demona, nie potrafi udowodnić, że jest Twoim demonem.")
        case .refused:
            return L.t("The daemon does not accept this app's requests.", "Demon nie przyjmuje żądań tej aplikacji.")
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
            p.terminationHandler = { proc in
                let data = out.fileHandleForReading.readDataToEndOfFile()
                let errData = err.fileHandleForReading.readDataToEndOfFile()
                let msg = String(data: errData, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
                cont.resume(returning: Output(status: proc.terminationStatus, stdout: data, stderr: msg))
            }
            do {
                if try !launch.run() { cont.resume(throwing: CancellationError()) }
            } catch { cont.resume(throwing: error) }
            }
        } onCancel: {
            // A cancelled call must not keep going (e.g. start a daemon the user just stopped).
            launch.cancel()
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
            throw DaemonError.failed(out.stderr.isEmpty ? L.t("Could not start the daemon.", "Nie udało się uruchomić demona.") : out.stderr)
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

    /// Sends a signed request to a daemon that proved itself and checks the
    /// proof on its reply. A request refused for an old epoch (the daemon
    /// restarted) is sent once more after a new handshake. A proven refusal
    /// comes back as the reply; an unproven one throws `refused` without
    /// showing its words, and a daemon that cannot prove itself throws.
    func send(_ make: () throws -> URLRequest) async throws -> (Data, HTTPURLResponse) {
        var retried = false
        while true {
            let epoch = try await DaemonHandshake.shared.epoch(base: base, token: token)
            var req = try make()
            // A cached reply carries the proof for an earlier challenge.
            req.cachePolicy = .reloadIgnoringLocalCacheData
            guard let challenge = RequestSigner.sign(&req, token: token, epoch: epoch) else { throw DaemonError.unverified }
            let (data, resp) = try await DaemonSession.shared.data(for: req)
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
        let (data, http) = try await send {
            var req = URLRequest(url: base.appendingPathComponent("api/auth/code"))
            req.httpMethod = "POST"
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try JSONSerialization.data(withJSONObject: ["next": next])
            return req
        }
        guard http.statusCode == 200, let obj = try JSONSerialization.jsonObject(with: data) as? [String: Any],
              let s = obj["url"] as? String, let url = URL(string: s), url.host == "127.0.0.1",
              let d = obj["dashboard"] as? String, let host = URL(string: d)?.host, host.hasSuffix(".localhost") else {
            throw DaemonError.failed("Could not create a sign-in link")
        }
        return SignInLink(url: url, dashboardHost: host)
    }

    /// The body of a GET that answered 200.
    func get(_ path: String) async throws -> Data {
        let (data, http) = try await send { URLRequest(url: base.appendingPathComponent(path)) }
        guard http.statusCode == 200 else { throw DaemonError.failed("Request failed (\(http.statusCode))") }
        return data
    }

    @discardableResult
    func post(_ path: String, body: [String: Any]? = nil) async throws -> Data {
        let (data, http) = try await send {
            var req = URLRequest(url: base.appendingPathComponent(path))
            req.httpMethod = "POST"
            req.timeoutInterval = 120
            if let body {
                req.setValue("application/json", forHTTPHeaderField: "Content-Type")
                req.httpBody = try JSONSerialization.data(withJSONObject: body)
            }
            return req
        }
        if http.statusCode >= 400 {
            let msg = (try? JSONSerialization.jsonObject(with: data) as? [String: Any])?["error"] as? String
            throw DaemonError.failed(msg ?? "Request failed (\(http.statusCode))")
        }
        return data
    }

    /// How a kill action ended (`POST /api/listeners/kill`).
    enum FreeResult: Equatable {
        /// The port is free, and the server to start was started.
        case free
        /// The process holding the port then outlasted SIGTERM.
        case busy(PortHolder)
    }

    /// Asks the daemon to free the port `holder` holds, with SIGKILL when
    /// `force`, then to start `thenStart`. The daemon checks that the same
    /// process (pid and start time) still holds the port right before it
    /// signals, and never escalates by itself.
    func freePort(_ holder: PortHolder, port: Int, force: Bool, thenStart: String) async throws -> FreeResult {
        let body: [String: Any] = ["port": port, "pid": holder.pid ?? 0, "start": holder.start ?? "", "force": force, "thenStart": thenStart]
        let (data, http) = try await send {
            var req = URLRequest(url: base.appendingPathComponent("api/listeners/kill"))
            req.httpMethod = "POST"
            req.timeoutInterval = 60
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try JSONSerialization.data(withJSONObject: body)
            return req
        }
        struct Reply: Decodable {
            let code: String?
            let error: String?
            let holder: PortHolder?
        }
        let reply = try? JSONDecoder().decode(Reply.self, from: data)
        if http.statusCode == 200, reply?.error == nil { return .free }
        if reply?.code == "busy", let h = reply?.holder, h.known { return .busy(h) }
        throw DaemonError.failed(reply?.error ?? "Request failed (\(http.statusCode))")
    }
}
