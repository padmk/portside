import Foundation
import Testing
@testable import Portside

/// The retry of a request refused while the daemon restarts.
struct APIClientRetryTests {
    /// The cutoff is checked before every attempt: a refused request gives
    /// up at its cutoff, not one pause and one attempt after it.
    @Test func refusedRequestGivesUpAtItsCutoff() async throws {
        // Nothing listens on port 1: every connection is refused.
        let api = APIClient(base: URL(string: "http://127.0.0.1:1")!, token: "t")
        let began = Date()
        do {
            _ = try await api.send(within: 0.3) { URLRequest(url: api.base.appending(path: "api/state")) }
            Issue.record("a request to a closed port succeeded")
        } catch let error as URLError {
            #expect(error.code == .cannotConnectToHost)
        }
        let took = Date().timeIntervalSince(began)
        #expect(took >= 0.3 && took < 0.45, "gave up after \(took) s, want at its 0.3 s cutoff")
    }
}
