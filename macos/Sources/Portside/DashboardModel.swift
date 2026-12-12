import Foundation

/// The dashboard window's lifecycle as a value: what the window shows, the
/// sign-in request or timer it waits for, and the route asked for. `reduce`
/// is the only code that changes it; `DashboardWindowController` runs the
/// effects it returns and feeds WebKit's callbacks back as events. Sign-in
/// answers and timers carry the id they were started with and change nothing
/// once the phase no longer waits for that id, so a late answer neither
/// covers a newer page nor opens a closed window. Every WebKit callback
/// arrives as one `web` event tagged with the navigation it belongs to, and
/// `reduce` drops each whose navigation is not the active one before looking
/// at it. A dashboard the window shows is kept while it is closed, and after
/// a daemon restart a sign-in only checks its host: the page reloads only
/// when the host changed. A sign-in that replaces the dashboard shown opens
/// the route it showed, unless a newer one was asked for.
struct DashboardModel {
    /// A dashboard route: the URL hash without its `#` (`/<server>`,
    /// `/<server>/terminal` or `settings/agents`).
    typealias Route = String

    /// The dashboard as one sign-in link opened it.
    struct Session {
        let api: APIClient
        /// The dashboard's own host (<label>.localhost), named with its
        /// sign-in link; its session cookie is valid there only.
        let dashboardHost: String
        /// The sign-in link, on 127.0.0.1; the daemon forwards it to the
        /// dashboard host.
        let link: URL
    }

    /// Sign-ins in a row that ended on the daemon's sign-in page again, or
    /// host checks that failed, and when the last of them began.
    struct Failures {
        var count = 0
        var last = Date.distantPast

        /// The wait before the next sign-in: none after a first failure,
        /// then from 20 seconds doubling up to 5 minutes.
        var wait: TimeInterval { count == 0 ? 0 : min(20 * pow(2, Double(count - 1)), 300) }

        /// What is left of the wait at now.
        func left(at now: Date) -> TimeInterval { wait - now.timeIntervalSince(last) }

        /// One more, beginning at now.
        func adding(at now: Date) -> Failures { Failures(count: count + 1, last: now) }
    }

    /// The status page, with the route to open once the daemon answers.
    struct StatusPage {
        let status: Store.DaemonStatus
        let route: Route?
        /// The timer after a failed load that asks the app to try again.
        var retry: Int?
    }

    /// A sign-in request under way, while the page from before stays.
    struct Attempt {
        let request: Int
        let api: APIClient
        let route: Route?
        let failures: Failures
    }

    struct Loaded {
        let session: Session
        var failures: Failures
        var page: Page
    }

    enum Page {
        /// The sign-in link loads; it opens this route, kept until the
        /// dashboard host answers so that signing in again goes there too.
        case opening(Route?)
        case shown
        /// Shown, and signing in again after the daemon restarted to check
        /// the dashboard host: a changed one loads this route (the one shown
        /// then, or one asked for since, which a new check goes to).
        case checking(request: Int, route: Route?)
        /// The daemon restarted while the window was hidden or closed: it
        /// checks the host when it shows again, on this route.
        case stale(Route?)

        /// The route a sign-in still to come opens.
        var unshownRoute: Route? {
            switch self {
            case .opening(let r), .stale(let r), .checking(_, let r): return r
            case .shown: return nil
            }
        }
    }

    /// The page saying sign-ins keep failing, until the timer signs in again.
    struct Backoff {
        let api: APIClient
        let route: Route?
        let failures: Failures
        let timer: Int
    }

    enum Phase {
        /// The window is closed; it keeps the dashboard it showed, if any
        /// (page `shown` or `stale`), for when it opens again.
        case closed(Loaded?)
        case status(StatusPage)
        case signingIn(Attempt)
        case loaded(Loaded)
        case signInBackoff(Backoff)
    }

    /// A main-frame navigation of the web view: one the window started for
    /// a `navigate` effect, with that effect's id, or one the page began (a
    /// link or a reload), numbered by the controller.
    enum NavigationID: Hashable {
        case window(Int)
        case page(Int)
    }

    /// What a WebKit callback says about its navigation.
    enum WebEvent {
        /// WebKit started it: a navigation the page began replaces the active one.
        case started
        /// Its document is the one the web view shows.
        case committed
        /// A link with the `app-action:` scheme in its document.
        case action(String)
        /// The daemon answered with its page on how to open the dashboard.
        case signInPageReceived(shownRoute: Route?)
        /// The dashboard host answered below 400.
        case dashboardAnswered
        /// It failed; the route the dashboard shows, if it does.
        case failed(shownRoute: Route?)
    }

