import AppKit
import Testing
import WebKit
@testable import Portside

/// The window controller: sign-in requests the model no longer waits for,
/// and WebKit's callbacks about navigations it has since replaced.
@MainActor
struct DashboardSignInTests {
    /// Holds each sign-in request until the test answers it.
    final class PendingSignIns {
        var waiting: [CheckedContinuation<APIClient.SignInLink, Error>] = []
        /// The routes asked for, in order.
        var asked: [String] = []
        /// Whether each request's task was cancelled when it was answered.
        var cancelled: [Bool] = []

        func request(next: String) async throws -> APIClient.SignInLink {
            asked.append(next)
            do {
                let link = try await withCheckedThrowingContinuation { waiting.append($0) }
                cancelled.append(Task.isCancelled)
                return link
            } catch {
                cancelled.append(Task.isCancelled)
                throw error
            }
        }

        /// Waits until `n` requests are pending, up to 2 seconds.
        func wait(for n: Int) async {
            let deadline = Date().addingTimeInterval(2)
            while waiting.count < n, Date() < deadline { await Task.yield() }
        }
    }

    /// Navigations the window starts, taken from a web view of the test's
    /// own, so the test holds each one and reports WebKit's callbacks itself.
    @MainActor final class Loads {
        let webView = WKWebView()
        var started: [(content: DashboardModel.Content, navigation: WKNavigation)] = []

        func start(_ content: DashboardModel.Content) -> WKNavigation? {
            guard let navigation = webView.loadHTMLString("", baseURL: nil) else { return nil }
            webView.stopLoading()
            started.append((content, navigation))
            return navigation
        }

        /// A navigation the page began, which the window did not start.
        func pageNavigation() -> WKNavigation? {
            let navigation = webView.loadHTMLString("", baseURL: nil)
            webView.stopLoading()
            return navigation
        }
    }

    /// The fakes below, never released: WebKit's `dealloc` of these classes
    /// expects an object WebKit made and traps on one made here.
    static var keptAlive: [NSObject] = []

    /// A main-frame response WebKit reports for a navigation.
    final class FakeResponse: WKNavigationResponse {
        private let http: HTTPURLResponse
        private let navigation: WKNavigation?

        init(url: URL, headers: [String: String] = [:], navigation: WKNavigation?) {
            http = HTTPURLResponse(url: url, statusCode: 200, httpVersion: "HTTP/1.1", headerFields: headers)!
            self.navigation = navigation
            super.init()
            DashboardSignInTests.keptAlive.append(self)
        }

        override var isForMainFrame: Bool { true }
        override var response: URLResponse { http }
        override var dashboardNavigation: WKNavigation? { navigation }
    }

    /// A click on a link of the page shown.
    final class FakeAction: WKNavigationAction {
        private let url: URL
        init(_ url: String) {
            self.url = URL(string: url)!
            super.init()
            DashboardSignInTests.keptAlive.append(self)
        }
        override var request: URLRequest { URLRequest(url: url) }
    }

    private let api = APIClient(base: URL(string: "http://127.0.0.1:1")!, token: nil)
    /// A link whose load succeeds, so no failure of WebKit's own races the test.
    private let link = APIClient.SignInLink(url: URL(string: "about:blank")!, dashboardHost: "x.localhost")
    /// The dashboard host's answer.
    private func dashboardAnswer(_ navigation: WKNavigation?) -> FakeResponse {
        FakeResponse(url: URL(string: "http://x.localhost:1/")!, navigation: navigation)
    }
    private func signInPage(_ navigation: WKNavigation?) -> FakeResponse {
        FakeResponse(url: URL(string: "http://127.0.0.1:1/")!, headers: [RequestSigner.header("Sign-In"): "1"], navigation: navigation)
    }

    private func controller(_ pending: PendingSignIns, _ loads: Loads? = nil) -> DashboardWindowController {
        let wc = DashboardWindowController()
        wc.requestSignIn = { _, next in try await pending.request(next: next) }
        if let loads { wc.startNavigation = { loads.start($0) } }
        return wc
    }

