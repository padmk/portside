import Foundation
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
        #expect(servers.map(\.menuBrowserURL) == [alias, nil, nil])
    }
}