    enum Event {
        /// The app presented the window, at a route or where it was;
        /// `shownRoute` is the route of the page the web view holds.
        case opened(route: Route?, shownRoute: Route?, status: Store.DaemonStatus, api: APIClient?)
        case closed
        /// The daemon's status changed while the window is visible, or the
        /// app answers a `refresh`.
        case daemonChanged(Store.DaemonStatus, api: APIClient?, shownRoute: Route?)
        case daemonRestarted(api: APIClient, shownRoute: Route?, visible: Bool)
        /// The answer to a sign-in request; nil when it failed.
        case signInAnswered(request: Int, link: APIClient.SignInLink?)
        /// A WebKit callback about a navigation. Every one arrives this way.
        case web(NavigationID, WebEvent)
        case timerFired(Int)
    }

    /// What a navigation the window starts loads.
    enum Content: Equatable {
        case dashboard(URL)
        case status(Store.DaemonStatus)
        case signInFailed(retryIn: TimeInterval)
    }

    enum Effect {
        case requestSignIn(request: Int, api: APIClient, next: String)
        /// Starts navigation `.window(id)`, the active one from now on.
        case navigate(id: Int, Content)
        case setHash(Route)
        case startTimer(Int, after: TimeInterval)
        /// Asks the app to follow the daemon again (`daemonChanged`).
        case refresh
        /// A button of the status page: "start", "stop-servers" or "edit-config".
        case perform(String)
    }

    /// The window's own action: sign in again now.
    static let signInAction = "sign-in"

    private(set) var phase = Phase.closed(nil)
    /// The navigation whose callbacks count: the latest the window started
    /// or the page began; nil once the window closed without keeping one.
    private(set) var activeNavigation: NavigationID?
    /// A response without a navigation belongs to the last start we accepted.
    private(set) var lastStarted: NavigationID?
    /// The navigation whose document the web view shows, where `app-action:`
    /// links come from.
    private(set) var shownNavigation: NavigationID?
    private var lastID = 0

    /// The sign-in request the phase waits for.
    var pendingRequest: Int? {
        switch phase {
        case .signingIn(let a): return a.request
        case .loaded(let l):
            if case .checking(let id, _) = l.page { return id }
            return nil
        default: return nil
        }
    }

    /// The timer the phase waits for.
    var pendingTimer: Int? {
        switch phase {
        case .status(let s): return s.retry
        case .signInBackoff(let b): return b.timer
        default: return nil
        }
    }

    /// The dashboard the window shows, also while closed; nil while it
    /// shows one of its own pages.
    var session: Session? {
        switch phase {
        case .loaded(let l), .closed(let l?): return l.session
        default: return nil
        }
    }

    /// The route asked for that no load has opened yet.
    var pendingRoute: Route? {
        switch phase {
        case .closed: return nil
        case .status(let s): return s.route
        case .signingIn(let a): return a.route
        case .loaded(let l): return l.page.unshownRoute
        case .signInBackoff(let b): return b.route
        }
    }