    private func settle() async {
        for _ in 0..<20 { await Task.yield() }
    }

    /// Signs in at route and loads the link; returns the load's navigation.
    private func signIn(_ wc: DashboardWindowController, _ pending: PendingSignIns, _ loads: Loads, route: String?) async -> WKNavigation? {
        let count = loads.started.count
        wc.show(route: route, status: .connected, api: api)
        await pending.wait(for: 1)
        guard !pending.waiting.isEmpty else { return nil }
        pending.waiting.removeFirst().resume(returning: link)
        await settle()
        guard loads.started.count == count + 1, case .dashboard = loads.started.last?.content else { return nil }
        return loads.started.last?.navigation
    }

    private func page(_ wc: DashboardWindowController) -> DashboardModel.Page? {
        if case .loaded(let l) = wc.model.phase { return l.page }
        return nil
    }

    /// The daemon stopped while the dashboard was signing in: the request
    /// is cancelled, the stopped page stays, and the late link does not
    /// open the dashboard.
    @Test func lateLinkKeepsTheStatusPage() async {
        let pending = PendingSignIns()
        let wc = controller(pending, Loads())
        wc.show(route: nil, status: .connected, api: api)
        await pending.wait(for: 1)
        wc.daemonChanged(.stopped, api: nil)
        pending.waiting.removeFirst().resume(returning: link)
        await settle()
        #expect(pending.cancelled == [true])
        guard case .status(let page) = wc.model.phase else { Issue.record("\(wc.model.phase)"); return }
        #expect(page.status == .stopped)
    }

    /// The window closed while signing in: the late link does not open it.
    @Test func lateLinkAfterCloseIsDropped() async {
        let pending = PendingSignIns()
        let wc = controller(pending, Loads())
        wc.show(route: nil, status: .connected, api: api)
        await pending.wait(for: 1)
        wc.windowWillClose(Notification(name: NSWindow.willCloseNotification))
        pending.waiting.removeFirst().resume(returning: link)
        await settle()
        guard case .closed = wc.model.phase else { Issue.record("\(wc.model.phase)"); return }
    }

    /// Two sign-ins in a row: the older request is cancelled, the newer one
    /// opens, and the older one failing late changes nothing.
    @Test func olderLoadDoesNotWin() async {
        let pending = PendingSignIns()
        let wc = controller(pending, Loads())
        wc.show(route: "/a", status: .connected, api: api)
        await pending.wait(for: 1)
        wc.show(route: "/b", status: .connected, api: api)
        await pending.wait(for: 2)
        pending.waiting.removeLast().resume(returning: link)
        await settle()
        pending.waiting.removeFirst().resume(throwing: URLError(.timedOut))
        await settle()
        #expect(pending.asked == ["/#/a", "/#/b"])
        #expect(pending.cancelled == [false, true])
        #expect(page(wc).map { if case .opening("/b") = $0 { true } else { false } } == true)
    }

    /// A sign-in replaced before its task ran never asks the daemon.
    @Test func replacedSignInIsNotRequested() async {
        let pending = PendingSignIns()
        let wc = controller(pending, Loads())
        wc.show(route: "/a", status: .connected, api: api)
        wc.show(route: "/b", status: .connected, api: api)
        await pending.wait(for: 1)
        await settle()
        #expect(pending.asked == ["/#/b"])
    }

    /// A failure of the window's load it has since replaced, and one of a
    /// navigation it never saw, leave the newer load; one of the newer load
    /// itself waits for the daemon, unless the load was only cancelled.
    @Test func failureOfAReplacedNavigationIsDropped() async {
        let pending = PendingSignIns()
        let loads = Loads()
        let wc = controller(pending, loads)
        guard let first = await signIn(wc, pending, loads, route: "/a"),
              let second = await signIn(wc, pending, loads, route: "/b"),
              let unknown = loads.pageNavigation() else { Issue.record("no navigation"); return }
        wc.webView(loads.webView, didFailProvisionalNavigation: first, withError: URLError(.timedOut))
        wc.webView(loads.webView, didFail: first, withError: URLError(.timedOut))
        wc.webView(loads.webView, didFail: unknown, withError: URLError(.timedOut))
        #expect(page(wc).map { if case .opening("/b") = $0 { true } else { false } } == true)
        wc.webView(loads.webView, didFailProvisionalNavigation: second, withError: URLError(.cancelled))
        #expect(page(wc) != nil)
        wc.webView(loads.webView, didFailProvisionalNavigation: second, withError: URLError(.timedOut))
        guard case .status(let s) = wc.model.phase else { Issue.record("\(wc.model.phase)"); return }
        #expect(s.route == "/b")
    }

