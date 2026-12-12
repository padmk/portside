import AppKit
import WebKit

extension WKNavigationResponse {
    /// WebKit exposes this getter on macOS 27 even in apps built with the 26 SDK.
    @objc var dashboardNavigation: WKNavigation? {
        let key = "mainFrameNavigation"
        guard responds(to: NSSelectorFromString(key)) else { return nil }
        return value(forKey: key) as? WKNavigation
    }
}

/// The dashboard in a native window. Links that leave the dashboard open in
/// the default browser. What the window shows is `DashboardModel`'s; this
/// class runs its effects and turns WebKit's callbacks into its events, all
/// through `webKit(_:_:)`, which tags each with its navigation.
@MainActor
final class DashboardWindowController: NSWindowController, NSWindowDelegate, WKNavigationDelegate, WKUIDelegate {
    private let webView: WKWebView
    private(set) var model = DashboardModel()
    /// The one sign-in request and the one timer under way, each with its
    /// id; cancelled once the model no longer waits for that id.
    private var signIn: (id: Int, task: Task<Void, Never>)?
    private var timer: (id: Int, task: Task<Void, Never>)?
    /// WebKit's navigations with the model's ids: the window's own, named
    /// when it starts them, and those the page began, numbered when WebKit
    /// reports their start.
    private let navigations = NSMapTable<WKNavigation, NavigationTag>.weakToStrongObjects()
    private var pageNavigations = 0
    /// Events that arrive while effects run (a `refresh` answered at once)
    /// wait their turn.
    private var queued: [DashboardModel.Event] = []
    private var reducing = false
    /// Gets a sign-in link from the daemon; replaced in tests.
    var requestSignIn: (APIClient, String) async throws -> APIClient.SignInLink = { try await $0.signInLink(next: $1) }
    /// Starts a navigation of the window's own in the web view; replaced in tests.
    lazy var startNavigation: (DashboardModel.Content) -> WKNavigation? = { [unowned self] in self.load($0) }
    var onClose: (() -> Void)?
    /// Asked to follow the daemon again after a failed load (`daemonChanged`).
    var onRetry: (() -> Void)?
    /// A button on the status page: "start", "stop-servers" or "edit-config".
    var onAction: ((String) -> Void)?