    mutating func reduce(_ event: Event, now: Date) -> [Effect] {
        switch event {
        case let .opened(route, shown, status, api):
            if case .closed(let kept?) = phase { phase = .loaded(kept) }
            return follow(status, api: api, route: route, shown: shown, opened: true, now: now)

        case .closed:
            // A dashboard shown stays loaded; a load under way does not.
            if case .closed = phase { return [] }
            guard case .loaded(var l) = phase else { return closeDropping() }
            switch l.page {
            case .shown, .stale: break
            case .checking(_, let r): l.page = .stale(r)
            case .opening: return closeDropping()
            }
            phase = .closed(l)
            return []

        case let .daemonChanged(status, api, shown):
            if case .closed = phase { return [] }
            return follow(status, api: api, route: nil, shown: shown, opened: false, now: now)

        case let .daemonRestarted(api, shown, visible):
            switch phase {
            case .closed(var l?) where l.session.api.base == api.base:
                if case .shown = l.page { l.page = .stale(shown) }
                phase = .closed(l)
                return []
            case .loaded(var l) where l.session.api.base == api.base:
                switch l.page {
                case .opening(let r):
                    return signIn(api, route: r)
                case .stale(let r) where visible, .checking(_, let r) where visible:
                    return check(l, api: api, route: r ?? shown)
                case .shown where visible:
                    return check(l, api: api, route: shown)
                case .shown, .checking, .stale:
                    l.page = .stale(l.page.unshownRoute ?? shown)
                    phase = .loaded(l)
                    return []
                }
            case .signInBackoff(let b) where b.api.base == api.base && visible:
                return signInNow(b.api, route: b.route, failures: b.failures, now: now)
            default:
                return []
            }

        case let .signInAnswered(id, link):
            switch phase {
            case .signingIn(let a) where a.request == id:
                guard let link else {
                    // A sign-in after the sign-in page waits as that page
                    // does; a first one waits for the daemon.
                    if a.failures.count > 0 { return signInAgain(a.api, route: a.route, failures: a.failures, now: now) }
                    return retryLater(route: a.route)
                }
                return open(link, api: a.api, route: a.route, failures: a.failures)
            case .loaded(var l):
                guard case .checking(let request, let route) = l.page, request == id else { return [] }
                guard let link else {
                    // The check failed: it is tried again, at once after a
                    // first failure, then after the sign-in failed page's wait.
                    let left = l.failures.left(at: now)
                    guard left <= 0 else { return backOff(l.session.api, route: route, failures: l.failures, left: left) }
                    l.failures = l.failures.adding(at: now)
                    return check(l, api: l.session.api, route: route)
                }
                // An upgrade in place keeps the host, and with it the page.
                guard link.dashboardHost != l.session.dashboardHost else {
                    l.page = .shown
                    l.failures = Failures()
                    phase = .loaded(l)
                    return []
                }
                return open(link, api: l.session.api, route: route, failures: l.failures)
            default:
                return []
            }

        case let .web(id, event):
            // The one check every WebKit callback passes.
            if case .page = id, case .started = event {
                activeNavigation = id
            }
            guard id == activeNavigation else { return [] }
            return reduce(event, of: id, now: now)

        case .timerFired(let id):
            switch phase {
            case .signInBackoff(let b) where b.timer == id:
                return signInNow(b.api, route: b.route, failures: b.failures, now: now)
            case .status(var s) where s.retry == id:
                s.retry = nil
                phase = .status(s)
                return [.refresh]
            default:
                return []
            }
        }
    }

    /// A callback about the active navigation.
    private mutating func reduce(_ event: WebEvent, of id: NavigationID, now: Date) -> [Effect] {
        switch event {
        case .started:
            lastStarted = id
            return []

        case .committed:
            shownNavigation = id
            return []

        case .action(let name):
            // Only from the active navigation's own document.
            guard shownNavigation == id else { return [] }
            if name == Self.signInAction {
                guard case .signInBackoff(let b) = phase else { return [] }
                return signInNow(b.api, route: b.route, failures: b.failures, now: now)
            }
            guard case .status = phase else { return [] }
            return [.perform(name)]

        case .signInPageReceived(let shown):
            guard case .loaded(let l) = phase else { return [] }
            return signInAgain(l.session.api, route: l.page.unshownRoute ?? shown, failures: l.failures, now: now)

        case .dashboardAnswered:
            guard case .loaded(var l) = phase else { return [] }
            l.failures = Failures()
            if case .opening = l.page { l.page = .shown }
            phase = .loaded(l)
            return []

        case .failed(let shown):
            guard case .loaded(let l) = phase else { return [] }
            return retryLater(route: l.page.unshownRoute ?? shown)
        }
    }

    /// Closes the window without keeping what it loads: callbacks of that
    /// load change nothing.
    private mutating func closeDropping() -> [Effect] {
        phase = .closed(nil)
        activeNavigation = nil
        return []
    }