    /// WebKit reports the start of a load the window has since replaced
    /// after the newer one began: the newer one still opens the dashboard.
    @Test(arguments: [false, true]) func lateStartOfAReplacedLoadStaysReplaced(named: Bool) async {
        let pending = PendingSignIns()
        let loads = Loads()
        let wc = controller(pending, loads)
        guard let first = await signIn(wc, pending, loads, route: "/a"),
              let second = await signIn(wc, pending, loads, route: "/b") else { Issue.record("no navigation"); return }
        wc.webView(loads.webView, didStartProvisionalNavigation: second)
        wc.webView(loads.webView, didStartProvisionalNavigation: first)
        wc.webView(loads.webView, decidePolicyFor: dashboardAnswer(named ? second : nil), decisionHandler: { _ in })
        guard case .shown? = page(wc) else { Issue.record("\(wc.model.phase)"); return }
    }

    /// A navigation the page began (the dashboard reloading itself) is the
    /// one its callbacks are about: the sign-in page it gets signs in again.
    @Test func navigationThePageBeganCounts() async {
        let pending = PendingSignIns()
        let loads = Loads()
        let wc = controller(pending, loads)
        guard let load = await signIn(wc, pending, loads, route: nil), let reload = loads.pageNavigation() else {
            Issue.record("no navigation"); return
        }
        wc.webView(loads.webView, didStartProvisionalNavigation: load)
        wc.webView(loads.webView, decidePolicyFor: dashboardAnswer(load), decisionHandler: { _ in })
        guard case .shown? = page(wc) else { Issue.record("\(wc.model.phase)"); return }
        wc.webView(loads.webView, didStartProvisionalNavigation: reload)
        wc.webView(loads.webView, decidePolicyFor: signInPage(reload), decisionHandler: { _ in })
        await pending.wait(for: 1)
        #expect(pending.asked == ["/", "/"])
    }

    /// The daemon's sign-in page answering a navigation the page began, after
    /// the window loaded a newer sign-in link: the newer session stays and no
    /// other sign-in is asked for, whether WebKit names the navigation or the
    /// window goes by the one last started. The newer load's own answer opens
    /// the dashboard.
    @Test func signInPageOfAReplacedNavigationIsDropped() async {
        let pending = PendingSignIns()
        let loads = Loads()
        let wc = controller(pending, loads)
        guard await signIn(wc, pending, loads, route: "/a") != nil, let old = loads.pageNavigation() else {
            Issue.record("no navigation"); return
        }
        wc.webView(loads.webView, didStartProvisionalNavigation: old)
        guard let newer = await signIn(wc, pending, loads, route: "/b") else { Issue.record("no navigation"); return }
        // Before the newer load starts, a response without its navigation
        // belongs to the one last started.
        wc.webView(loads.webView, decidePolicyFor: signInPage(nil), decisionHandler: { _ in })
        wc.webView(loads.webView, didStartProvisionalNavigation: newer)
        wc.webView(loads.webView, decidePolicyFor: signInPage(old), decisionHandler: { _ in })
        await settle()
        #expect(pending.asked == ["/#/a", "/#/b"])
        #expect(page(wc).map { if case .opening("/b") = $0 { true } else { false } } == true)
        wc.webView(loads.webView, decidePolicyFor: dashboardAnswer(nil), decisionHandler: { _ in })
        guard case .shown? = page(wc) else { Issue.record("\(wc.model.phase)"); return }
    }

