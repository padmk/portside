import Foundation
import Testing
@testable import Portside

/// Random sequences of window, daemon, WebKit and timer events, with stale
/// request, timer and navigation ids kept from earlier steps, checked after
/// every step against what the dashboard window promises.
struct DashboardModelTests {
    typealias Model = DashboardModel

    /// SplitMix64: the same seed gives the same run.
    struct SeededRandom: RandomNumberGenerator {
        var state: UInt64
        mutating func next() -> UInt64 {
            state &+= 0x9E37_79B9_7F4A_7C15
            var z = state
            z = (z ^ (z >> 30)) &* 0xBF58_476D_1CE4_E5B9
            z = (z ^ (z >> 27)) &* 0x94D0_49BB_1331_11EB
            return z ^ (z >> 31)
        }
    }

    static let apis = [7878, 7979].map { APIClient(base: URL(string: "http://127.0.0.1:\($0)")!, token: "t") }
    static let hosts = ["d-1.localhost", "d-2.localhost"]
    static let routes: [String?] = [nil, "/web", "/web/terminal", "settings/agents"]
    static let statuses: [Store.DaemonStatus] = [.connected, .connecting, .stopped, .configError("bad"), .unreachable("refused")]
    static let actions = [Model.signInAction, "start", "edit-config"]
    static let now = Date(timeIntervalSince1970: 1_000_000)

    /// The link answering a request names the request, so a load shows which answer it came from.
    static func link(for request: Int, host: String) -> APIClient.SignInLink {
        APIClient.SignInLink(url: URL(string: "http://127.0.0.1:1/auth?request=\(request)")!, dashboardHost: host)
    }

    static func next(_ route: String?) -> String { route.map { "/#" + $0 } ?? "/" }

    /// The window closed on a server's page, the daemon came back on another
    /// port, and the window opens again without a route: it signs in there
    /// on that page.
    @Test func routeSurvivesAnotherDaemon() {
        var m = Model()
        _ = m.reduce(.opened(route: "/web", shownRoute: nil, status: .connected, api: Self.apis[0]), now: Self.now)
        guard let first = m.pendingRequest else { Issue.record("no sign-in"); return }
        let effects = m.reduce(.signInAnswered(request: first, link: Self.link(for: first, host: Self.hosts[0])), now: Self.now)
        guard case .navigate(let load, .dashboard)? = effects.first else { Issue.record("\(effects)"); return }
        _ = m.reduce(.web(.window(load), .started), now: Self.now)
        _ = m.reduce(.web(.window(load), .dashboardAnswered), now: Self.now)
        _ = m.reduce(.closed, now: Self.now)
        _ = m.reduce(.daemonRestarted(api: Self.apis[1], shownRoute: "/web", visible: false), now: Self.now)
        let reopened = m.reduce(.opened(route: nil, shownRoute: "/web", status: .connected, api: Self.apis[1]), now: Self.now)
        guard case .requestSignIn(_, let api, let next)? = reopened.first else { Issue.record("\(reopened)"); return }
        #expect(api.base == Self.apis[1].base)
        #expect(next == "/#/web")
        // A route asked for wins over the one shown.
        let asked = m.reduce(.opened(route: "settings/agents", shownRoute: "/web", status: .connected, api: Self.apis[1]), now: Self.now)
        guard case .requestSignIn(_, _, let newer)? = asked.first else { Issue.record("\(asked)"); return }
        #expect(newer == "/#settings/agents")
    }

    /// The daemon's sign-in page answering a navigation the page began,
    /// after the window loaded a newer sign-in link, changes nothing.
    @Test func signInPageOfAnOlderNavigationIsDropped() {
        var m = Model()
        _ = m.reduce(.opened(route: "/a", shownRoute: nil, status: .connected, api: Self.apis[0]), now: Self.now)
        guard let first = m.pendingRequest else { Issue.record("no sign-in"); return }
        _ = m.reduce(.signInAnswered(request: first, link: Self.link(for: first, host: Self.hosts[0])), now: Self.now)
        _ = m.reduce(.web(.page(1), .started), now: Self.now)
        _ = m.reduce(.opened(route: "/b", shownRoute: nil, status: .connected, api: Self.apis[0]), now: Self.now)
        guard let second = m.pendingRequest else { Issue.record("no sign-in"); return }
        _ = m.reduce(.signInAnswered(request: second, link: Self.link(for: second, host: Self.hosts[0])), now: Self.now)
        let before = "\(m)"
        let effects = m.reduce(.web(.page(1), .signInPageReceived(shownRoute: nil)), now: Self.now)
        #expect(effects.isEmpty)
        #expect("\(m)" == before)
    }

