import AppKit
import SwiftUI

/// Actions the menu panel asks the app to perform.
@MainActor
struct AppActions {
    let openDashboard: (String?) -> Void
    /// Opens a server in the dashboard on its terminal.
    let openLogs: (String) -> Void
    let openURL: (String) -> Void
    let copy: (String) -> Void
    let installCLI: () -> Void
    let connectAgents: () -> Void
    let about: () -> Void
    /// Asks before stopping the process holding a server's port, then
    /// starts the server.
    let stopAndStart: (Server) -> Void
}

@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate, NSPopoverDelegate {
    private let store = Store()
    private let notifier = Notifier()
    private var statusItem: NSStatusItem!
    private let popover = NSPopover()
    private var dashboard: DashboardWindowController?

    func applicationDidFinishLaunching(_ notification: Notification) {
        // `--appearance=light|dark` pins the look (used for screenshots).
        if let arg = CommandLine.arguments.first(where: { $0.hasPrefix("--appearance=") }) {
            NSApp.appearance = NSAppearance(named: arg.hasSuffix("dark") ? .darkAqua : .aqua)
        }
        AppIconStyle.apply()
        _ = LoginItem.isEnabled // records the setting for the CLI
        notifier.setUp()
        notifier.onRestart = { [weak self] name in self?.store.perform("restart", name) }
        notifier.onShow = { [weak self] name, terminal in self?.showLocalServer(name, terminal: terminal) }

        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        statusItem.button?.image = StatusIcon.image(for: Store.Summary(offline: true))
        statusItem.button?.action = #selector(togglePopover(_:))
        statusItem.button?.target = self
        statusItem.button?.sendAction(on: [.leftMouseUp, .rightMouseUp])

        let actions = AppActions(
            openDashboard: { [weak self] name in
                if let name { self?.showLocalServer(name, terminal: false) } else { self?.openDashboard(route: nil) }
            },
            openLogs: { [weak self] name in self?.showLocalServer(name, terminal: true) },
            openURL: { [weak self] url in
                self?.popover.performClose(nil)
                if let u = URL(string: url) { NSWorkspace.shared.open(u) }
            },
            copy: { text in
                NSPasteboard.general.clearContents()
                NSPasteboard.general.setString(text, forType: .string)
            },
            installCLI: { [weak self] in self?.installCLI() },
            connectAgents: { [weak self] in self?.connectAgents() },
            about: { [weak self] in
                self?.popover.performClose(nil)
                NSApp.activate()
                NSApp.orderFrontStandardAboutPanel(nil)
            },
            stopAndStart: { [weak self] v in self?.stopAndStart(v) })
        popover.behavior = .transient
        popover.animates = false
        popover.delegate = self
        let panel = NSHostingController(rootView: MenuPanel(store: store, actions: actions))
        // The popover follows the panel's size; without this it places itself
        // for its default size and then grows upwards past the screen.
        panel.sizingOptions = [.preferredContentSize]
        popover.contentViewController = panel

        store.onSummaryChange = { [weak self] s in
            self?.statusItem.button?.image = StatusIcon.image(for: s)
            self?.statusItem.button?.setAccessibilityLabel(StatusIcon.accessibility(s))
        }
        store.onCrash = { [weak self] v in self?.notifier.crashed(v) }
        store.onContainerIssue = { [weak self] server, containers in self?.notifier.containerIssue(server, containers) }
        store.onDevicePaired = { [weak self] d in self?.notifier.devicePaired(d) }
        store.onDeviceConnected = { [weak self] d in self?.notifier.deviceConnected(d) }
        store.onStatusChange = { [weak self] _ in self?.refreshDashboard() }
        store.onDaemonRestart = { [weak self] in
            guard let self, let api = self.store.api else { return }
            self.dashboard?.daemonRestarted(api: api)
        }
        store.start()

        // `--render-panel=PATH` draws the panel offscreen to a PNG once data
        // arrives, then quits (used for screenshots; needs no visible screen).
        if let arg = CommandLine.arguments.first(where: { $0.hasPrefix("--render-panel=") }) {
            let path = String(arg.dropFirst("--render-panel=".count))
            Task { @MainActor in
                for _ in 0..<60 where !self.store.connected || self.store.servers.isEmpty {
                    try? await Task.sleep(nanoseconds: 250_000_000)
                }
                // Project icons load after the servers; give them a moment.
                for _ in 0..<12 where self.store.servers.contains(where: { $0.hasIcon == true && self.store.icons[$0.name] == nil }) {
                    try? await Task.sleep(nanoseconds: 250_000_000)
                }
                try? await Task.sleep(nanoseconds: 800_000_000)
                PanelRenderer.render(MenuPanel(store: self.store, actions: actions), to: path)
                NSApp.terminate(nil)
            }
        }

        // `--show-menu` opens the panel right away (used for screenshots).
        if CommandLine.arguments.contains("--show-menu") {
            DispatchQueue.main.asyncAfter(deadline: .now() + 1.5) { [weak self] in
                guard let self, let button = self.statusItem.button else { return }
                self.popover.behavior = .applicationDefined
                self.togglePopover(button)
            }
        }

        // First launch from Finder: show the dashboard so the app is discoverable;
        // without servers it is the getting-started page, coding agents included.
        if !UserDefaults.standard.bool(forKey: "launchedBefore") {
            UserDefaults.standard.set(true, forKey: "launchedBefore")
            openDashboard(route: nil)
        }
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        openDashboard(route: nil)
        return true
    }

    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { false }

    // The panel shows CPU and memory; the daemon samples them often only while it is open.
    func popoverWillShow(_ notification: Notification) { store.showsUsage = true }
    func popoverDidClose(_ notification: Notification) { store.showsUsage = false }

    @objc private func togglePopover(_ sender: NSStatusBarButton) {
        if popover.isShown {
            popover.performClose(sender)
        } else {
            if let view = popover.contentViewController?.view { popover.contentSize = view.fittingSize }
            popover.show(relativeTo: sender.bounds, of: sender, preferredEdge: .minY)
            popover.contentViewController?.view.window?.makeKey()
            NSApp.activate()
        }
    }

    /// Opens the dashboard at a route (see `DashboardModel.Route`).
    private func openDashboard(route: String?) {
        popover.performClose(nil)
        if dashboard == nil {
            let wc = DashboardWindowController()
            wc.onClose = {
                // No window left: back to a menu bar app without a Dock icon.
                NSApp.setActivationPolicy(.accessory)
            }
            wc.onRetry = { [weak self] in self?.refreshDashboard() }
            wc.onAction = { [weak self] action in
                switch action {
                case "start": self?.store.startDaemon()
                case "edit-config": self?.store.open("config")
                default: break
                }
            }
            dashboard = wc
        }
        NSApp.setActivationPolicy(.regular)
        AppIconStyle.apply()
        dashboard?.present()
        dashboard?.show(route: route, status: store.daemonStatus, api: store.api)
    }

    /// Follows the daemon in a visible dashboard window (see `DashboardModel`).
    private func refreshDashboard() {
        guard let dashboard, dashboard.window?.isVisible == true else { return }
        dashboard.daemonChanged(store.daemonStatus, api: store.api)
    }

    /// Opens a server of this computer. While the dashboard shows another
    /// computer, it asks to disconnect first, since the dashboard would
    /// otherwise show the other computer's server of that name.
    private func showLocalServer(_ name: String, terminal: Bool) {
        openLocal(route: "/" + name + (terminal ? "/terminal" : ""),
                  question: { L.t("Disconnect from \($0) to show \(name) on this computer?",
                                  "Rozłączyć się z \($0), aby pokazać \(name) na tym komputerze?") },
                  confirm: L.t("Disconnect and Show", "Rozłącz i pokaż"))
    }

    /// The app menu's Settings item: the dashboard's Settings dialog.
    @objc func showSettings(_ sender: Any?) {
        openDashboard(route: "settings")
    }

    /// Opens the coding-agent setup, which exists only for this computer.
    private func connectAgents() {
        openLocal(route: "settings/agents",
                  question: { L.t("Disconnect from \($0) to connect coding agents on this computer?",
                                  "Rozłączyć się z \($0), aby podłączyć agentów na tym komputerze?") },
                  confirm: L.t("Disconnect and Continue", "Rozłącz i kontynuuj"))
    }

    /// Opens a dashboard route about this computer, asking to disconnect
    /// first while the dashboard shows another one.
    private func openLocal(route: String, question: (String) -> String, confirm: String) {
        guard let remote = store.remote else {
            openDashboard(route: route)
            return
        }
        popover.performClose(nil)
        NSApp.activate()
        let alert = NSAlert()
        alert.messageText = L.t("The dashboard shows \(remote.peer.name)", "Panel pokazuje \(remote.peer.name)")
        alert.informativeText = question(remote.peer.name)
        alert.addButton(withTitle: confirm)
        alert.addButton(withTitle: L.t("Cancel", "Anuluj"))
        guard alert.runModal() == .alertFirstButtonReturn else { return }
        Task { @MainActor in
            if await store.disconnectRemote() { openDashboard(route: route) }
        }
    }

    /// Asks before the daemon stops the process holding the port of `v`
    /// and starts `v`; when the process outlasts SIGTERM, offers Force Kill
    /// for the process holding the port then.
    private func stopAndStart(_ v: Server) {
        guard let first = v.external, first.known else { return }
        popover.performClose(nil)
        NSApp.activate()
        let ask = NSAlert()
        let port = first.port ?? v.port
        let cmd = first.command ?? "?"
        ask.messageText = L.t("Stop the process on port \(port) and start \(v.name)?", "Zatrzymać proces na porcie \(port) i uruchomić \(v.name)?")
        ask.informativeText = L.t("\(cmd) (pid \(first.pid ?? 0)) is sent SIGTERM; once the port is free, \(v.name) starts. Unsaved work in that process is lost.",
                                  "Proces \(cmd) (pid \(first.pid ?? 0)) otrzyma sygnał SIGTERM; gdy port się zwolni, serwer \(v.name) zostanie uruchomiony. Niezapisana praca w tym procesie zostanie utracona.")
        ask.addButton(withTitle: L.t("Stop It and Start", "Zatrzymaj go i uruchom"))
        ask.addButton(withTitle: L.t("Cancel", "Anuluj"))
        guard ask.runModal() == .alertFirstButtonReturn else { return }
        Task { @MainActor in
            var holder = first
            var force = false
            while true {
                let still: PortHolder
                do {
                    guard case .busy(let h) = try await store.freePort(v, holder: holder, force: force) else { return }
                    still = h
                } catch {
                    // The panel is closed by now: the answer gets its own alert.
                    let failed = NSAlert()
                    failed.messageText = L.t("\(v.name) did not start", "Serwer \(v.name) nie został uruchomiony")
                    failed.informativeText = error.localizedDescription
                    NSApp.activate()
                    failed.runModal()
                    return
                }
                let alert = NSAlert()
                alert.messageText = L.t("Port \(still.port ?? port) is still busy", "Port \(still.port ?? port) jest nadal zajęty")
                alert.informativeText = L.t("\(still.command ?? "?") (pid \(still.pid ?? 0)) did not end after SIGTERM. Force Kill sends SIGKILL; unsaved work in it is lost.",
                                            "Proces \(still.command ?? "?") (pid \(still.pid ?? 0)) nie zakończył się po sygnale SIGTERM. „Wymuś zakończenie” wysyła SIGKILL; niezapisana praca w nim zostanie utracona.")
                alert.addButton(withTitle: L.t("Force Kill", "Wymuś zakończenie"))
                alert.addButton(withTitle: L.t("Cancel", "Anuluj"))
                NSApp.activate()
                guard alert.runModal() == .alertFirstButtonReturn else { return }
                holder = still
                force = true
            }
        }
    }

    private func installCLI() {
        popover.performClose(nil)
        Task { @MainActor in
            let alert = NSAlert()
            do {
                let link = try CommandLineTool.install()
                alert.messageText = L.t("Command line tool installed", "Zainstalowano narzędzie wiersza poleceń")
                var text = L.t("`portside` now points to this app: \(link.path)", "`portside` wskazuje teraz na tę aplikację: \(link.path)")
                if await !CommandLineTool.onLoginShellPath() {
                    if let cmd = CommandLineTool.pathCommand {
                        text += "\n\n" + L.t("To use it, add ~/.local/bin to your PATH: run this in a terminal, then open a new one.",
                                             "Aby go używać, dodaj ~/.local/bin do PATH: uruchom to w terminalu, a potem otwórz nowy.")
                        // Selectable, so it can be copied.
                        let field = NSTextField(labelWithString: cmd)
                        field.isSelectable = true
                        field.font = .monospacedSystemFont(ofSize: NSFont.smallSystemFontSize, weight: .regular)
                        field.sizeToFit()
                        alert.accessoryView = field
                    } else {
                        text += "\n\n" + L.t("Add ~/.local/bin to your PATH to use it.", "Dodaj ~/.local/bin do PATH, aby używać polecenia portside.")
                    }
                }
                alert.informativeText = text
            } catch {
                alert.alertStyle = .warning
                alert.messageText = L.t("Could not install the command line tool", "Nie udało się zainstalować narzędzia wiersza poleceń")
                alert.informativeText = error.localizedDescription
            }
            NSApp.activate()
            alert.runModal()
        }
    }
}