    /// A status page's button acts only from the page shown while it is the
    /// active one, and Try Again on the sign-in failed page signs in.
    @Test func pageActionsComeFromThePageShown() async {
        let pending = PendingSignIns()
        let loads = Loads()
        let wc = controller(pending, loads)
        var actions: [String] = []
        wc.onAction = { actions.append($0) }
        wc.show(route: nil, status: .stopped, api: nil)
        guard let stopped = loads.started.last?.navigation else { Issue.record("no navigation"); return }
        wc.webView(loads.webView, didStartProvisionalNavigation: stopped)
        // Not shown yet.
        wc.webView(loads.webView, decidePolicyFor: FakeAction("app-action:start"), decisionHandler: { _ in })
        wc.webView(loads.webView, didCommit: stopped)
        wc.webView(loads.webView, decidePolicyFor: FakeAction("app-action:start"), decisionHandler: { _ in })
        #expect(actions == ["start"])
        // A newer page loads; the stopped page is still shown.
        wc.daemonChanged(.configError("bad"), api: nil)
        guard let broken = loads.started.last?.navigation, broken !== stopped else { Issue.record("no navigation"); return }
        wc.webView(loads.webView, decidePolicyFor: FakeAction("app-action:start"), decisionHandler: { _ in })
        #expect(actions == ["start"])
        wc.webView(loads.webView, didCommit: broken)
        wc.webView(loads.webView, decidePolicyFor: FakeAction("app-action:edit-config"), decisionHandler: { _ in })
        #expect(actions == ["start", "edit-config"])

        // Two sign-in pages in a row show the sign-in failed page.
        guard let load = await signIn(wc, pending, loads, route: nil) else { Issue.record("no navigation"); return }
        wc.webView(loads.webView, didStartProvisionalNavigation: load)
        wc.webView(loads.webView, decidePolicyFor: signInPage(load), decisionHandler: { _ in })
        await pending.wait(for: 1)
        pending.waiting.removeFirst().resume(returning: link)
        await settle()
        guard let again = loads.started.last?.navigation else { Issue.record("no navigation"); return }
        wc.webView(loads.webView, didStartProvisionalNavigation: again)
        wc.webView(loads.webView, decidePolicyFor: signInPage(again), decisionHandler: { _ in })
        guard case .signInBackoff = wc.model.phase, let failedPage = loads.started.last?.navigation else {
            Issue.record("\(wc.model.phase)"); return
        }
        wc.webView(loads.webView, didCommit: failedPage)
        let asked = pending.asked.count
        wc.webView(loads.webView, decidePolicyFor: FakeAction("app-action:" + DashboardModel.signInAction), decisionHandler: { _ in })
        await pending.wait(for: 1)
        #expect(pending.asked.count == asked + 1)
        #expect(actions == ["start", "edit-config"])
    }

    /// A loopback listener that takes connections and never answers.
    final class SilentListener {
        let fd: Int32
        let port: Int

