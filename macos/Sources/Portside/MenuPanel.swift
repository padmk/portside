import AppKit
import SwiftUI

enum Brand {
    static var name: String { Bundle.main.object(forInfoDictionaryKey: "CFBundleName") as? String ?? "Portside" }
}

/// The project's icon, or its initials on a tile tinted from the name, as in the dashboard.
struct ProjectTile: View {
    let name: String
    let image: NSImage?

    private static let tints: [Color] = [.blue, .purple, .pink, .orange, .teal, .green]

    var body: some View {
        Group {
            if let image {
                Image(nsImage: image).resizable().interpolation(.high).aspectRatio(contentMode: .fit)
            } else {
                Text(verbatim: initials)
                    .font(.system(size: 8.5, weight: .semibold))
                    .foregroundStyle(tint)
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
                    .background(tint.opacity(0.18))
            }
        }
        .frame(width: 20, height: 20)
        .clipShape(RoundedRectangle(cornerRadius: 5, style: .continuous))
    }

    /// The first letters of the first two name parts, else the first two letters.
    private var initials: String {
        let parts = name.split(whereSeparator: { "-_.".contains($0) })
        if parts.count >= 2 { return (String(parts[0].prefix(1)) + String(parts[1].prefix(1))).uppercased() }
        return String(name.prefix(2)).uppercased()
    }

    /// The same pick from the name as the dashboard's projectColor.
    private var tint: Color {
        var h = 0
        for u in name.utf16 { h = (h * 31 + Int(u)) % 6 }
        return Self.tints[h]
    }
}

struct Lamp: View {
    let status: DisplayStatus

    var body: some View {
        let size: CGFloat = 9
        Group {
            switch status {
            case .running:
                Circle().fill(Color.green)
            case .starting, .stopping:
                // The pulse animates only this opacity. A repeating
                // withAnimation would also repeat every layout change made
                // in the same update, such as the rows of a list that
                // appears with a starting server, which then slide forever.
                Circle().fill(Color.orange)
                    .phaseAnimator([1.0, 0.45]) { lamp, opacity in
                        lamp.opacity(opacity)
                    } animation: { _ in .easeInOut(duration: 0.9) }
            case .unready:
                Circle().fill(Color.orange)
            case .crashed, .blocked:
                Circle().fill(Color.red)
            case .external:
                Circle().strokeBorder(Color.blue, lineWidth: 1.6)
            case .done:
                Circle().strokeBorder(Color.green, lineWidth: 1.6)
            case .stopped, .exited, .unknown:
                Circle().strokeBorder(Color.secondary.opacity(0.7), lineWidth: 1.4)
            }
        }
        .frame(width: size, height: size)
        .accessibilityLabel(status.label)
    }
}

