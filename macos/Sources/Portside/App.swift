import AppKit
import SwiftUI

/// Actions the menu panel asks the app to perform.
@MainActor
struct AppActions {
    let openDashboard: () -> Void
    let showServer: (MenuComputer, String, Bool) -> Void
    let openURL: (String) -> Void
    let copy: (String) -> Void
    let installCLI: () -> Void
    let connectAgents: () -> Void
    let about: () -> Void
    /// Asks before stopping the process holding a server's port; the
    /// server starts only with its own Start.
    let freePort: (Server) -> Void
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
        notifier.onRestart = { [weak self] name in self?.store.perform("restart", name, on: .local) }
        notifier.onShow = { [weak self] name, terminal in self?.showLocalServer(name, terminal: terminal) }

        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        statusItem.button?.image = StatusIcon.image(for: Store.Summary(offline: true), parts: store.summaryParts)
        statusItem.button?.action = #selector(togglePopover(_:))
        statusItem.button?.target = self
        statusItem.button?.sendAction(on: [.leftMouseUp, .rightMouseUp])

        let actions = AppActions(
            openDashboard: { [weak self] in self?.openDashboard(route: nil) },
            showServer: { [weak self] computer, name, terminal in
                guard let self, self.store.accepts(computer) else { return }
                if computer.isLocal {
                    self.showLocalServer(name, terminal: terminal)
                } else {
                    self.openDashboard(route: computer.route(name, terminal: terminal))
                }
            },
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
            freePort: { [weak self] v in self?.freePort(v) })
        popover.behavior = .transient
        popover.animates = false
        popover.delegate = self
        let panel = NSHostingController(rootView: MenuPanel(store: store, actions: actions))
        // The popover follows the panel's size; without this it places itself
        // for its default size and then grows upwards past the screen.
        panel.sizingOptions = [.preferredContentSize]
        popover.contentViewController = panel

        store.onSummaryChange = { [weak self] s, parts in
            self?.statusItem.button?.image = StatusIcon.image(for: s, parts: parts)
            self?.statusItem.button?.setAccessibilityLabel(StatusIcon.accessibility(parts))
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
                case "stop-servers": self?.store.stopServers()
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
        openLocal(route: MenuComputer.local.route(name, terminal: terminal),
                  question: { "Disconnect from \($0) to show \(name) on this computer?" },
                  confirm: "Disconnect and Show")
    }

    /// The app menu's Settings item: the dashboard's Settings dialog.
    @objc func showSettings(_ sender: Any?) {
        openDashboard(route: "settings")
    }

    /// Opens the coding-agent setup, which exists only for this computer.
    private func connectAgents() {
        openLocal(route: "settings/agents",
                  question: { "Disconnect from \($0) to connect coding agents on this computer?" },
                  confirm: "Disconnect and Continue")
    }

    /// Opens a dashboard route about this computer, asking to disconnect
    /// first while the dashboard shows another one.
    private func openLocal(route: String, question: (String) -> String, confirm: String) {
        guard let remote = store.remote else {
            openDashboard(route: route)
            return
        }
        popover.performClose(nil)
        guard ask("The dashboard shows \(remote.peer.name)",
                  question(remote.peer.name), confirm: confirm) else { return }
        Task { @MainActor in
            if await store.disconnectRemote() { openDashboard(route: route) }
        }
    }

    /// Asks before the daemon stops the process holding the port of `v`;
    /// when the process outlasts SIGTERM, offers Force Kill for the process
    /// holding the port then. `v` starts only with its own Start.
    private func freePort(_ v: Server) {
        guard let first = v.external, first.known else { return }
        popover.performClose(nil)
        let port = first.port ?? v.port
        let cmd = first.command ?? "?"
        guard ask("Free port \(port) for \(v.name)?",
                  "\(cmd) (pid \(first.pid ?? 0)) will receive SIGTERM. Unsaved work may be lost. If an automatic restart is pending, \(v.name) may start once the port is free.",
                  confirm: "Free Port") else { return }
        Task { @MainActor in
            var holder = first
            var force = false
            while true {
                let still: PortHolder
                do {
                    let result = try await store.freePort(holder, port: port, force: force)
                    guard case .busy(let h) = result else {
                        tell("Port \(port) is free", "Check the status of \(v.name) before starting it.")
                        return
                    }
                    still = h
                } catch {
                    // The panel is closed by now: the answer gets its own alert.
                    tell("Port \(port) was not freed", error.localizedDescription)
                    return
                }
                guard ask("Port \(still.port ?? port) is still busy",
                          "\(still.command ?? "?") (pid \(still.pid ?? 0)) holds the port now. Force Kill sends SIGKILL. Unsaved work in that process is lost.",
                          confirm: "Force Kill") else { return }
                holder = still
                force = true
            }
        }
    }

