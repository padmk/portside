import Foundation

/// A row always carries the computer that supplied it, including in an open context menu.
enum MenuComputer: Hashable {
    case local
    case peer(RemoteInfo)

    var isLocal: Bool { self == .local }

    var machine: String {
        switch self {
        case .local: return ""
        case .peer(let remote): return remote.peer.dnsName
        }
    }

    var apiPath: String {
        switch self {
        case .local: return "api"
        case .peer: return "api/peer/" + machine
        }
    }

    private static let localTitle = ProcessInfo.processInfo.hostName.components(separatedBy: ".")[0] + " · Local"

    var title: String {
        switch self {
        case .local: return Self.localTitle
        case .peer(let remote): return remote.peer.name
        }
    }

    func available(with current: RemoteInfo?) -> Bool {
        switch self {
        case .local: return true
        case .peer(let remote): return remote.status == "open" && remote == current
        }
    }

    func route(_ name: String, terminal: Bool) -> String {
        "/@" + machine + "/" + name + (terminal ? "/terminal" : "")
    }

    func browserURL(_ server: Server) -> String? {
        server.isUp ? alias(server) : nil
    }

    /// The peer supplies only the project path. Never open its host, credentials or port.
    func alias(_ server: Server) -> String? {
        guard case .peer(let remote) = self else { return server.alias }
        guard let raw = server.alias, let source = URLComponents(string: raw),
              source.scheme == "http" || source.scheme == "https",
              source.host != nil, Self.validLabel(server.name), Self.validLabel(remote.peer.label),
              (1...65535).contains(remote.localPort) else { return nil }
        var link = URLComponents()
        link.scheme = "http"
        link.host = server.name + "." + remote.peer.label + ".localhost"
        if remote.localPort != 80 { link.port = remote.localPort }
        link.percentEncodedPath = source.percentEncodedPath
        link.percentEncodedQuery = source.percentEncodedQuery
        link.percentEncodedFragment = source.percentEncodedFragment
        return link.string
    }

    static func validLabel(_ name: String) -> Bool {
        name.wholeMatch(of: #/[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?/#) != nil
    }
}

struct MenuList {
    let servers: [Server]
    let groups: [String: GroupActions]
    let issues: [String: [Container]]

    init(_ servers: [Server], groups: [String: GroupActions], issues: [String: [Container]]) {
        self.servers = servers.sorted { a, b in
            a.isUp != b.isUp ? a.isUp : a.name < b.name
        }
        self.groups = groups
        self.issues = issues
    }

    /// The relay replaces the remote field with the local connection's identity.
    static func peerFrame(_ data: Data, expected: RemoteInfo) throws -> MenuList {
        let state = try JSONDecoder().decode(DaemonState.self, from: data)
        guard MenuComputer.peer(expected).available(with: state.remote),
              state.daemon.drivable, state.servers.allSatisfy({ MenuComputer.validLabel($0.name) }),
              Set(state.servers.map(\.name)).count == state.servers.count else {
            throw DaemonError.failed("Cannot show this computer’s servers.")
        }
        return MenuList(state.servers, groups: state.groupActions ?? [:], issues: state.menuIssues)
    }
}

extension DaemonState {
    var menuIssues: [String: [Container]] {
        var issues: [String: [Container]] = [:]
        for c in docker?.containers ?? [] {
            for name in c.issueFor ?? [] { issues[name, default: []].append(c) }
        }
        return issues
    }
}