/// AppKit entry point. A SwiftUI App with only a Settings scene would open an
/// empty settings window, so the app sets up its menu and delegate itself.
@main
enum PortsideMain {
    static func main() {
        let app = NSApplication.shared
        let delegate = AppDelegate()
        app.delegate = delegate
        app.mainMenu = MainMenu.build()
        withExtendedLifetime(delegate) { app.run() }
    }
}

/// The menu bar shown while the dashboard window is open. Edit commands make
/// copy and paste work in the web view.
enum MainMenu {
    static func build() -> NSMenu {
        let main = NSMenu()
        let name = Brand.name

        let appMenu = NSMenu()
        appMenu.addItem(withTitle: L.t("About \(name)", "O aplikacji \(name)"), action: #selector(NSApplication.orderFrontStandardAboutPanel(_:)), keyEquivalent: "")
        appMenu.addItem(.separator())
        // Reaches AppDelegate through the responder chain.
        appMenu.addItem(withTitle: L.t("Settings…", "Ustawienia…"), action: #selector(AppDelegate.showSettings(_:)), keyEquivalent: ",")
        appMenu.addItem(.separator())
        appMenu.addItem(withTitle: L.t("Hide \(name)", "Ukryj \(name)"), action: #selector(NSApplication.hide(_:)), keyEquivalent: "h")
        appMenu.addItem(.separator())
        appMenu.addItem(withTitle: L.t("Quit \(name)", "Zakończ \(name)"), action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        add(appMenu, title: name, to: main)

        let edit = NSMenu(title: L.t("Edit", "Edycja"))
        edit.addItem(withTitle: L.t("Undo", "Cofnij"), action: Selector(("undo:")), keyEquivalent: "z")
        let redo = edit.addItem(withTitle: L.t("Redo", "Powtórz"), action: Selector(("redo:")), keyEquivalent: "z")
        redo.keyEquivalentModifierMask = [.command, .shift]
        edit.addItem(.separator())
        edit.addItem(withTitle: L.t("Cut", "Wytnij"), action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        edit.addItem(withTitle: L.t("Copy", "Kopiuj"), action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        edit.addItem(withTitle: L.t("Paste", "Wklej"), action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        edit.addItem(withTitle: L.t("Select All", "Zaznacz wszystko"), action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        add(edit, title: edit.title, to: main)

        let window = NSMenu(title: L.t("Window", "Okno"))
        window.addItem(withTitle: L.t("Close", "Zamknij"), action: #selector(NSWindow.performClose(_:)), keyEquivalent: "w")
        window.addItem(withTitle: L.t("Minimize", "Minimalizuj"), action: #selector(NSWindow.performMiniaturize(_:)), keyEquivalent: "m")
        window.addItem(withTitle: L.t("Zoom", "Powiększ"), action: #selector(NSWindow.performZoom(_:)), keyEquivalent: "")
        add(window, title: window.title, to: main)
        NSApp.windowsMenu = window
        return main
    }

    private static func add(_ menu: NSMenu, title: String, to main: NSMenu) {
        let item = NSMenuItem(title: title, action: nil, keyEquivalent: "")
        item.submenu = menu
        main.addItem(item)
    }
}

/// Renders a SwiftUI view in an offscreen window at 2x into a PNG.
@MainActor
enum PanelRenderer {
    static func render<V: View>(_ view: V, to path: String) {
        let host = NSHostingView(rootView: view)
        let size = host.fittingSize
        let window = NSWindow(contentRect: NSRect(x: -20000, y: -20000, width: size.width, height: size.height),
                              styleMask: [.borderless], backing: .buffered, defer: false)
        window.appearance = NSApp.appearance
        window.contentView = host
        window.orderFrontRegardless()
        host.frame = NSRect(origin: .zero, size: size)
        host.layoutSubtreeIfNeeded()
        host.display()
        let rect = host.bounds
        guard let rep = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: Int(rect.width * 2), pixelsHigh: Int(rect.height * 2),
                                         bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false,
                                         colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0) else { return }
        rep.size = rect.size
        host.cacheDisplay(in: rect, to: rep)
        window.orderOut(nil)
        if let data = rep.representation(using: .png, properties: [:]) {
            try? data.write(to: URL(fileURLWithPath: path))
        }
    }
}
