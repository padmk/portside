import AppKit
import SwiftUI

/// Strings follow the system language: Polish when it comes first, else English.
enum L {
    static let polish = Locale.preferredLanguages.first?.hasPrefix("pl") ?? false
    static func t(_ en: String, _ pl: String) -> String { polish ? pl : en }

    /// Polish renderings of the daemon's status notes, which arrive in English
    /// (mirrors web/src/i18n/notes.ts).
    static func note(_ note: String) -> String {
        guard polish else { return note }
        var base = note
        var suffix = ""
        let suffixes: [(String, ([String]) -> String)] = [
            (#", restart (\d+) of (\d+) in (\S+)$"#, { ", restart \($0[0]) z \($0[1]) za \($0[2])" }),
            (#"; gave up after (\d+) restarts$"#, { "; bez kolejnych prób (restarty: \($0[0]))" }),
        ]
        for (pattern, render) in suffixes {
            if let (range, groups) = match(pattern, in: base) {
                suffix = render(groups) + suffix
                base.removeSubrange(range)
            }
        }
        let rules: [(String, ([String]) -> String)] = [
            (#"^exited with code (-?\d+)$"#, { "zakończył się z kodem \($0[0])" }),
            (#"^exited on its own$"#, { _ in "zakończył się sam" }),
            (#"^ended during the upgrade; exit code unknown$"#, { _ in "zakończone podczas aktualizacji; kod wyjścia nieznany" }),
            (#"^waiting for (.+)$"#, { "czeka na \($0[0])" }),
            (#"^port (\d+) is used by (.+) \(pid (\d+)\)$"#, { "port \($0[0]) zajmuje \($0[1]) (pid \($0[2]))" }),
            (#"^port (\d+) is already in use$"#, { "port \($0[0]) jest już zajęty" }),
            (#"^directory not found: (.+)$"#, { "brak katalogu: \($0[0])" }),
            (#"^failed to start: (.+)$"#, { "nie udało się uruchomić: \($0[0])" }),
            (#"^dependency (\S+) failed: (.+)$"#, { "zależność \($0[0]) nie wystartowała: \($0[1])" }),
            (#"^dependency (\S+) did not become ready: (.+)$"#, { "zależność \($0[0]) nie była gotowa: \($0[1])" }),
        ]
        for (pattern, render) in rules {
            if let (_, groups) = match(pattern, in: base) { return render(groups) + suffix }
        }
        return note
    }

    /// The range of the first match and its capture groups.
    private static func match(_ pattern: String, in text: String) -> (Range<String.Index>, [String])? {
        guard let re = try? NSRegularExpression(pattern: pattern),
              let m = re.firstMatch(in: text, range: NSRange(text.startIndex..., in: text)),
              let whole = Range(m.range, in: text) else { return nil }
        let groups = (1..<m.numberOfRanges).compactMap { Range(m.range(at: $0), in: text).map { String(text[$0]) } }
        return (whole, groups)
    }

    /// Polish plural category: one (1), few (2-4, not 12-14), many (the rest).
    private static func plural(_ n: Int, one: String, few: String, many: String) -> String {
        let mod10 = n % 10, mod100 = n % 100
        if n == 1 { return one }
        if (2...4).contains(mod10) && !(12...14).contains(mod100) { return few }
        return many
    }

    /// "1 awaria", "3 awarie", "5 awarii".
    static func crashedCount(_ n: Int) -> String {
        guard polish else { return "\(n) crashed" }
        return "\(n) " + plural(n, one: "awaria", few: "awarie", many: "awarii")
    }

    /// "1 z problemem w kontenerach", "3 z problemami w kontenerach".
    static func containerIssueCount(_ n: Int) -> String {
        guard polish else { return "\(n) with container problems" }
        return "\(n) " + plural(n, one: "z problemem w kontenerach", few: "z problemami w kontenerach", many: "z problemami w kontenerach")
    }

    /// "1 nie odpowiada", "3 nie odpowiadają".
    static func unreadyCount(_ n: Int) -> String {
        guard polish else { return "\(n) not responding" }
        return "\(n) " + plural(n, one: "nie odpowiada", few: "nie odpowiadają", many: "nie odpowiada")
    }

    /// "1 zadanie", "3 zadania", "5 zadań".
    static func taskCount(_ n: Int) -> String {
        guard polish else { return n == 1 ? "1 task" : "\(n) tasks" }
        return "\(n) " + plural(n, one: "zadanie", few: "zadania", many: "zadań")
    }

    /// "1 startuje", "3 startują", "5 startuje".
    static func startingCount(_ n: Int) -> String {
        guard polish else { return "\(n) starting" }
        return "\(n) " + plural(n, one: "startuje", few: "startują", many: "startuje")
    }

    static func status(_ s: DisplayStatus) -> String {
        switch s {
        case .running: return t("running", "działa")
        case .unready: return t("not responding", "nie odpowiada")
        case .starting: return t("starting", "startuje")
        case .stopping: return t("stopping", "zatrzymuje się")
        case .crashed: return t("crashed", "awaria")
        case .blocked: return t("blocked", "zablokowany")
        case .exited: return t("exited", "zakończony")
        case .done: return t("done", "wykonane")
        case .external: return t("external", "zewnętrzny")
        case .stopped: return t("stopped", "zatrzymany")
        case .unknown(let raw): return raw
        }
    }
}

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
        .accessibilityLabel(L.status(status))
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
                Text(summaryText).font(.system(size: 11)).foregroundStyle(.secondary)
            }
            Spacer()
            settingsMenu
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 10)
    }

    private var summaryText: String {
        let s = store.summary
        switch store.daemon.phase {
        case .connecting: return L.t("Connecting...", "Łączenie...")
        case .stopped: return L.t("Daemon stopped", "Demon zatrzymany")
        case .notRunning(configError: _?): return L.t("Config error", "Błąd konfiguracji")
        case .notRunning(configError: nil), .refused, .unreachable: return L.t("Daemon not reachable", "Brak połączenia z demonem")
        case .connected: break
        }
        if store.servers.isEmpty { return L.t("No servers yet", "Brak serwerów") }
        // Tasks only (oneshot): no servers to count as running.
        var parts = [s.total > 0
            ? L.t("\(s.running) of \(s.total) running", "\(s.running) z \(s.total) działa")
            : L.taskCount(store.servers.count)]
        if s.crashed > 0 { parts.append(L.crashedCount(s.crashed)) }
        if s.containerIssues > 0 { parts.append(L.containerIssueCount(s.containerIssues)) }
        if s.unready > 0 { parts.append(L.unreadyCount(s.unready)) }
        if s.starting > 0 { parts.append(L.startingCount(s.starting)) }
        return parts.joined(separator: " · ")
    }

    private var settingsMenu: some View {
        Menu {
            Button(L.t("Open Dashboard", "Otwórz panel")) { actions.openDashboard(nil) }
            Divider()
            Button(L.t("Start All", "Uruchom wszystkie")) { store.bulk("start") }
                .disabled(!store.connected)
            Button(L.t("Stop All", "Zatrzymaj wszystkie")) { store.bulk("stop") }
                .disabled(!store.connected || !store.servers.contains(where: \.canStop))
            Divider()
            Button(L.t("Edit Configuration", "Edytuj konfigurację")) { store.open("config") }
            Button(L.t("Show Logs Folder", "Pokaż folder logów")) { store.open("logs") }
            Divider()
            Menu(L.t("Settings", "Ustawienia")) {
                Toggle(L.t("Launch at Login", "Uruchamiaj przy logowaniu"), isOn: Binding(
                    get: { launchAtLogin },
                    set: { on in
                        LoginItem.set(on) { err in store.lastError = err }
                    }))
                Picker(L.t("App Icon", "Ikona aplikacji"), selection: Binding(
                    get: { iconStyle },
                    set: { style in
                        AppIconStyle.current = style
                    })) {
                    ForEach(AppIconStyle.allCases, id: \.self) { Text($0.label).tag($0) }
                }
                Button(L.t("Install Command Line Tool...", "Zainstaluj narzędzie wiersza poleceń...")) { actions.installCLI() }
                Button(L.t("Connect Coding Agents...", "Podłącz agentów kodujących...")) { actions.connectAgents() }
            }
            Divider()
            if store.daemon.phase == .stopped {
                Button(L.t("Start Daemon", "Uruchom demona")) { store.startDaemon() }
            } else {
                Button(L.t("Restart Daemon", "Uruchom ponownie demona")) { store.restartDaemon() }
                Button(L.t("Stop Daemon and Servers", "Zatrzymaj demona i serwery")) { store.stopDaemon() }
            }
            Divider()
            Button(L.t("About \(Brand.name)", "O aplikacji \(Brand.name)")) { actions.about() }
            Button(L.t("Quit \(Brand.name)", "Zakończ \(Brand.name)")) { NSApp.terminate(nil) }
        } label: {
            Image(systemName: "ellipsis.circle").font(.system(size: 16)).foregroundStyle(.secondary)
        }
        .menuStyle(.button)
        .buttonStyle(.plain)
        .menuIndicator(.hidden)
        .focusEffectDisabled()
        .fixedSize()
        .help(L.t("More", "Więcej"))
    }

    // MARK: banners

    @ViewBuilder private var banners: some View {
        if let b = store.banner { daemonBanner(b) }
        if let remote = store.remote {
            banner(icon: "desktopcomputer", text: L.t("Dashboard shows \(remote.peer.name)", "Panel pokazuje \(remote.peer.name)"), tint: .purple,
                   button: (L.t("Disconnect", "Rozłącz"), { Task { _ = await store.disconnectRemote() } }))
        }
        if let err = store.lastError {
            banner(icon: "xmark.octagon", text: err, tint: .red, button: (L.t("Dismiss", "Zamknij"), { store.lastError = nil }))
        }
    }

    @ViewBuilder private func daemonBanner(_ b: DaemonModel.Banner) -> some View {
        switch b {
        case .starting(let msg):
            banner(icon: "bolt.horizontal.circle", text: L.t("Starting the daemon... ", "Uruchamianie demona... ") + msg, tint: .orange)
        case .stopped:
            banner(icon: "pause.circle", text: L.t("The daemon is stopped. Servers are not running.", "Demon jest zatrzymany. Serwery nie działają."), tint: .secondary,
                   button: (L.t("Start", "Uruchom"), { store.startDaemon() }))
        case .configError(let err):
            banner(icon: "exclamationmark.triangle", text: L.t("Config error: ", "Błąd konfiguracji: ") + err, tint: .red,
                   button: (L.t("Edit", "Edytuj"), { store.open("config") }))
        case .refused(let version):
            let running = version.map { " (\($0))" } ?? ""
            banner(icon: "arrow.triangle.2.circlepath",
                   text: L.t("The daemon\(running) cannot work with this app. Restarting replaces a daemon older than this app.",
                             "Demon\(running) nie może współpracować z tą aplikacją. Ponowne uruchomienie zastąpi demona starszego niż ta aplikacja."), tint: .blue,
                   button: (L.t("Restart", "Uruchom ponownie"), { store.restartDaemon() }))
        case .newer(let running):
            // Restarting from this app would be a downgrade, which the daemon refuses.
            banner(icon: "arrow.up.circle",
                   text: L.t("The daemon runs version \(running), newer than this app. Update the app, for example: brew upgrade --cask portside",
                             "Demon działa w wersji \(running), nowszej niż ta aplikacja. Zaktualizuj aplikację, na przykład: brew upgrade --cask portside"),
                   tint: .blue, button: nil)
        case let .differs(running, failure):
            banner(icon: "arrow.triangle.2.circlepath",
                   text: L.t("The daemon runs version \(running), which differs from this app.", "Demon działa w wersji \(running), innej niż ta aplikacja.")
                       + (failure.map { L.t(" Updating it failed: ", " Nie udało się go zaktualizować: ") + $0 } ?? ""), tint: .blue,
                   button: (L.t("Restart", "Uruchom ponownie"), { store.restartDaemon() }))
        }
    }

    private func banner(icon: String, text: String, tint: Color, button: (String, () -> Void)? = nil) -> some View {
        HStack(alignment: .top, spacing: 8) {
            Image(systemName: icon).foregroundStyle(tint)
            Text(text).font(.system(size: 11.5)).fixedSize(horizontal: false, vertical: true)
            Spacer(minLength: 4)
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
                Text(L.t("No servers yet", "Brak serwerów")).font(.system(size: 13, weight: .medium))
                Text(L.t("Add projects in the dashboard, or run `portside scan --add`.",
                         "Dodaj projekty w panelu albo uruchom `portside scan --add`."))
                    .font(.system(size: 11.5)).foregroundStyle(.secondary).multilineTextAlignment(.center)
                Button(L.t("Open Dashboard", "Otwórz panel")) { actions.openDashboard(nil) }.controlSize(.small)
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
        let title = section.group ?? L.t("Other", "Pozostałe")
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
                    groupButton("stop.fill", L.t("Stop group", "Zatrzymaj grupę")) { store.bulk("stop", group: group) }
                } else if section.actions.start > 0 {
                    groupButton("play.fill", L.t("Start group", "Uruchom grupę")) { store.bulk("start", group: group) }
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
        return HStack(spacing: 9) {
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
            if isHovered {
                rowButtons(v)
            } else if v.port > 0 {
                Text(verbatim: ":\(v.port)").font(.system(size: 11, design: .monospaced)).foregroundStyle(.secondary)
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 5)
        .frame(height: 38)
        .background(isHovered ? Color.primary.opacity(0.07) : Color.clear)
        .contentShape(Rectangle())
        .onHover { hovered = $0 ? v.name : (hovered == v.name ? nil : hovered) }
        .onTapGesture { if store.connected { actions.openDashboard(v.name) } }
        .contextMenu { contextMenu(v) }
        .help(v.dirDisplay)
    }

    private func detail(_ v: Server) -> String {
        if let from = store.forwardedFrom(v) {
            return L.t("port forwarded from \(from)", "port przekierowany z \(from)")
        }
        switch v.display {
        case .external:
            if let cmd = v.external?.command { return L.t("port held by \(cmd)", "port zajmuje \(cmd)") }
            return L.status(.external)
        case .crashed, .blocked, .unready, .starting, .exited:
            return v.note.map(L.note) ?? L.status(v.display)
        case .running:
            var parts = [L.status(.running)]
            if v.mem > 0 { parts.append(String(format: "%.0f MB", Double(v.mem) / 1_048_576)) }
            if v.stale == true { parts.append(L.t("restart to apply config", "zmieniona konfiguracja")) }
            if v.networkWarning == true { parts.append(L.t("may be reachable from the network", "może być dostępny z sieci")) }
            return parts.joined(separator: " · ")
        case .stopping, .stopped, .done, .unknown:
            return L.status(v.display)
        }
    }

    @ViewBuilder private func rowButtons(_ v: Server) -> some View {
        HStack(spacing: 2) {
            if v.isUp, let url = v.url {
                iconButton("arrow.up.right.square", L.t("Open in browser", "Otwórz w przeglądarce")) { actions.openURL(url) }
            }
            if v.canStop, !v.heldWhileRetrying {
                if v.canRestart {
                    iconButton("arrow.clockwise", L.t("Restart", "Uruchom ponownie")) { store.perform("restart", v.name) }
                }
                iconButton("stop.fill", L.t("Stop", "Zatrzymaj")) { store.perform("stop", v.name) }
            } else if v.canStart || v.heldWhileRetrying {
                if let holder = v.external, store.forwardedFrom(v) == nil {
                    iconButton("arrow.right.circle", L.t("Stop the other process and start", "Zatrzymaj proces zajmujący port i uruchom")) {
                        actions.stopAndStart(v)
                    }
                    .disabled(!holder.known)
                } else {
                    iconButton("play.fill", L.t("Start", "Uruchom")) { store.perform("start", v.name) }
                }
            }
            // Otherwise it is stopping: nothing to do until it has stopped.
            iconButton("terminal", L.t("Show logs", "Pokaż logi")) { actions.openLogs(v.name) }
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
            Button(L.t("Open \(url.replacingOccurrences(of: "http://", with: ""))", "Otwórz \(url.replacingOccurrences(of: "http://", with: ""))")) { actions.openURL(url) }
        }
        if let alias = v.alias {
            Button(L.t("Open \(alias.replacingOccurrences(of: "http://", with: ""))", "Otwórz \(alias.replacingOccurrences(of: "http://", with: ""))")) { actions.openURL(alias) }
        }
        if let url = v.url {
            Button(L.t("Copy URL", "Kopiuj adres")) { actions.copy(url) }
        }
        Divider()
        if v.canStop {
            if v.canRestart {
                Button(L.t("Restart", "Uruchom ponownie")) { store.perform("restart", v.name) }
            }
            Button(L.t("Stop", "Zatrzymaj")) { store.perform("stop", v.name) }
            if v.heldWhileRetrying, v.external?.known == true, store.forwardedFrom(v) == nil {
                Button(L.t("Stop the Other Process and Start...", "Zatrzymaj proces zajmujący port i uruchom...")) { actions.stopAndStart(v) }
            }
        } else if v.canStart {
            Button(L.t("Start", "Uruchom")) { store.perform("start", v.name) }
            // The daemon frees a forwarded port itself; only a foreign holder needs stopping.
            if v.external?.known == true, store.forwardedFrom(v) == nil {
                Button(L.t("Stop the Other Process and Start...", "Zatrzymaj proces zajmujący port i uruchom...")) { actions.stopAndStart(v) }
            }
        } else {
            Button(L.t("Stopping...", "Zatrzymywanie...")) {}.disabled(true)
        }
        Divider()
        Button(L.t("Show Logs", "Pokaż logi")) { actions.openLogs(v.name) }
        Button(L.t("Open Folder", "Otwórz folder")) { store.open("folder", name: v.name) }
        Button(L.t("Open in Editor", "Otwórz w edytorze")) { store.open("editor", name: v.name) }
        Button(L.t("Open in Terminal", "Otwórz w terminalu")) { store.open("terminal", name: v.name) }
    }

    // MARK: footer

    private var footer: some View {
        HStack {
            Button {
                actions.openDashboard(nil)
            } label: {
                Label(L.t("Open Dashboard", "Otwórz panel"), systemImage: "macwindow")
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
