import Foundation
import Testing
@testable import Portside

struct PortReplyTests {
    @Test func forwardedPortIsTheLocalOne() throws {
        let json = #"""
        {
          "daemon":{"version":"test","api":4},"config":{"path":"/c"},
          "remote":{"peer":{"name":"box","dnsName":"box.test","label":"box"},"status":"open","localPort":7878,"since":"now","mirrors":[{"port":3000,"local":4000,"state":"mirrored"}]},
          "servers":[
            {"name":"db","dirDisplay":"~/db","port":3000,"cpu":0,"mem":0,"display":"external",
             "hasProcess":false,"isUp":false,"canStart":true,"canStop":false,"canRestart":false,
             "heldWhileRetrying":false,"external":{"port":3000,"pid":42,"start":"db"}},
            {"name":"web","dirDisplay":"~/web","port":4000,"cpu":0,"mem":0,"display":"stopped",
             "hasProcess":false,"isUp":false,"canStart":true,"canStop":false,"canRestart":false,
             "heldWhileRetrying":false,"forwardedFrom":"box"}
          ]
        }
        """#
        let state = try JSONDecoder().decode(DaemonState.self, from: Data(json.utf8))
        let remote = try #require(state.remote)
        // The menu reads forwarding from the server rows. Remapping a port
        // changes those rows, not which computer the dashboard shows.
        let peer = try JSONDecoder().decode(RemoteInfo.self, from: Data(#"{"peer":{"name":"box","dnsName":"box.test","label":"box"},"status":"open","localPort":7878,"since":"now"}"#.utf8))
        #expect(remote == peer)
        #expect(state.servers.map(\.forwardedFrom) == [nil, remote.peer.name])
        #expect(state.servers.first?.external?.known == true)
    }

    @Test func onlyConfirmedFreeIsSuccess() throws {
        func read(_ status: Int, _ text: String) throws -> APIClient.FreeResult {
            try APIClient.freeResult(port: 3000, status: status, data: Data(text.utf8))
        }
        let free = #"{"code":"free"}"#
        #expect(try read(200, free) == .free)
        for body in ["", "{}", #"{"code":"changed"}"#, #"{"code":"free","error":"failed"}"#] {
            #expect(throws: DaemonError.self) { try read(200, body) }
        }
        #expect(throws: DaemonError.self) { try read(409, free) }
        let busy = #"{"code":"port_busy","error":"held","holder":{"port":3000,"pid":42,"start":"db"}}"#
        #expect(try read(409, busy) == .busy(PortHolder(port: 3000, pid: 42, command: nil, start: "db")))
        #expect(throws: DaemonError.self) { try read(200, busy) }
        #expect(throws: DaemonError.self) { try read(409, #"{"code":"port_busy","holder":{"port":4200,"pid":42,"start":"db"}}"#) }
    }
}