    /// Follows the daemon: loads the dashboard once it answers (a loaded
    /// dashboard on the same daemon only changes its hash for a new route),
    /// and shows what keeps it from loading. While the daemon is only away
    /// for a moment a loaded dashboard stays and reconnects on its own. A
    /// sign-in or status page that replaces a loaded dashboard opens the
    /// route it shows, unless a newer one was asked for.
    private mutating func follow(_ status: Store.DaemonStatus, api: APIClient?, route: Route?, shown: Route?, opened: Bool, now: Date) -> [Effect] {
        let shownByDashboard: Route? = if case .loaded = phase { shown } else { nil }
        let wanted = route ?? pendingRoute ?? shownByDashboard
        guard let api else {
            if case .loaded(let l) = phase, !status.needsUser {
                switch l.page {
                case .shown, .checking, .stale: return setHash(route, in: l)
                case .opening: break
                }
            }
            phase = .status(StatusPage(status: status, route: wanted))
            return [navigate(.status(status))]
        }
        switch phase {
        case .closed, .status:
            return signIn(api, route: wanted)
        case .signingIn(let a):
            if a.api.base == api.base, route == nil || route == a.route { return [] }
            return signIn(api, route: wanted)
        case .loaded(let l):
            guard l.session.api.base == api.base else { return signIn(api, route: wanted) }
            switch l.page {
            case .stale(let r): return (route.map { [.setHash($0)] } ?? []) + check(l, api: api, route: route ?? r)
            case .opening: return route == nil ? [] : signIn(api, route: route)
            case .shown, .checking: return setHash(route, in: l)
            }
        case .signInBackoff(let b):
            guard b.api.base == api.base else { return signIn(api, route: wanted) }
            // The timer signs in again; opening the window does it at once.
            return opened ? signInNow(api, route: wanted, failures: b.failures, now: now) : []
        }
    }

    /// Opens a route in the dashboard shown; a sign-in still to come goes
    /// there too, so a host check under way for another route starts again.
    private mutating func setHash(_ route: Route?, in loaded: Loaded) -> [Effect] {
        guard let route else { return [] }
        var l = loaded
        switch l.page {
        case .checking(_, let r) where r != route:
            return [.setHash(route)] + check(l, api: l.session.api, route: route)
        case .stale: l.page = .stale(route)
        case .shown, .opening, .checking: break
        }
        phase = .loaded(l)
        return [.setHash(route)]
    }

    /// Signs in again to check the host of the dashboard shown; a changed
    /// host loads route.
    private mutating func check(_ loaded: Loaded, api: APIClient, route: Route?) -> [Effect] {
        var l = loaded
        let id = nextID()
        l.page = .checking(request: id, route: route)
        phase = .loaded(l)
        return [.requestSignIn(request: id, api: api, next: Self.next(route))]
    }

    private mutating func nextID() -> Int {
        lastID += 1
        return lastID
    }

    private static func next(_ route: Route?) -> String { route.map { "/#" + $0 } ?? "/" }

    private mutating func signIn(_ api: APIClient, route: Route?, failures: Failures = Failures()) -> [Effect] {
        let id = nextID()
        phase = .signingIn(Attempt(request: id, api: api, route: route, failures: failures))
        return [.requestSignIn(request: id, api: api, next: Self.next(route))]
    }

    private mutating func signInNow(_ api: APIClient, route: Route?, failures: Failures, now: Date) -> [Effect] {
        signIn(api, route: route, failures: failures.adding(at: now))
    }

    /// After the daemon's sign-in page, as for a dashboard host from before a
    /// cold start: signs in again, or when sign-ins keep ending there, says so
    /// and waits (see `Failures.wait`).
    private mutating func signInAgain(_ api: APIClient, route: Route?, failures: Failures, now: Date) -> [Effect] {
        let left = failures.left(at: now)
        guard left > 0 else { return signInNow(api, route: route, failures: failures, now: now) }
        return backOff(api, route: route, failures: failures, left: left)
    }

    /// Shows the sign-in failed page, whose timer signs in again after left.
    private mutating func backOff(_ api: APIClient, route: Route?, failures: Failures, left: TimeInterval) -> [Effect] {
        let id = nextID()
        phase = .signInBackoff(Backoff(api: api, route: route, failures: failures, timer: id))
        return [navigate(.signInFailed(retryIn: left)), .startTimer(id, after: left)]
    }

    private mutating func open(_ link: APIClient.SignInLink, api: APIClient, route: Route?, failures: Failures) -> [Effect] {
        let session = Session(api: api, dashboardHost: link.dashboardHost, link: link.url)
        phase = .loaded(Loaded(session: session, failures: failures, page: .opening(route)))
        return [navigate(.dashboard(link.url))]
    }

    /// Waits for the daemon, then asks the app to load the dashboard again.
    private mutating func retryLater(route: Route?) -> [Effect] {
        let id = nextID()
        phase = .status(StatusPage(status: .connecting, route: route, retry: id))
        return [navigate(.status(.connecting)), .startTimer(id, after: 2)]
    }

    /// Starts a navigation of the window's own, the active one from now on.
    private mutating func navigate(_ content: Content) -> Effect {
        let id = nextID()
        activeNavigation = .window(id)
        return .navigate(id: id, content)
    }
}