    /// A route asked for while the daemon of a hidden dashboard restarted
    /// and is away is where the host check goes once it is back.
    @Test func routeAskedDuringRestartIsChecked() {
        var m = Model()
        _ = m.reduce(.opened(route: nil, shownRoute: nil, status: .connected, api: Self.apis[0]), now: Self.now)
        guard let first = m.pendingRequest else { Issue.record("no sign-in"); return }
        let effects = m.reduce(.signInAnswered(request: first, link: Self.link(for: first, host: Self.hosts[0])), now: Self.now)
        guard case .navigate(let load, .dashboard)? = effects.first else { Issue.record("\(effects)"); return }
        _ = m.reduce(.web(.window(load), .dashboardAnswered), now: Self.now)
        _ = m.reduce(.daemonRestarted(api: Self.apis[0], shownRoute: "/a", visible: false), now: Self.now)
        let asked = m.reduce(.opened(route: "/web", shownRoute: "/a", status: .connecting, api: nil), now: Self.now)
        guard case .setHash("/web")? = asked.first else { Issue.record("\(asked)"); return }
        let back = m.reduce(.daemonChanged(.connected, api: Self.apis[0], shownRoute: "/web"), now: Self.now)
        guard case .requestSignIn(_, _, let next)? = back.first else { Issue.record("\(back)"); return }
        #expect(next == "/#/web")
    }

    /// Sign-ins that keep ending on the sign-in page wait from 20 seconds,
    /// doubling up to 5 minutes.
    @Test func failuresWaitLonger() {
        let waits = (0...7).map { Model.Failures(count: $0).wait }
        #expect(waits == [0, 20, 40, 80, 160, 300, 300, 300])
    }

    @Test func randomEventsKeepTheGuarantees() {
        for seed in UInt64(1)...300 {
            if let failure = run(seed: seed, steps: 100) {
                Issue.record(Comment(rawValue: failure))
                return
            }
        }
    }