        init?() {
            let fd = socket(AF_INET, SOCK_STREAM, 0)
            self.fd = fd
            var addr = sockaddr_in()
            addr.sin_family = sa_family_t(AF_INET)
            addr.sin_addr.s_addr = inet_addr("127.0.0.1")
            var len = socklen_t(MemoryLayout<sockaddr_in>.size)
            let bound = withUnsafeMutablePointer(to: &addr) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    bind(fd, $0, len) == 0 && listen(fd, 8) == 0 && getsockname(fd, $0, &len) == 0
                }
            }
            port = Int(UInt16(bigEndian: addr.sin_port))
            guard fd >= 0, bound else {
                Darwin.close(fd)
                return nil
            }
        }

        deinit { Darwin.close(fd) }
    }

    /// A loopback server that answers every request with an empty page.
    final class PageServer {
        let listener: SilentListener

        init?() {
            guard let listener = SilentListener() else { return nil }
            self.listener = listener
            let fd = listener.fd
            Thread.detachNewThread {
                while true {
                    let conn = accept(fd, nil, nil)
                    if conn < 0 { return }
                    var buffer = [UInt8](repeating: 0, count: 4096)
                    _ = read(conn, &buffer, buffer.count)
                    let reply = "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: 13\r\nConnection: close\r\n\r\n<html></html>"
                    _ = reply.withCString { write(conn, $0, strlen($0)) }
                    Darwin.close(conn)
                }
            }
        }
    }

    /// Waits up to 5 seconds for a condition.
    private func until(_ condition: () -> Bool) async {
        let deadline = Date().addingTimeInterval(5)
        while !condition(), Date() < deadline { try? await Task.sleep(for: .milliseconds(20)) }
    }

    /// WebKit's own callbacks for a real load reach the model under the
    /// window's navigation: the dashboard host's answer shows the page and
    /// its commit makes it the document shown (observed on macOS 27, where
    /// the response names its navigation). The window closed on a server's
    /// page opens again at another daemon on that page.
    @Test func realLoadKeepsItsRouteAcrossDaemons() async {
        guard let server = PageServer() else { Issue.record("no server"); return }
        let base = URL(string: "http://127.0.0.1:\(server.listener.port)")!
        let local = APIClient(base: base, token: nil)
        let pending = PendingSignIns()
        let wc = controller(pending)
        guard let webView = wc.window?.contentView as? WKWebView else { Issue.record("no web view"); return }
        wc.show(route: nil, status: .connected, api: local)
        await pending.wait(for: 1)
        pending.waiting.removeFirst().resume(returning: APIClient.SignInLink(url: base.appendingPathComponent("auth"), dashboardHost: "127.0.0.1"))
        await until { if case .shown? = page(wc) { wc.model.shownNavigation == wc.model.activeNavigation } else { false } }
        guard case .shown? = page(wc) else { Issue.record("\(wc.model.phase)"); return }
        #expect(wc.model.activeNavigation != nil)
        #expect(wc.model.shownNavigation == wc.model.activeNavigation)

        wc.show(route: "/web", status: .connected, api: local)
        await until { webView.url?.fragment == "/web" }
        #expect(webView.url?.fragment == "/web")
        wc.windowWillClose(Notification(name: NSWindow.willCloseNotification))
        wc.show(route: nil, status: .connected, api: api)
        await pending.wait(for: 1)
        #expect(pending.asked.last == "/#/web")
    }

    /// A status page the window loads commits under the window's navigation,
    /// so its buttons act (observed on macOS 27: WebKit starts and commits
    /// it with the object `loadHTMLString` returned, after it returned).
    @Test func realStatusPageIsTheDocumentShown() async {
        let wc = controller(PendingSignIns())
        var actions: [String] = []
        wc.onAction = { actions.append($0) }
        guard let webView = wc.window?.contentView as? WKWebView else { Issue.record("no web view"); return }
        wc.show(route: nil, status: .stopped, api: nil)
        await until { wc.model.shownNavigation != nil && wc.model.shownNavigation == wc.model.activeNavigation }
        #expect(wc.model.shownNavigation == wc.model.activeNavigation)
        wc.webView(webView, decidePolicyFor: FakeAction("app-action:start"), decisionHandler: { _ in })
        #expect(actions == ["start"])
    }

    /// Closing the window stops a sign-in link that still loads.
    @Test func closingStopsALoadItDoesNotKeep() async {
        guard let listener = SilentListener() else { Issue.record("no listener"); return }
        let pending = PendingSignIns()
        let wc = controller(pending)
        wc.show(route: nil, status: .connected, api: api)
        await pending.wait(for: 1)
        let slow = APIClient.SignInLink(url: URL(string: "http://127.0.0.1:\(listener.port)/auth")!, dashboardHost: "x.localhost")
        pending.waiting.removeFirst().resume(returning: slow)
        await settle()
        guard let webView = wc.window?.contentView as? WKWebView else { Issue.record("no web view"); return }
        #expect(webView.isLoading)
        wc.windowWillClose(Notification(name: NSWindow.willCloseNotification))
        let deadline = Date().addingTimeInterval(2)
        while webView.isLoading, Date() < deadline { try? await Task.sleep(for: .milliseconds(20)) }
        #expect(!webView.isLoading)
    }
}