struct MenuPanel: View {
    @Bindable var store: Store
    let actions: AppActions
    @State private var hovered: String?
    @State private var launchAtLogin = LoginItem.isEnabled
    @State private var iconStyle = AppIconStyle.current

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            header
            Divider()
            banners
            content
            Divider()
            footer
        }
        .frame(width: 360)
        // An opaque background keeps text readable over any wallpaper or window.
        .background(Color(nsColor: .windowBackgroundColor))
        .onAppear {
            launchAtLogin = LoginItem.isEnabled
            iconStyle = AppIconStyle.current
            // The panel outlives its popover, which closes without an end of hover.
            hovered = nil
        }
        .onDisappear { hovered = nil }
        .onReceive(NotificationCenter.default.publisher(for: .appSettingsChanged)) { _ in
            launchAtLogin = LoginItem.isEnabled
            iconStyle = AppIconStyle.current
        }
    }

    // MARK: header

    private var header: some View {
        HStack(alignment: .center, spacing: 10) {
            Image(nsImage: NSApp.applicationIconImage)
                .resizable()
                .frame(width: 30, height: 30)
                .id(iconStyle)
            VStack(alignment: .leading, spacing: 1) {
                Text(Brand.name).font(.system(size: 13, weight: .semibold))
                Text(store.summaryParts.joined(separator: " · ")).font(.system(size: 11)).foregroundStyle(.secondary)
            }
            Spacer()
            settingsMenu
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 10)
    }

    private var settingsMenu: some View {
        Menu {
            Button("Open Dashboard") { actions.openDashboard(nil) }
            Divider()
            Button("Start All") { store.bulk("start") }
                .disabled(!store.connected)
            Button("Stop All") { store.bulk("stop") }
                .disabled(!store.connected || !store.servers.contains(where: \.canStop))
            Divider()
            Button("Edit Configuration") { store.open("config") }
            Button("Show Logs Folder") { store.open("logs") }
            Divider()
            Menu("Settings") {
                Toggle("Launch at Login", isOn: Binding(
                    get: { launchAtLogin },
                    set: { on in
                        LoginItem.set(on) { err in store.lastError = err }
                    }))
                Picker("App Icon", selection: Binding(
                    get: { iconStyle },
                    set: { style in
                        AppIconStyle.current = style
                    })) {
                    ForEach(AppIconStyle.allCases, id: \.self) { Text($0.label).tag($0) }
                }
                Button("Install Command Line Tool...") { actions.installCLI() }
                Button("Connect Coding Agents...") { actions.connectAgents() }
            }
            Divider()
            if store.daemon.phase == .stopped {
                Button("Start Daemon") { store.startDaemon() }
            } else {
                Button("Restart Daemon") { store.restartDaemon() }
                Button("Stop Daemon") { store.stopDaemon() }
            }
            Divider()
            Button("About \(Brand.name)") { actions.about() }
            Button("Quit \(Brand.name)") { NSApp.terminate(nil) }
        } label: {
            Image(systemName: "ellipsis.circle").font(.system(size: 16)).foregroundStyle(.secondary)
        }
        .menuStyle(.button)
        .buttonStyle(.plain)
        .menuIndicator(.hidden)
        .focusEffectDisabled()
        .fixedSize()
        .help("More")
    }

    // MARK: banners

    @ViewBuilder private var banners: some View {
        if let b = store.banner { daemonBanner(b) }
        if let remote = store.remote {
            banner(icon: "desktopcomputer", text: "Dashboard shows \(remote.peer.name)", tint: .purple,
                   button: ("Disconnect", { Task { _ = await store.disconnectRemote() } }))
        }
        if let err = store.lastError {
            banner(icon: "xmark.octagon", text: err, tint: .red, button: ("Dismiss", { store.lastError = nil }))
        }
    }

    @ViewBuilder private func daemonBanner(_ b: DaemonModel.Banner) -> some View {
        switch b {
        case .starting(let msg):
            banner(icon: "bolt.horizontal.circle", text: "Starting the daemon... " + msg, tint: .orange)
        case .stopped:
            banner(icon: "pause.circle", text: "The daemon is stopped. Servers it started may still be running.", tint: .secondary,
                   button: ("Start", { store.startDaemon() }), secondary: ("Stop Servers", { store.stopServers() }))
        case .configError(let err):
            banner(icon: "exclamationmark.triangle", text: "Config error: " + err, tint: .red,
                   button: ("Edit", { store.open("config") }))
        case .refused(let version):
            let running = version.map { " (\($0))" } ?? ""
            banner(icon: "arrow.triangle.2.circlepath",
                   text: "The daemon\(running) cannot work with this app. Restarting v0.12 or earlier stops its servers. Start them again after the update.", tint: .blue,
                   button: ("Restart", { store.restartDaemon() }))
        case .newer(let running):
            // Restarting from this app would be a downgrade, which the daemon refuses.
            banner(icon: "arrow.up.circle",
                   text: "The daemon runs version \(running), newer than this app. Update the app, for example: brew upgrade --cask portside",
                   tint: .blue, button: nil)
        case .differs(let running):
            banner(icon: "arrow.triangle.2.circlepath",
                   text: "The daemon runs version \(running), which differs from this app.", tint: .blue,
                   button: ("Restart", { store.restartDaemon() }))
        }
    }

    private func banner(icon: String, text: String, tint: Color, button: (String, () -> Void)? = nil,
                        secondary: (String, () -> Void)? = nil) -> some View {
        HStack(alignment: .top, spacing: 8) {
            Image(systemName: icon).foregroundStyle(tint)
            Text(text).font(.system(size: 11.5)).fixedSize(horizontal: false, vertical: true)
            Spacer(minLength: 4)
            if let secondary {
                Button(secondary.0, action: secondary.1).controlSize(.small)
            }
            if let button {
                Button(button.0, action: button.1).controlSize(.small)
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 8)
        .background(tint.opacity(0.08))
    }

    // MARK: server list

    @ViewBuilder private var content: some View {
        if store.connected && store.servers.isEmpty {
            VStack(spacing: 8) {
                Text("No servers yet").font(.system(size: 13, weight: .medium))
                Text(verbatim: "Add projects in the dashboard, or run `portside scan --add`.")
                    .font(.system(size: 11.5)).foregroundStyle(.secondary).multilineTextAlignment(.center)
                Button("Open Dashboard") { actions.openDashboard(nil) }.controlSize(.small)
            }
            .frame(maxWidth: .infinity)
            .padding(24)
        } else if !store.servers.isEmpty {
            // The scroll view is as tall as its rows up to the cap, measured
            // from the rows themselves; a lazy stack would only estimate the
            // rows it has not drawn, and the popover sizes from the first
            // measurement.
            ScrollView {
                VStack(alignment: .leading, spacing: 0) {
                    ForEach(store.sections, id: \.id) { section in
                        // Ungrouped servers get a header only when groups exist above them.
                        if section.group != nil || store.sections.count > 1 {
                            sectionHeader(section)
                        }
                        ForEach(section.servers) { server in
                            row(server)
                        }
                    }
                }
                .padding(.vertical, 6)
            }
            .frame(maxHeight: 520)
            // Without a daemon the last known rows stay for orientation, without actions.
            .disabled(!store.connected)
            .opacity(store.connected ? 1 : 0.45)
        }
    }

    private func sectionHeader(_ section: Store.Section) -> some View {
        // Servers only, as the dashboard counts them: tasks run to completion.
        let counted = section.servers.filter { $0.oneshot != true }
        let running = counted.filter { $0.display == .running }.count
        let title = section.group ?? "Other"
        return HStack(spacing: 6) {
            Text(title.uppercased()).font(.system(size: 10.5, weight: .semibold)).foregroundStyle(.secondary)
            if !counted.isEmpty {
                Text(verbatim: "\(running)/\(counted.count)").font(.system(size: 10.5).monospacedDigit()).foregroundStyle(.tertiary)
            }
            Spacer()
            if let group = section.group {
                // Stop while a stop has something to do for any member, else
                // Start while a start has, as the daemon counts them.
                if section.actions.stop > 0 {
                    groupButton("stop.fill", "Stop group") { store.bulk("stop", group: group) }
                } else if section.actions.start > 0 {
                    groupButton("play.fill", "Start group") { store.bulk("start", group: group) }
                }
            }
        }
        .padding(.horizontal, 14)
        .padding(.top, 8)
        .padding(.bottom, 3)
    }

    private func groupButton(_ symbol: String, _ help: String, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Image(systemName: symbol).font(.system(size: 9))
        }
        .buttonStyle(.borderless)
        .help(help)
    }

    private func row(_ v: Server) -> some View {
        let status = v.display
        let isHovered = hovered == v.name && store.connected
        let issues = store.containerIssues[v.name] ?? []
        let alias = v.menuBrowserURL
        return HStack(spacing: 0) {
            Button {
                if let alias { actions.openURL(alias) }
                else { actions.openDashboard(v.name) }
            } label: {
                HStack(spacing: 9) {
                    Lamp(status: status)
                    ProjectTile(name: v.name, image: store.icons[v.name])
                    VStack(alignment: .leading, spacing: 1) {
                        Text(v.name).font(.system(size: 13, weight: .medium)).lineLimit(1)
                        Text(issues.isEmpty ? detail(v) : issues.map { "\($0.shortName) \($0.problem)" }.joined(separator: ", "))
                            .font(.system(size: 10.5))
                            .foregroundStyle(status == .crashed || !issues.isEmpty ? Color.red : status == .unready ? Color.orange : Color.secondary)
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
            .help((alias == nil ? "Show in dashboard" : "Open in browser") + "\n" + v.dirDisplay)
            if isHovered {
                rowButtons(v, showDetails: alias != nil)
            } else if v.port > 0 {
                Text(verbatim: ":\(v.port)").font(.system(size: 11, design: .monospaced)).foregroundStyle(.secondary)
            }
        }
        .padding(.trailing, 14)
        .background(isHovered ? Color.primary.opacity(0.07) : Color.clear)
        .contentShape(Rectangle())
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
                iconButton("info.circle", "Show in dashboard") { actions.openDashboard(v.name) }
            }
            if v.canStop, !v.heldWhileRetrying {
                if v.canRestart {
                    iconButton("arrow.clockwise", "Restart") { store.perform("restart", v.name) }
                }
                iconButton("stop.fill", "Stop") { store.perform("stop", v.name) }
            } else if v.canStart || v.heldWhileRetrying {
                if let holder = v.external, v.forwardedFrom == nil {
                    iconButton("arrow.right.circle", "Free port") {
                        actions.freePort(v)
                    }
                    .disabled(!holder.known)
                } else {
                    iconButton("play.fill", "Start") { store.perform("start", v.name) }
                }
            }
            // Otherwise it is stopping: nothing to do until it has stopped.
            iconButton("terminal", "Show logs") { actions.openLogs(v.name) }
        }
    }

    private func iconButton(_ symbol: String, _ help: String, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Image(systemName: symbol).font(.system(size: 11.5)).frame(width: 24, height: 22)
        }
        .buttonStyle(.borderless)
        .help(help)
        .accessibilityLabel(help)
    }

    @ViewBuilder private func contextMenu(_ v: Server) -> some View {
        if let url = v.url {
            Button("Open \(url.replacingOccurrences(of: "http://", with: ""))") { actions.openURL(url) }
        }
        if let alias = v.alias {
            Button("Open \(alias.replacingOccurrences(of: "http://", with: ""))") { actions.openURL(alias) }
        }
        if let url = v.url {
            Button("Copy URL") { actions.copy(url) }
        }
        Divider()
        if v.canStop {
            if v.canRestart {
                Button("Restart") { store.perform("restart", v.name) }
            }
            Button("Stop") { store.perform("stop", v.name) }
        } else if v.canStart {
            Button("Start") { store.perform("start", v.name) }
        } else {
            Button("Stopping...") {}.disabled(true)
        }
        // A server that would start, or that waits to retry: the daemon frees a
        // forwarded port itself; only a foreign holder needs stopping.
        if v.canStop ? v.heldWhileRetrying : v.canStart, v.external?.known == true, v.forwardedFrom == nil {
            Button("Free Port...") { actions.freePort(v) }
        }
        Divider()
        Button("Show Logs") { actions.openLogs(v.name) }
        Button("Open Folder") { store.open("folder", name: v.name) }
        Button("Open in Editor") { store.open("editor", name: v.name) }
        Button("Open in Terminal") { store.open("terminal", name: v.name) }
    }

    // MARK: footer

    private var footer: some View {
        HStack {
            Button {
                actions.openDashboard(nil)
            } label: {
                Label("Open Dashboard", systemImage: "macwindow")
            }
            .buttonStyle(.borderless)
            .keyboardShortcut("d", modifiers: .command)
            Spacer()
            Text(totals).font(.system(size: 10.5).monospacedDigit()).foregroundStyle(.secondary)
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 9)
    }

    private var totals: String {
        let cpu = store.servers.reduce(0) { $0 + $1.cpu }
        let mem = store.servers.reduce(Int64(0)) { $0 + $1.mem }
        guard store.connected, mem > 0 else { return "" }
        let memText = mem >= 1 << 30 ? String(format: "%.1f GB", Double(mem) / 1_073_741_824) : String(format: "%.0f MB", Double(mem) / 1_048_576)
        return String(format: "CPU %.0f%% · ", cpu) + memText
    }
}

extension Server {
    var menuBrowserURL: String? { rules.isUp ? fields.alias : nil }
}