    /// Says something in an alert with an OK button.
    private func tell(_ title: String, _ text: String) {
        let alert = NSAlert()
        alert.messageText = title
        alert.informativeText = text
        NSApp.activate()
        alert.runModal()
    }

    /// Asks in an alert with a confirming button and Cancel; true when confirmed.
    private func ask(_ title: String, _ text: String, confirm: String) -> Bool {
        let alert = NSAlert()
        alert.messageText = title
        alert.informativeText = text
        alert.addButton(withTitle: confirm)
        alert.addButton(withTitle: "Cancel")
        NSApp.activate()
        return alert.runModal() == .alertFirstButtonReturn
    }

    private func installCLI() {
        popover.performClose(nil)
        Task { @MainActor in
            let alert = NSAlert()
            do {
                let link = try CommandLineTool.install()
                alert.messageText = "Command line tool installed"
                var text = "`portside` now points to this app: \(link.path)"
                if await !CommandLineTool.onLoginShellPath() {
                    if let cmd = CommandLineTool.pathCommand {
                        text += "\n\nTo use it, add ~/.local/bin to your PATH: run this in a terminal, then open a new one."
                        // Selectable, so it can be copied.
                        let field = NSTextField(labelWithString: cmd)
                        field.isSelectable = true
                        field.font = .monospacedSystemFont(ofSize: NSFont.smallSystemFontSize, weight: .regular)
                        field.sizeToFit()
                        alert.accessoryView = field
                    } else {
                        text += "\n\nAdd ~/.local/bin to your PATH to use it."
                    }
                }
                alert.informativeText = text
            } catch {
                alert.alertStyle = .warning
                alert.messageText = "Could not install the command line tool"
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
        appMenu.addItem(withTitle: "About \(name)", action: #selector(NSApplication.orderFrontStandardAboutPanel(_:)), keyEquivalent: "")
        appMenu.addItem(.separator())
        // Reaches AppDelegate through the responder chain.
        appMenu.addItem(withTitle: "Settings…", action: #selector(AppDelegate.showSettings(_:)), keyEquivalent: ",")
        appMenu.addItem(.separator())
        appMenu.addItem(withTitle: "Hide \(name)", action: #selector(NSApplication.hide(_:)), keyEquivalent: "h")
        appMenu.addItem(.separator())
        appMenu.addItem(withTitle: "Quit \(name)", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        add(appMenu, title: name, to: main)

        let edit = NSMenu(title: "Edit")
        edit.addItem(withTitle: "Undo", action: Selector(("undo:")), keyEquivalent: "z")
        let redo = edit.addItem(withTitle: "Redo", action: Selector(("redo:")), keyEquivalent: "z")
        redo.keyEquivalentModifierMask = [.command, .shift]
        edit.addItem(.separator())
        edit.addItem(withTitle: "Cut", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        edit.addItem(withTitle: "Copy", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        edit.addItem(withTitle: "Paste", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        edit.addItem(withTitle: "Select All", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        add(edit, title: edit.title, to: main)

        let window = NSMenu(title: "Window")
        window.addItem(withTitle: "Close", action: #selector(NSWindow.performClose(_:)), keyEquivalent: "w")
        window.addItem(withTitle: "Minimize", action: #selector(NSWindow.performMiniaturize(_:)), keyEquivalent: "m")
        window.addItem(withTitle: "Zoom", action: #selector(NSWindow.performZoom(_:)), keyEquivalent: "")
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
