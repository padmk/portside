import Foundation

extension APIClient {
    /// Local and relayed events share the local daemon's signed handshake.
    @MainActor
    func events(path: String, query: [URLQueryItem] = [],
                opened: (URLSessionWebSocketTask) -> Void = { _ in },
                received: (String, Data) throws -> Void) async throws {
        guard var comps = URLComponents(url: base, resolvingAgainstBaseURL: false) else { throw URLError(.badURL) }
        comps.scheme = "ws"
        comps.path = "/" + path
        if !query.isEmpty { comps.queryItems = query }
        guard let url = comps.url else { throw URLError(.badURL) }
        var retried = false
        while true {
            let epoch = try await DaemonHandshake.shared.epoch(base: base, token: token)
            // Cancelled during the handshake: no socket may open for a step that ended.
            if Task.isCancelled { return }
            var req = URLRequest(url: url)
            guard let challenge = RequestSigner.sign(&req, token: token, epoch: epoch) else { throw DaemonError.unverified }
            let ws = DaemonSession.shared.webSocketTask(with: req)
            ws.maximumMessageSize = 32 << 20
            opened(ws)
            ws.resume()
            defer { ws.cancel(with: .goingAway, reason: nil) }
            var msg: URLSessionWebSocketTask.Message
            do {
                msg = try await Self.receive(ws)
            } catch {
                guard (ws.response as? HTTPURLResponse)?.statusCode == 401 else { throw error }
                if !retried, await DaemonHandshake.shared.renewed(base: base, token: token, after: epoch) {
                    retried = true
                    continue
                }
                throw DaemonError.refused
            }
            guard let http = ws.response as? HTTPURLResponse,
                  RequestSigner.proven(http, token: token, challenge: challenge) != nil else {
                await DaemonHandshake.shared.forget(base)
                throw DaemonError.unverified
            }
            while true {
                if Task.isCancelled { return }
                let data: Data
                switch msg {
                case .string(let s): data = Data(s.utf8)
                case .data(let d): data = d
                @unknown default: data = Data()
                }
                try received(epoch, data)
                if Task.isCancelled { return }
                msg = try await Self.receive(ws)
            }
        }
    }

    /// The socket's next message. Cancelling the task closes the socket, since
    /// a pending receive does not end on cancellation by itself.
    private static func receive(_ ws: URLSessionWebSocketTask) async throws -> URLSessionWebSocketTask.Message {
        try await withTaskCancellationHandler {
            try await ws.receive()
        } onCancel: {
            ws.cancel(with: .goingAway, reason: nil)
        }
    }
}