    init() {
        let config = WKWebViewConfiguration()
        config.websiteDataStore = .default()
        webView = WKWebView(frame: .zero, configuration: config)
        webView.isInspectable = true
        webView.allowsBackForwardNavigationGestures = false
        webView.setValue(false, forKey: "drawsBackground")

        let window = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 1320, height: 860),
            styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView],
            backing: .buffered, defer: false)
        window.title = Brand.name
        window.titlebarAppearsTransparent = false
        window.minSize = NSSize(width: 900, height: 560)
        window.contentView = webView
        window.setFrameAutosaveName("Dashboard")
        if !window.setFrameUsingName("Dashboard") { window.center() }
        window.tabbingMode = .disallowed
        super.init(window: window)
        window.delegate = self
        webView.navigationDelegate = self
        webView.uiDelegate = self
        let bridge = AppBridge(owner: self)
        for name in [AppBridge.loginItemMessage, AppBridge.proposalMessage, AppBridge.appIconMessage] {
            config.userContentController.addScriptMessageHandler(bridge, contentWorld: .page, name: name)
        }
        updateBridge()
        // A change from the panel reaches the next page the dashboard loads.
        NotificationCenter.default.addObserver(forName: .appSettingsChanged, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.updateBridge() }
        }
    }

    required init?(coder: NSCoder) { fatalError() }

    /// Brings the window to the front.
    func present() {
        showWindow(nil)
        window?.makeKeyAndOrderFront(nil)
        NSApp.activate()
    }

    /// Shows the dashboard, optionally at a route (see `DashboardModel.Route`),
    /// once the daemon answers, else the daemon's status. The first load
    /// goes through a one-time sign-in link so the page gets its session.
    func show(route: String?, status: Store.DaemonStatus, api: APIClient?) {
        send(.opened(route: route, shownRoute: shownRoute(), status: status, api: api))
    }

    /// Follows the daemon's status while the window is visible.
    func daemonChanged(_ status: Store.DaemonStatus, api: APIClient?) {
        send(.daemonChanged(status, api: api, shownRoute: shownRoute()))
    }

    /// After the daemon restarted: a cold start gives the dashboard a new
    /// host, so the window signs in there again, on the route it shows. A
    /// hidden window signs in when it shows next.
    func daemonRestarted(api: APIClient) {
        send(.daemonRestarted(api: api, shownRoute: shownRoute(), visible: window?.isVisible == true))
    }

    /// The route the dashboard shows.
    private func shownRoute() -> String? {
        guard let f = webView.url?.fragment, f.hasPrefix("/") else { return nil }
        return f
    }

    private func send(_ event: DashboardModel.Event) {
        queued.append(event)
        guard !reducing else { return }
        reducing = true
        defer { reducing = false }
        while !queued.isEmpty {
            let effects = model.reduce(queued.removeFirst(), now: Date())
            effects.forEach(run)
            if let signIn, signIn.id != model.pendingRequest {
                signIn.task.cancel()
                self.signIn = nil
            }
            if let timer, timer.id != model.pendingTimer {
                timer.task.cancel()
                self.timer = nil
            }
        }
    }

    private func run(_ effect: DashboardModel.Effect) {
        switch effect {
        case let .requestSignIn(id, api, next):
            // The request this one replaces is cancelled here; one the model
            // stops waiting for otherwise, after the event (see `send`).
            signIn?.task.cancel()
            let request = requestSignIn
            signIn = (id, Task { @MainActor [weak self] in
                // Replaced before it began: the daemon is not asked.
                guard !Task.isCancelled else { return }
                let link = try? await request(api, next)
                // A cancelled request's answer names an id the model no longer waits for.
                self?.send(.signInAnswered(request: id, link: link))
            })
        case let .navigate(id, content):
            if let navigation = startNavigation(content) {
                navigations.setObject(NavigationTag(.window(id)), forKey: navigation)
            }
        case .setHash(let route):
            let hash = jsString("#" + route)
            webView.evaluateJavaScript("(\(Self.menuNavigation))(\(hash), true)")
        case let .startTimer(id, delay):
            timer?.task.cancel()
            timer = (id, Task { @MainActor [weak self] in
                // A cancelled timer fires at once, with an id the model no longer waits for.
                try? await Task.sleep(for: .seconds(delay))
                self?.send(.timerFired(id))
            })
        case .refresh:
            onRetry?()
        case .perform(let action):
            onAction?(action)
        }
    }

    /// Loads what a navigation of the window's own shows.
    private func load(_ content: DashboardModel.Content) -> WKNavigation? {
        switch content {
        case .dashboard(let url):
            updateBridge()
            return webView.load(URLRequest(url: url))
        case .status(let status):
            return webView.loadHTMLString(statusPage(status), baseURL: nil)
        case .signInFailed(let seconds):
            return webView.loadHTMLString(page(signInFailedBody(retryIn: seconds)), baseURL: nil)
        }
    }

    private func signInFailedBody(retryIn seconds: TimeInterval) -> String {
        let s = Int(seconds.rounded(.up))
        let when = s >= 60 ? "\((s + 59) / 60) min" : "\(s) s"
        return "<p>The dashboard could not sign in.</p>"
            + "<p class=note>Trying again in \(when).</p>"
            + actionButton(DashboardModel.signInAction, "Try Again")
    }

    private func jsString(_ s: String) -> String {
        let data = try? JSONSerialization.data(withJSONObject: [s])
        let arr = data.flatMap { String(data: $0, encoding: .utf8) } ?? "[\"\"]"
        return String(arr.dropFirst().dropLast())
    }

    private func html(_ s: String) -> String {
        s.replacingOccurrences(of: "&", with: "&amp;").replacingOccurrences(of: "<", with: "&lt;").replacingOccurrences(of: ">", with: "&gt;")
    }

    private func statusPage(_ status: Store.DaemonStatus) -> String {
        var body: String
        switch status {
        case .stopped:
            body = "<p>The daemon is stopped. Servers it started may still be running.</p>"
                + actionButton("start", "Start") + actionButton("stop-servers", "Stop Servers")
        case .configError(let err):
            body = "<p>The config file has an error, so the daemon cannot start:</p>"
                + "<pre>\(html(err))</pre>"
                + actionButton("edit-config", "Edit Configuration")
        case .unreachable, .connecting, .connected:
            body = "<p>Waiting for the daemon...</p>"
            if case .unreachable(let msg) = status { body += "<p class=note>\(html(msg))</p>" }
        }
        return page(body)
    }

    /// A button of the window's own pages, handled in the navigation policy.
    private func actionButton(_ action: String, _ label: String) -> String {
        "<a class=button href=\"\(Self.actionScheme):\(action)\">\(label)</a>"
    }

    private func page(_ body: String) -> String {
        """
        <html><head><meta name="color-scheme" content="light dark"><style>
        body{font:14px -apple-system;display:grid;place-items:center;height:100vh;margin:0;color:#888;background:transparent;text-align:center}
        main{max-width:560px;padding:24px}
        pre{white-space:pre-wrap;text-align:left;font:12px ui-monospace,monospace;color:CanvasText}
        .note{font-size:12px}
        .button{display:inline-block;margin-top:8px;padding:5px 16px;border-radius:6px;background:#0a84ff;color:#fff;text-decoration:none}
        </style></head><body><main>\(body)</main></body></html>
        """
    }

    static let actionScheme = "app-action"

    func windowWillClose(_ notification: Notification) {
        send(.closed)
        // A load the closed window does not keep is not finished.
        if model.activeNavigation == nil, webView.isLoading { webView.stopLoading() }
        onClose?()
    }

    // MARK: WebKit's callbacks

    /// Where a WebKit callback says which navigation it is about.
    private enum Source {
        /// The callback names its navigation.
        case navigation(WKNavigation?)
        /// A response, which names its navigation from macOS 27 on.
        case response(WKNavigationResponse)
        /// A link in the document the web view shows.
        case shownDocument
    }

    /// The only way a WebKit callback reaches the model: tagged with the
    /// navigation it belongs to, which the model checks against the active
    /// one. A callback about no navigation the window knows is dropped here.
    private func webKit(_ source: Source, _ event: DashboardModel.WebEvent) {
        let id: DashboardModel.NavigationID?
        switch source {
        case .navigation(let navigation?):
            if let tag = navigations.object(forKey: navigation) {
                id = tag.id
            } else if case .started = event {
                // One the page began (a link or a reload).
                pageNavigations += 1
                id = .page(pageNavigations)
                navigations.setObject(NavigationTag(.page(pageNavigations)), forKey: navigation)
            } else {
                id = nil
            }
        case .navigation(nil):
            id = nil
        case .response(let response):
            if let navigation = response.dashboardNavigation {
                id = navigations.object(forKey: navigation)?.id
            } else {
                id = model.lastStarted
            }
        case .shownDocument:
            id = model.shownNavigation
        }
        guard let id else { return }
        send(.web(id, event))
    }

    // Keep navigation inside the dashboard; everything else goes to the browser.
    func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction, decisionHandler: @escaping @MainActor (WKNavigationActionPolicy) -> Void) {
        guard let url = action.request.url else { return decisionHandler(.allow) }
        if url.scheme == Self.actionScheme {
            webKit(.shownDocument, .action(url.absoluteString.dropFirst(Self.actionScheme.count + 1).description))
            return decisionHandler(.cancel)
        }
        // The sign-in link itself is on 127.0.0.1; the daemon forwards it.
        if url.scheme == "about" || isDashboard(url) || url == model.session?.link {
            return decisionHandler(.allow)
        }
        openExternally(url)
        decisionHandler(.cancel)
    }

    /// Opens a link from the dashboard in the default browser. Only web
    /// addresses: a page shown in the window must not reach files or other
    /// apps' URL schemes through it.
    private func openExternally(_ url: URL) {
        guard let scheme = url.scheme?.lowercased(), scheme == "http" || scheme == "https" else { return }
        NSWorkspace.shared.open(url)
    }

    func webView(_ webView: WKWebView, decidePolicyFor response: WKNavigationResponse, decisionHandler: @escaping @MainActor (WKNavigationResponsePolicy) -> Void) {
        if response.isForMainFrame, let http = response.response as? HTTPURLResponse {
            if http.value(forHTTPHeaderField: RequestSigner.header("Sign-In")) != nil {
                webKit(.response(response), .signInPageReceived(shownRoute: shownRoute()))
            } else if let url = http.url, isDashboard(url), http.statusCode < 400 {
                webKit(.response(response), .dashboardAnswered)
            }
        }
        decisionHandler(.allow)
    }

    func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration, for action: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        if let url = action.request.url { openExternally(url) }
        return nil
    }

    func webView(_ webView: WKWebView, didStartProvisionalNavigation navigation: WKNavigation!) {
        webKit(.navigation(navigation), .started)
    }

    func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {
        webKit(.navigation(navigation), .committed)
    }

    func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) { loadFailed(navigation, error) }
    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) { loadFailed(navigation, error) }

    private func loadFailed(_ failed: WKNavigation?, _ error: Error) {
        // A navigation the policy cancelled (a link opened elsewhere, an app action) is no failure.
        let e = error as NSError
        if e.code == NSURLErrorCancelled || (e.domain == "WebKitErrorDomain" && e.code == 102) { return }
        webKit(.navigation(failed), .failed(shownRoute: shownRoute()))
    }

    /// Bind menu links to the same history.state.machine that the dashboard
    /// checks before selecting a server. On a cold sign-in do this before the
    /// page reads its hash. On an existing page publish both values at once.
    static let menuNavigation = #"""
    (hash, live) => {
        const match = /^#\/@([a-zA-Z0-9.-]*)(\/[a-z0-9-]+(?:\/terminal)?)$/.exec(hash)
        if (!match) {
            if (live) location.hash = hash
            return
        }
        const target = '#' + match[2]
        if (live) {
            history.pushState({machine: match[1]}, '', target)
            window.dispatchEvent(new HashChangeEvent('hashchange'))
        } else {
            history.replaceState({machine: match[1]}, '', target)
        }
    }
    """#

    /// The app's state the dashboard reads at document start: whether the app
    /// opens at login, whether the user has chosen (kept by the app, since
    /// the dashboard's origin changes with each cold start of the daemon), and
    /// the Dock icon. The dashboard shows its controls only when this exists.
    fileprivate func updateBridge() {
        let content = webView.configuration.userContentController
        content.removeAllUserScripts()
        let source = "window.\(AppBridge.global) = Object.freeze({ loginItem: \(LoginItem.isEnabled), loginItemDecided: \(LoginItem.decided), appIcon: \(jsString(AppIconStyle.current.rawValue)) })"
        content.addUserScript(WKUserScript(source: source + ";(\(Self.menuNavigation))(location.hash, false)", injectionTime: .atDocumentStart, forMainFrameOnly: true))
    }

    /// Whether a bridge message comes from the dashboard's own page.
    fileprivate func fromDashboard(_ message: WKScriptMessage) -> Bool {
        guard message.frameInfo.isMainFrame, let session = model.session else { return false }
        let origin = message.frameInfo.securityOrigin
        return origin.protocol == "http" && origin.host == session.dashboardHost && origin.port == session.api.base.port
    }

    private func isDashboard(_ url: URL) -> Bool {
        guard let session = model.session, url.port == session.api.base.port else { return false }
        return url.host == session.dashboardHost
    }
}

/// A navigation's id, as the value of a map keyed by WebKit's navigations.
private final class NavigationTag {
    let id: DashboardModel.NavigationID
    init(_ id: DashboardModel.NavigationID) { self.id = id }
}

/// What the app lets the dashboard change: launch at login and the Dock icon.
/// The page posts `true` or `false` to the `loginItem` handler (the user
/// flipped its switch) or to `loginItemProposal` (the user went on with the
/// page's proposal, which applies only while no choice has been made, so a
/// page loaded before a change in the menu never undoes it), or an icon style
/// to `appIcon` (`null` asks for the current one), and gets the resulting
/// state back, or an error.
@MainActor
private final class AppBridge: NSObject, WKScriptMessageHandlerWithReply {
    static let loginItemMessage = "loginItem"
    static let proposalMessage = "loginItemProposal"
    static let appIconMessage = "appIcon"
    /// The global the user script sets.
    static let global = "appBridge"

    /// The web view's configuration keeps the handler, and the controller
    /// owns the web view.
    private weak var owner: DashboardWindowController?

    init(owner: DashboardWindowController) { self.owner = owner }

    func userContentController(_ userContentController: WKUserContentController, didReceive message: WKScriptMessage,
                               replyHandler: @escaping @MainActor (Any?, String?) -> Void) {
        guard let owner, owner.fromDashboard(message) else { return replyHandler(nil, "not allowed") }
        if message.name == Self.appIconMessage {
            if message.body is NSNull { return replyHandler(AppIconStyle.current.rawValue, nil) }
            guard let name = message.body as? String, let style = AppIconStyle(rawValue: name) else {
                return replyHandler(nil, "expected an icon style")
            }
            AppIconStyle.current = style
            return replyHandler(AppIconStyle.current.rawValue, nil)
        }
        // Only a JavaScript boolean: numbers arrive as NSNumber too.
        guard let body = message.body as? NSNumber, CFGetTypeID(body) == CFBooleanGetTypeID() else {
            return replyHandler(nil, "expected true or false")
        }
        if message.name == Self.proposalMessage, LoginItem.decided {
            owner.updateBridge()
            return replyHandler(LoginItem.isEnabled, nil)
        }
        guard message.name == Self.loginItemMessage || message.name == Self.proposalMessage else {
            return replyHandler(nil, "unknown message")
        }
        var failure: String?
        LoginItem.set(body.boolValue) { failure = $0 }
        if let failure { return replyHandler(nil, failure) }
        replyHandler(LoginItem.isEnabled, nil)
    }
}
