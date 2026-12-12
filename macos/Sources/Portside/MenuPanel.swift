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
        }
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
                Text(store.remote.map { "Dashboard shows " + $0.peer.name } ?? store.summaryParts.joined(separator: " · ")).lineLimit(1).font(.system(size: 11)).foregroundStyle(.secondary)
            }
            Spacer()
            settingsMenu
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 10)
    }

    private var settingsMenu: some View {
        Menu {
            Button("Open Dashboard") { actions.openDashboard() }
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
        if store.connected && store.servers.isEmpty && store.remote == nil {
            VStack(spacing: 8) {
                Text("No servers yet").font(.system(size: 13, weight: .medium))
                Text(verbatim: "Add projects in the dashboard, or run `portside scan --add`.")
                    .font(.system(size: 11.5)).foregroundStyle(.secondary).multilineTextAlignment(.center)
                Button("Open Dashboard") { actions.openDashboard() }.controlSize(.small)
            }
            .frame(maxWidth: .infinity)
            .padding(24)
        } else if !store.servers.isEmpty || store.remote != nil {
            ScrollView {
                VStack(alignment: .leading, spacing: 0) {
                    if let remote = store.remote {
                        ComputerSection(store: store, actions: actions, computer: .peer(remote))
                            .id(remote)
                    }
                    if !store.servers.isEmpty {
                        ComputerSection(store: store, actions: actions, computer: .local)
                    }
                }
            }
            .frame(maxHeight: 520)
            .disabled(!store.connected)
            .opacity(store.connected ? 1 : 0.45)
        }
    }

    // MARK: footer

    private var footer: some View {
        HStack {
            Button {
                actions.openDashboard()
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
        return (store.remote == nil ? "" : "Local · ") + String(format: "CPU %.0f%% · ", cpu) + memText
    }
}
