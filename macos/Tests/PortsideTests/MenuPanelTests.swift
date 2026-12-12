import Foundation
import JavaScriptCore
import Testing
@testable import Portside

struct MenuPanelTests {
    @Test func rowUsesTheDaemonAliasOnlyWhenOpenable() throws {
        let alias = "http://game.localhost:7879/play/#/"
        let json = #"""
        [
          {"name":"game","dirDisplay":"~/game","port":3002,"cpu":0,"mem":0,"display":"running",
           "url":"http://127.0.0.1:3002/play/#/","alias":"\#(alias)",
           "hasProcess":true,"isUp":true,"canStart":false,"canStop":true,"canRestart":true,"heldWhileRetrying":false},
          {"name":"idle","dirDisplay":"~/idle","port":3003,"cpu":0,"mem":0,"display":"stopped",
           "alias":"http://idle.localhost:7879",
           "hasProcess":false,"isUp":false,"canStart":true,"canStop":false,"canRestart":false,"heldWhileRetrying":false},
          {"name":"worker","dirDisplay":"~/worker","port":0,"cpu":0,"mem":0,"display":"running",
           "hasProcess":true,"isUp":true,"canStart":false,"canStop":true,"canRestart":true,"heldWhileRetrying":false}
        ]
        """#
        let servers = try JSONDecoder().decode([Server].self, from: Data(json.utf8))
        #expect(servers.map(MenuComputer.local.browserURL) == [alias, nil, nil])
    }

    private let connection = #"{"peer":{"name":"Studio","dnsName":"studio.example","label":"studio"},"localPort":7890,"status":"open","since":"one"}"#

    private func frame(_ names: [(String, Bool)], alias: String = "http://box.localhost:7878/play?q=a%20b#/") -> Data {
        let rows = names.map { name, active in
            #"""
            {"name":"\#(name)","dirDisplay":"~/app","port":3002,"cpu":0,"mem":0,"display":"\#(active ? "running" : "stopped")",
             "alias":"\#(alias)","group":"\#(name.prefix(1))","hasProcess":\#(active),"isUp":\#(active),
             "canStart":\#(!active),"canStop":\#(active),"canRestart":\#(active),"heldWhileRetrying":false}
            """#
        }
        return Data(#"""
        {"daemon":{"api":4,"version":"test"},"config":{"path":"/c"},"remote":\#(connection),
         "servers":[\#(rows.joined(separator: ","))],"groupActions":{"z":{"stop":1,"start":0}}}
        """#.utf8)
    }

    @Test func activeRowsComeFirstAcrossGroups() throws {
        let remote = try JSONDecoder().decode(RemoteInfo.self, from: Data(connection.utf8))
        let data = frame([("z", true), ("b", false), ("a", false), ("c", true)])
        let list = try MenuList.peerFrame(data, expected: remote)
        #expect(list.servers.map(\.name) == ["c", "z", "a", "b"])
        #expect(list.groups["z"]?.stop == 1)
        let computer = MenuComputer.peer(remote)
        #expect(computer.browserURL(list.servers[0]) == "http://c.studio.localhost:7890/play?q=a%20b#/")
        #expect(computer.browserURL(list.servers[2]) == nil)
        #expect(computer.apiPath == "api/peer/studio.example")
        #expect(MenuComputer.local.apiPath == "api")
        #expect(!computer.available(with: nil))
        #expect(MenuComputer.local.available(with: remote))
        let later = try JSONDecoder().decode(RemoteInfo.self, from: Data(connection.replacingOccurrences(of: "one", with: "two").utf8))
        #expect(!computer.available(with: later))
        #expect(throws: (any Error).self) { try MenuList.peerFrame(data, expected: later) }
    }

    @Test func remoteNamesAndLinksStayOnTheirComputer() throws {
        let remote = try JSONDecoder().decode(RemoteInfo.self, from: Data(connection.utf8))
        let peer = MenuComputer.peer(remote)
        for url in ["file:///tmp/test", "custom://open", "https://user:pass@unrelated.test:123/a"] {
            let list = try MenuList.peerFrame(frame([("game", true)], alias: url), expected: remote)
            let expected = url.hasPrefix("https:") ? "http://game.studio.localhost:7890/a" : nil
            #expect(peer.browserURL(list.servers[0]) == expected)
        }
        for names in [[("../bad", true)], [("game", true), ("game", false)]] {
            #expect(throws: (any Error).self) { try MenuList.peerFrame(frame(names), expected: remote) }
        }
    }

    @MainActor @Test func dashboardReceivesMachineAndRouteTogether() throws {
        let remote = try JSONDecoder().decode(RemoteInfo.self, from: Data(connection.utf8))
        let js = try #require(JSContext())
        js.evaluateScript("""
        const history = {
            replaceState(state, _, hash) { this.state = state; this.hash = hash },
            pushState(state, _, hash) { this.replaceState(state, _, hash) }
        }
        const window = { dispatchEvent() { this.selected = history.state.machine + history.hash } }
        class HashChangeEvent {}
        const navigate = \(DashboardWindowController.menuNavigation)
        """)
        let logs = MenuComputer.peer(remote).route("api", terminal: true)
        let local = MenuComputer.local.route("api", terminal: false)
        js.evaluateScript("navigate('#\(logs)', false)")
        #expect(js.evaluateScript("history.state.machine + history.hash")?.toString() == "studio.example#/api/terminal")
        js.evaluateScript("navigate('#\(local)', true)")
        #expect(js.evaluateScript("window.selected")?.toString() == "#/api")
        js.evaluateScript("navigate('#\(logs)', true)")
        #expect(js.evaluateScript("window.selected")?.toString() == "studio.example#/api/terminal")
        #expect(js.exception == nil)
    }
}
