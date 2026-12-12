import SwiftUI

struct ComputerSection: View {
    let store: Store
    let actions: AppActions
    let computer: MenuComputer
    @AppStorage private var collapsed: Bool
    @Environment(\.colorScheme) private var colorScheme
    @State private var hovered: String?
    @State private var feed = Feed.waiting
    @State private var retry = 0

    private enum Feed {
        case waiting
        case ready(MenuList)
        case failed
    }

    init(store: Store, actions: AppActions, computer: MenuComputer) {
        self.store = store
        self.actions = actions
        self.computer = computer
        _collapsed = AppStorage(wrappedValue: false, "menu.collapsed." + computer.machine)
    }

    private var list: MenuList? {
        if computer.isLocal {
            return MenuList(store.servers, groups: store.groupActions, issues: store.containerIssues)
        }
        if case .ready(let list) = feed { return list }
        return nil
    }

    var body: some View {
        let current = list
        VStack(alignment: .leading, spacing: 0) {
            heading(current)
            if !collapsed {
                if let current {
                    if current.servers.isEmpty { message("No servers on this computer") }
                    let firstInactive = current.servers.first(where: { !$0.isUp })?.name
                    ForEach(current.servers) { server in
                        if server.name == firstInactive && current.servers.first?.isUp == true {
                            Divider().padding(.horizontal, 14).padding(.vertical, 4)
                        }
                        row(server, list: current)
                    }
                } else if !computer.available(with: store.remote) {
                    message("Reconnecting…")
                } else if case .failed = feed {
                    HStack {
                        message("Could not load servers")
                        Button("Retry") { retry += 1 }.controlSize(.small)
                    }
                } else {
                    message("Loading servers…")
                }
            }
        }
        .onDisappear {
            hovered = nil
            feed = .waiting
        }
        .task(id: retry) { await followPeer() }
    }

    /// Scoped to the visible section. Its identity changes with the connection.
    private func followPeer() async {
        guard case .peer(let remote) = computer, remote.status == "open", let api = store.api else { return }
        feed = .waiting
        for attempt in 0...3 {
            do {
                try await api.events(path: computer.apiPath + "/events") { _, data in
                    guard !Task.isCancelled, store.remote == remote else { throw CancellationError() }
                    feed = .ready(try MenuList.peerFrame(data, expected: remote))
                }
                return
            } catch {
                guard !Task.isCancelled, store.remote == remote else { return }
                feed = .failed
                if attempt == 3 { return }
                do { try await Task.sleep(for: .seconds(1 << attempt)) } catch { return }
            }
        }
    }

    private func message(_ text: String) -> some View {
        Text(text).font(.callout).foregroundStyle(.secondary).padding(14)
    }