    /// One run; returns the seed, the trace and what broke, or nil.
    func run(seed: UInt64, steps: Int) -> String? {
        var rng = SeededRandom(state: seed)
        var model = Model()
        var now = Self.now
        var trace: [String] = []
        var requests: [Int: String] = [:] // id: next
        var timers: [Int] = []
        /// Every navigation an effect started or the page began.
        var navigations: [Model.NavigationID] = []
        var pages = 0
        /// The navigation the callbacks are about, as the effects and events say.
        var active: Model.NavigationID?
        /// The navigation whose document the web view shows.
        var shown: Model.NavigationID?
        /// The route asked for that the dashboard has not shown yet.
        var expected: String?
        /// Whether the window is closed, as the events say.
        var windowClosed = true
        /// Ids issued before the last status page that needs the user.
        var staleUpTo = 0
        /// The daemon and host of the dashboard the web view holds, from
        /// when it was shown until a load or another page replaces it.
        var committed: (base: URL, host: String)?
        /// The daemon restarted since the dashboard the web view holds was
        /// shown or its host last checked.
        var restartUnchecked = false
        /// The sign-in request and the timer the controller still runs: it
        /// cancels each once the model no longer waits for it.
        var liveRequest: Int?
        var liveTimer: Int?
        /// The route the last hash change went to, since the last load.
        var hash: String?

        func pick<T>(_ xs: [T]) -> T { xs[Int.random(in: 0..<xs.count, using: &rng)] }
        func chance(_ n: Int) -> Bool { Int.random(in: 0..<n, using: &rng) == 0 }
        /// Mostly the daemon the window already uses, so the dashboard loads.
        func api() -> APIClient { chance(5) ? pick(Self.apis) : Self.apis[0] }
        func status() -> (Store.DaemonStatus, APIClient?) {
            let s = !chance(4) ? .connected : pick(Self.statuses)
            return (s, s == .connected ? api() : nil)
        }
        /// Mostly the one waited for, else one kept from an earlier step.
        func requestID() -> Int {
            if let current = model.pendingRequest, !chance(4) { return current }
            return requests.isEmpty ? 0 : pick(requests.keys.sorted())
        }
        func timerID() -> Int {
            if let current = model.pendingTimer, !chance(4) { return current }
            return timers.isEmpty ? 0 : pick(timers)
        }
        /// Mostly the active navigation, else one kept from an earlier step.
        func navigationID() -> Model.NavigationID {
            if let current = model.activeNavigation, !chance(4) { return current }
            return navigations.isEmpty ? .window(0) : pick(navigations)
        }
        func webEvent() -> (Model.NavigationID, Model.WebEvent) {
            switch Int.random(in: 0..<10, using: &rng) {
            case 0:
                if chance(2) {
                    pages += 1
                    navigations.append(.page(pages))
                    return (.page(pages), .started)
                }
                return (navigationID(), .started)
            case 1, 2: return (navigationID(), .committed)
            case 3: return (chance(3) ? navigationID() : (model.shownNavigation ?? navigationID()), .action(pick(Self.actions)))
            case 4, 5: return (navigationID(), .signInPageReceived(shownRoute: pick(Self.routes)))
            case 6, 7, 8: return (navigationID(), .dashboardAnswered)
            default: return (navigationID(), .failed(shownRoute: pick(Self.routes)))
            }
        }
        /// Events by weight.
        let kinds = [(0, 2), (1, 1), (2, 2), (3, 3), (4, 8), (5, 16), (6, 4)]
            .flatMap { Array(repeating: $0.0, count: $0.1) }

        for step in 0..<steps {
            now += pick([0, 0, 1, 5, 15, 60, 400])
            let event: Model.Event
            let closed = if case .closed = model.phase { true } else { false }
            switch closed && chance(2) ? 0 : pick(kinds) {
            case 0:
                let (s, api) = status()
                event = .opened(route: pick(Self.routes), shownRoute: pick(Self.routes), status: s, api: api)
            case 1: event = .closed
            case 2:
                let (s, api) = status()
                event = .daemonChanged(s, api: api, shownRoute: pick(Self.routes))
            case 3: event = .daemonRestarted(api: api(), shownRoute: pick(Self.routes), visible: !chance(4))
            case 4:
                let id = requestID()
                event = .signInAnswered(request: id, link: chance(5) ? nil : Self.link(for: id, host: chance(3) ? Self.hosts[1] : Self.hosts[0]))
            case 5:
                let (id, e) = webEvent()
                event = .web(id, e)
            default: event = .timerFired(timerID())
            }

            let before = model
            let effects = model.reduce(event, now: now)
            trace.append("\(step): \(event)\n    -> \(effects)\n    phase \(model.phase), active \(String(describing: model.activeNavigation))")
            func fail(_ what: String) -> String {
                "seed \(seed): \(what)\n" + trace.joined(separator: "\n")
            }
            let unchanged = "\(before)" == "\(model)" && effects.isEmpty
            let requested = effects.compactMap { if case .requestSignIn(let id, _, let next) = $0 { (id, next) } else { nil } }
            let started = effects.compactMap { if case .navigate(let id, let content) = $0 { (id, content) } else { nil } }
            let timersStarted = effects.compactMap { if case .startTimer(let id, let after) = $0 { (id, after) } else { nil } }

            // A closed window does nothing until it is opened.
            if case .opened = event { windowClosed = false }
            if case .closed = event { windowClosed = true }
            if windowClosed, !effects.isEmpty { return fail("a closed window had effects") }

            // Only the answer or timer the phase waits for changes anything,
            // and after a status page that needs the user no earlier one does.
            if case .signInAnswered(let id, _) = event {
                if id != before.pendingRequest, !unchanged { return fail("answer \(id) was not the one waited for") }
                if id <= staleUpTo, !unchanged { return fail("answer \(id) from before the status page changed something") }
            }
            if case .timerFired(let id) = event {
                if id != before.pendingTimer, !unchanged { return fail("timer \(id) was not the one waited for") }
                if id <= staleUpTo, !unchanged { return fail("timer \(id) from before the status page changed something") }
                // The status page's timer asks the app to follow the daemon
                // again; the sign-in failed page's signs in.
                if id == before.pendingTimer {
                    switch before.phase {
                    case .status:
                        if effects.count != 1 || !effects.contains(where: { if case .refresh = $0 { true } else { false } }) {
                            return fail("the status page's timer did not ask to follow the daemon")
                        }
                    case .signInBackoff:
                        if requested.isEmpty { return fail("the sign-in failed page's timer did not sign in") }
                    default:
                        break
                    }
                }
            }

            // Only the navigation that is active changes anything; one the
            // page began becomes the active one.
            if case .web(let id, let e) = event {
                if case .page = id, case .started = e {
                    if !effects.isEmpty || "\(before.phase)" != "\(model.phase)" { return fail("a page's navigation start had effects") }
                    active = id
                } else if id != active, !unchanged {
                    return fail("a callback about navigation \(id), not the active \(String(describing: active)), changed something")
                }
                if id == active, case .committed = e { shown = id }
            }
            // A navigation the window starts is the active one from then on;
            // closing without keeping the dashboard drops it.
            if let (id, _) = started.last { active = .window(id) }
            for (id, _) in started { navigations.append(.window(id)) }
            let wasClosed = if case .closed = before.phase { true } else { false }
            if case .closed = event, !wasClosed, case .closed(nil) = model.phase { active = nil }
            if model.activeNavigation != active {
                return fail("the active navigation is \(String(describing: model.activeNavigation)), not \(String(describing: active))")
            }
            if model.shownNavigation != shown {
                return fail("the shown navigation is \(String(describing: model.shownNavigation)), not \(String(describing: shown))")
            }

            // A link of a page acts only from the document the web view
            // shows, while that is the active navigation's: Try Again on
            // the sign-in failed page signs in, a status page's button goes
            // to the app.
            if case .web(let id, .action(let name)) = event {
                let fromActive = id == shown && id == active
                if !fromActive, !unchanged { return fail("action \(name) of a page not shown or not active did something") }
                if fromActive {
                    switch (before.phase, name) {
                    case (.signInBackoff, Model.signInAction):
                        if requested.isEmpty { return fail("Try Again did not sign in") }
                    case (.status, _) where name != Model.signInAction:
                        guard effects.count == 1, case .perform(name)? = effects.first else { return fail("the status page's \(name) did not reach the app") }
                    default:
                        if !unchanged { return fail("action \(name) acted in \(before.phase)") }
                    }
                }
            }
            if effects.contains(where: { if case .perform = $0 { true } else { false } }) {
                guard case .web(_, .action) = event else { return fail("an app action without a link") }
            }

            // Every sign-in and timer started is the one the phase waits for,
            // and the phase never waits for one the controller cancelled.
            for (id, _) in requested where id != model.pendingRequest { return fail("sign-in \(id) is not the one waited for") }
            for (id, _) in timersStarted where id != model.pendingTimer { return fail("timer \(id) is not the one waited for") }
            if let (id, _) = requested.last { liveRequest = id }
            if let (id, _) = timersStarted.last { liveTimer = id }
            if liveRequest != model.pendingRequest { liveRequest = nil }
            if liveTimer != model.pendingTimer { liveTimer = nil }
            if let id = model.pendingRequest, id != liveRequest { return fail("the model waits for sign-in \(id), which was cancelled") }
            if let id = model.pendingTimer, id != liveTimer { return fail("the model waits for timer \(id), which was cancelled") }

            // A sign-in under way at the daemon that changed is not started again.
            if case .signingIn(let a) = before.phase {
                switch event {
                case .daemonChanged(.connected, let api?, _) where api.base == a.api.base,
                     .opened(nil, _, .connected, let api?) where api.base == a.api.base:
                    if !unchanged { return fail("the sign-in under way started again") }
                default:
                    break
                }
            }

            // A daemon restart: a load under way signs in again, the
            // sign-in failed page signs in at once, and the host of a
            // dashboard shown is checked once the window is visible.
            if case let .daemonRestarted(api, _, visible) = event {
                switch before.phase {
                case .loaded(let l) where l.session.api.base == api.base:
                    if case .opening(let r) = l.page {
                        guard requested.count == 1, requested[0].1 == Self.next(r), case .signingIn = model.phase else {
                            return fail("a restart during a load did not sign in again")
                        }
                    } else if visible {
                        guard requested.count == 1, case .loaded(let after) = model.phase, case .checking = after.page else {
                            return fail("a restart did not check the host of the dashboard shown")
                        }
                    }
                case .signInBackoff(let b) where b.api.base == api.base && visible:
                    if requested.count != 1 { return fail("a restart did not sign in again from the sign-in failed page") }
                default:
                    break
                }
                if let c = committed, c.base == api.base { restartUnchecked = true }
            }
            if case .loaded(let l) = model.phase, case .checking = l.page, !requested.isEmpty { restartUnchecked = false }
            if case .opened(_, _, .connected, let api?) = event, restartUnchecked, let c = committed, c.base == api.base {
                guard case .loaded(let l) = model.phase, case .checking = l.page, requested.count == 1 else {
                    return fail("opening the window after a restart did not check the host")
                }
            }

            // A failed load of the dashboard shown retries on the route it
            // showed, after showing that it waits for the daemon.
            if case .web(let id, .failed(let shownRoute)) = event, id == before.activeNavigation, case .loaded(let l) = before.phase {
                guard started.count == 1, case .status(.connecting) = started[0].1,
                      timersStarted.count == 1, timersStarted[0].1 == 2, case .status = model.phase else {
                    return fail("a failed load did not wait for the daemon")
                }
                if l.page.unshownRoute == nil, let shownRoute, model.pendingRoute != shownRoute {
                    return fail("the retry after a failed load lost the shown route \(shownRoute)")
                }
            }

            // The daemon's sign-in page signs in again at once after a first
            // failure, and later once the wait for that many has passed
            // (`failuresWaitLonger`); until then the sign-in failed page
            // counts it down.
            if case .web(let id, .signInPageReceived) = event, id == before.activeNavigation, case .loaded(let l) = before.phase {
                let wait = l.failures.count == 0 ? 0 : min(20 * pow(2, Double(l.failures.count - 1)), 300)
                let left = wait - now.timeIntervalSince(l.failures.last)
                if left > 0 {
                    guard requested.isEmpty, started.count == 1, case .signInFailed(left) = started[0].1 else {
                        return fail("the sign-in page did not wait \(left) more")
                    }
                } else if requested.count != 1 {
                    return fail("the sign-in page did not sign in again")
                }
            }

            // The dashboard host's answer: the page is shown, and sign-ins
            // that end on the sign-in page again count from zero.
            if case .web(let id, .dashboardAnswered) = event, id == before.activeNavigation, case .loaded = before.phase {
                guard case .loaded(let l) = model.phase, l.failures.count == 0 else { return fail("the dashboard's answer kept the failures") }
                if case .opening = l.page { return fail("the dashboard's answer left the page opening") }
            }

            // The sign-in failed page counts down what is left of the wait,
            // and its timer fires then.
            for (_, content) in started {
                if case .signInFailed(let left) = content {
                    guard left > 0, left <= 300, timersStarted.count == 1, timersStarted[0].1 == left,
                          case .signInBackoff = model.phase else {
                        return fail("the sign-in failed page waits \(left) with timers \(timersStarted)")
                    }
                }
            }

            // A daemon that is not there shows its status page in an open window.
            switch event {
            case .opened(_, _, let s, nil) where !windowClosed,
                 .daemonChanged(let s, nil, _) where !windowClosed:
                if case .status(let page) = model.phase, page.status == s {
                    guard started.count == 1, case .status(s) = started[0].1 else { return fail("the status page for \(s) did not load") }
                } else if s.needsUser {
                    return fail("the status \(s) did not show its page")
                }
            default:
                break
            }

            // The answer to a host check: the same host keeps the page, a
            // changed one loads the latest route asked for, and a failed
            // check is tried again.
            if case .loaded(let l) = before.phase, case .checking(let checking, let route) = l.page,
               case .signInAnswered(checking, let link) = event {
                if let link, link.dashboardHost == l.session.dashboardHost {
                    guard effects.isEmpty, case .loaded(let after) = model.phase, case .shown = after.page,
                          after.session.dashboardHost == l.session.dashboardHost, after.failures.count == 0 else {
                        return fail("an answer with the same host reloaded the dashboard")
                    }
                    // The hash already went to the route asked for.
                    if let expected, hash != expected { return fail("the dashboard kept shows \(hash ?? "/"), not \(expected)") }
                    expected = nil
                } else if link != nil {
                    if requests[checking] != Self.next(route) {
                        return fail("the check went to \(requests[checking] ?? "?"), not the latest route \(route ?? "/")")
                    }
                } else if requested.isEmpty, !started.contains(where: { if case .signInFailed = $0.1 { true } else { false } }) {
                    return fail("a failed check was not tried again")
                }
            }

            // A sign-in link that arrives loads it; a failed first sign-in
            // waits for the daemon.
            if case .signInAnswered(let id, let link) = event, id == before.pendingRequest {
                let keptHost = if case .loaded(let l) = before.phase, case .checking = l.page, link?.dashboardHost == l.session.dashboardHost { true } else { false }
                if let link, !keptHost {
                    guard started.count == 1, case .dashboard(link.url) = started[0].1 else { return fail("the link \(link.url) did not load") }
                    // The load counts the sign-ins that ended on the sign-in page before it.
                    if case .signingIn(let a) = before.phase {
                        guard case .loaded(let l) = model.phase, l.failures.count == a.failures.count else {
                            return fail("the load forgot \(a.failures.count) failed sign-ins")
                        }
                    }
                }
                // A failed first sign-in waits for the daemon; one after the
                // sign-in page waits as that page does.
                if link == nil, case .signingIn(let a) = before.phase {
                    if a.failures.count == 0 {
                        guard started.count == 1, case .status(.connecting) = started[0].1, case .status = model.phase else {
                            return fail("a failed first sign-in did not wait for the daemon")
                        }
                    } else if case .status = model.phase {
                        return fail("a failed sign-in after the sign-in page showed the status page")
                    }
                }
            }

            // A sign-in or status page replacing the dashboard shown opens
            // the route it showed, unless a route was asked for.
            switch event {
            case .opened(nil, let shownRoute, _, _), .daemonChanged(_, _, let shownRoute):
                let wasShown: Bool
                switch before.phase {
                case .loaded(let l), .closed(let l?): wasShown = if case .shown = l.page { true } else { false }
                default: wasShown = false
                }
                guard wasShown else { break }
                if case .signingIn = model.phase {
                    guard requested.count == 1, requested[0].1 == Self.next(shownRoute) else {
                        return fail("the sign-in replacing the dashboard went to \(requested), not \(Self.next(shownRoute))")
                    }
                }
                if case .status = model.phase, model.pendingRoute != shownRoute {
                    return fail("the status page replacing the dashboard lost the route \(shownRoute ?? "/")")
                }
            default:
                break
            }

            // A page that is no longer the dashboard holds no session.
            if case .web(let id, let e) = event, id == active {
                switch e {
                case .signInPageReceived, .failed: committed = nil
                default: break
                }
            }

            // The route asked for survives status pages, failures and retries
            // until the dashboard shows it: the dashboard host answered the
            // link that opens it, or the hash changed to it.
            if case .opened(let route?, _, _, _) = event { expected = route }
            if case .closed = event { expected = nil }
            if case .web(let id, .dashboardAnswered) = event, id == before.activeNavigation,
               case .loaded(let l) = before.phase, case .opening = l.page { expected = nil }
            for effect in effects {
                switch effect {
                case let .requestSignIn(id, api, next):
                    if let expected, next != "/#" + expected { return fail("sign-in \(id) went to \(next), not \(expected)") }
                    requests[id] = next
                    // A sign-in at the daemon of the dashboard the window
                    // holds only checks its host, closed or not; another
                    // daemon's replaces it.
                    if let c = committed {
                        if api.base == c.base {
                            guard case .loaded(let l) = model.phase, case .checking(id, _) = l.page else {
                                return fail("sign-in \(id) reloads the dashboard the window holds")
                            }
                        } else {
                            committed = nil
                        }
                    }
                case let .navigate(_, content):
                    committed = nil
                    switch content {
                    case .dashboard(let url):
                        hash = nil
                        let id = URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems?.first?.value.flatMap(Int.init)
                        guard let id, let next = requests[id] else { return fail("loaded \(url) that no request asked for") }
                        if let e = expected, next != "/#" + e { return fail("loaded \(next), not \(e)") }
                    case .status(let s):
                        if s.needsUser { staleUpTo = max(requests.keys.max() ?? 0, timers.max() ?? 0) }
                    case .signInFailed:
                        break
                    }
                case .setHash(let route):
                    if let e = expected, route != e { return fail("set the hash to \(route), not \(e)") }
                    hash = route
                    // Only the dashboard shown follows its hash; a page whose
                    // host is in question may be replaced.
                    if case .loaded(let l) = model.phase, case .shown = l.page { expected = nil }
                case .startTimer(let id, _):
                    timers.append(id)
                case .refresh, .perform:
                    break
                }
            }
            if case .loaded(let l) = model.phase, case .shown = l.page {
                committed = (l.session.api.base, l.session.dashboardHost)
            }
            if committed == nil { restartUnchecked = false }
            if let expected, model.pendingRoute != expected {
                return fail("the model lost the route \(expected)")
            }
        }
        return nil
    }
}