    private func heading(_ list: MenuList?) -> some View {
        HStack(spacing: 8) {
            Button {
                collapsed.toggle()
                hovered = nil
            } label: {
                HStack(spacing: 7) {
                    Image(systemName: collapsed ? "chevron.right" : "chevron.down").frame(width: 10)
                    Image(systemName: computer.isLocal ? "desktopcomputer" : "network")
                    Text(computer.title).lineLimit(1).truncationMode(.middle)
                    Spacer(minLength: 0)
                    if let list {
                        let counted = list.servers.filter { $0.oneshot != true }
                        if !counted.isEmpty {
                            Text("\(counted.filter(\.isUp).count)/\(counted.count) active")
                                .font(.system(size: 11).monospacedDigit()).fixedSize()
                        }
                    }
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .help(collapsed ? "Expand" : "Collapse")
            if let list, !list.servers.isEmpty {
                Menu {
                    Button("Start All on \(computer.title)") { store.bulk("start", on: computer) }
                        .disabled(!list.servers.contains(where: \.canStart))
                    Button("Stop All on \(computer.title)") { store.bulk("stop", on: computer) }
                        .disabled(!list.servers.contains(where: \.canStop))
                    ForEach(list.groups.keys.filter { !$0.isEmpty }.sorted(), id: \.self) { group in
                        if let counts = list.groups[group] {
                            if counts.stop > 0 {
                                Button("Stop \(group)") { store.bulk("stop", on: computer, group: group) }
                            } else if counts.start > 0 {
                                Button("Start \(group)") { store.bulk("start", on: computer, group: group) }
                            }
                        }
                    }
                } label: {
                    Image(systemName: "ellipsis.circle")
                }
                .menuStyle(.button).buttonStyle(.plain).menuIndicator(.hidden).fixedSize()
                .help("Server actions on \(computer.title)")
                .accessibilityLabel("Server actions on \(computer.title)")
            }
            if case .peer(let remote) = computer {
                iconButton("eject", "Disconnect") {
                    Task {
                        guard store.remote == remote else { return }
                        _ = await store.disconnectRemote()
                    }
                }
            }
        }
        .font(.system(size: 12, weight: .semibold))
        .foregroundStyle(computer.isLocal ? Color.primary : colorScheme == .dark ? Color.purple : Color.purple.mix(with: .black, by: 0.32))
        .padding(.horizontal, 14)
        .frame(height: 34)
        .background(computer.isLocal ? Color.primary.opacity(0.045) : Color.purple.opacity(0.1))
    }

    private func openSite(_ url: String) {
        if store.accepts(computer) { actions.openURL(url) }
    }

    private func row(_ v: Server, list: MenuList) -> some View {
        let status = v.display
        let isHovered = hovered == v.name && store.connected
        let issues = list.issues[v.name] ?? []
        let alias = computer.browserURL(v)
        let subtitle = issues.isEmpty ? detail(v) : issues.map { "\($0.shortName) \($0.problem)" }.joined(separator: ", ")
        let tint: Color = status == .crashed || !issues.isEmpty ? .red : status == .unready ? .orange : .secondary
        let action = alias == nil ? "Show in dashboard" : "Open in browser"
        let hint = "\(action) · \(computer.title)\n\(v.name)\n\(v.dirDisplay)"
        return HStack(spacing: 0) {
            Button {
                if let alias { openSite(alias) }
                else { actions.showServer(computer, v.name, false) }
            } label: {
                HStack(spacing: 9) {
                    Lamp(status: status)
                    ProjectTile(name: v.name, image: computer.isLocal ? store.icons[v.name] : nil)
                    VStack(alignment: .leading, spacing: 1) {
                        HStack(spacing: 6) {
                            Text(v.name).font(.system(size: 13, weight: v.isUp ? .semibold : .regular))
                                .layoutPriority(1)
                            if let group = v.group, !group.isEmpty {
                                Text(group).font(.system(size: 11)).foregroundStyle(.secondary)
                            }
                        }
                        .lineLimit(1)
                        Text(subtitle)
                            .font(.system(size: 10.5))
                            .foregroundStyle(tint)
                            .lineLimit(1)
                    }
                    Spacer(minLength: 6)
                }
                .padding(.leading, 14)
                .frame(height: 38)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .disabled(!store.connected)
            .help(hint)
            if isHovered {
                rowButtons(v, showDetails: alias != nil)
            } else if v.port > 0 {
                Text(verbatim: ":\(v.port)").font(.system(size: 11, design: .monospaced)).foregroundStyle(.secondary)
            }
        }
        .padding(.trailing, 14)
        .background(isHovered ? Color.primary.opacity(0.08) : status == .running ? Color.green.opacity(0.065) : Color.clear)
        .contentShape(Rectangle())
        .overlay(alignment: .leading) {
            if !computer.isLocal { Color.purple.opacity(0.45).frame(width: 3).allowsHitTesting(false) }
        }
        .onHover { hovered = $0 ? v.name : (hovered == v.name ? nil : hovered) }
        .contextMenu { contextMenu(v) }
    }

    private func detail(_ v: Server) -> String {
        if let from = v.forwardedFrom {
            return "port forwarded from \(from)"
        }
        switch v.display {
        case .external:
            if let cmd = v.external?.command { return "port held by \(cmd)" }
            return DisplayStatus.external.label
        case .crashed, .blocked, .unready, .starting, .exited:
            return v.note ?? v.display.label
        case .running:
            var parts = [DisplayStatus.running.label]
            if v.mem > 0 { parts.append(String(format: "%.0f MB", Double(v.mem) / 1_048_576)) }
            if v.stale == true { parts.append("restart to apply config") }
            if v.networkWarning == true { parts.append("may be reachable from the network") }
            return parts.joined(separator: " · ")
        case .stopping, .stopped, .done, .unknown:
            return v.display.label
        }
    }

    @ViewBuilder private func rowButtons(_ v: Server, showDetails: Bool) -> some View {
        HStack(spacing: 2) {
            if showDetails {
                iconButton("info.circle", "Show in dashboard") { actions.showServer(computer, v.name, false) }
            }
            if v.canStop, !v.heldWhileRetrying {
                if v.canRestart {
                    iconButton("arrow.clockwise", "Restart") { store.perform("restart", v.name, on: computer) }
                }
                iconButton("stop.fill", "Stop") { store.perform("stop", v.name, on: computer) }
            } else if v.canStart || v.heldWhileRetrying {
                if computer.isLocal, let holder = v.external, v.forwardedFrom == nil {
                    iconButton("arrow.right.circle", "Free port") {
                        actions.freePort(v)
                    }
                    .disabled(!holder.known)
                } else {
                    iconButton("play.fill", "Start") { store.perform("start", v.name, on: computer) }
                }
            }
            // Otherwise it is stopping: nothing to do until it has stopped.
            iconButton("terminal", "Show logs") { actions.showServer(computer, v.name, true) }
        }
    }

    private func iconButton(_ symbol: String, _ help: String, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Image(systemName: symbol).font(.system(size: 12)).frame(width: 24, height: 24).contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .help(help + " · " + computer.title)
        .accessibilityLabel(help + " · " + computer.title)
    }

    @ViewBuilder private func contextMenu(_ v: Server) -> some View {
        if computer.isLocal, let url = v.url {
            Button("Open \(url.replacingOccurrences(of: "http://", with: ""))") { openSite(url) }
        }
        if let alias = computer.alias(v) {
            Button("Open \(alias.replacingOccurrences(of: "http://", with: ""))") { openSite(alias) }
        }
        if let url = (computer.isLocal ? v.url : computer.alias(v)) {
            Button("Copy URL") { actions.copy(url) }
        }
        Divider()
        if v.canStop {
            if v.canRestart {
                Button("Restart") { store.perform("restart", v.name, on: computer) }
            }
            Button("Stop") { store.perform("stop", v.name, on: computer) }
        } else if v.canStart {
            Button("Start") { store.perform("start", v.name, on: computer) }
        } else {
            Button("Stopping...") {}.disabled(true)
        }
        // A server that would start, or that waits to retry: the daemon frees a
        // forwarded port itself; only a foreign holder needs stopping.
        if computer.isLocal, v.canStop ? v.heldWhileRetrying : v.canStart, v.external?.known == true, v.forwardedFrom == nil {
            Button("Free Port...") { actions.freePort(v) }
        }
        Divider()
        Button("Show Logs") { actions.showServer(computer, v.name, true) }
        if computer.isLocal {
            Button("Open Folder") { store.open("folder", name: v.name) }
            Button("Open in Editor") { store.open("editor", name: v.name) }
            Button("Open in Terminal") { store.open("terminal", name: v.name) }
        }
    }
}
