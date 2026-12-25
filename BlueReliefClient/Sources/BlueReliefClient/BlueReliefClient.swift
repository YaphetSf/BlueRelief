import Foundation

public struct BlueReliefEndpoint: Equatable, Sendable {
    public let url: URL

    public init(url: URL) {
        self.url = url
    }
}

public enum BlueReliefError: LocalizedError, Equatable {
    case notConfigured
    case unauthorized
    case http(status: Int, reason: String)
    case badResponse
    case disconnected

    public var errorDescription: String? {
        switch self {
        case .notConfigured: "Not connected"
        case .unauthorized: "Request refused"
        case .http(let status, let reason): reason.isEmpty ? "HTTP \(status)" : reason
        case .badResponse: "Unexpected reply"
        case .disconnected: "Disconnected"
        }
    }
}

/// BlueRelief's `/v1` contract. The endpoint is resolved per request, so a
/// rediscovered address takes effect without rebuilding the client.
public final class BlueReliefClient: Sendable {
    /// The scheme Spotify returns a sign-in on.
    public static let callbackScheme = "incandenza-spotify"

    private let resolve: @Sendable () -> BlueReliefEndpoint?
    private let key: @Sendable () -> String?
    private let session: URLSession

    public init(
        configuration: URLSessionConfiguration = BlueReliefClient.defaultConfiguration,
        endpoint resolve: @escaping @Sendable () -> BlueReliefEndpoint?,
        key: @escaping @Sendable () -> String?
    ) {
        self.resolve = resolve
        self.key = key
        self.session = URLSession(configuration: configuration)
    }

    public static var defaultConfiguration: URLSessionConfiguration {
        let configuration = URLSessionConfiguration.default
        configuration.timeoutIntervalForRequest = 15
        configuration.timeoutIntervalForResource = 24 * 3600
        configuration.waitsForConnectivity = false
        return configuration
    }

    // MARK: Player

    public func player() async throws -> Player {
        try await send(request("player"), as: Player.self)
    }

    /// Every change to the player. Ends by throwing when the connection drops; the caller decides
    /// when to reconnect.
    public func stream() -> AsyncThrowingStream<Player, Error> {
        AsyncThrowingStream { continuation in
            let task = Task {
                do {
                    let built = try request("events", accept: "text/event-stream")
                    let (bytes, response) = try await session.bytes(for: built)
                    guard (response as? HTTPURLResponse)?.statusCode == 200 else {
                        try Self.check(response, data: Data())
                        throw BlueReliefError.badResponse
                    }
                    var framer = PlayerFramer()
                    for try await byte in bytes {
                        try Task.checkCancellation()
                        if let player = try framer.consume(byte) { continuation.yield(player) }
                    }
                    throw BlueReliefError.disconnected
                } catch {
                    continuation.finish(throwing: error)
                }
            }
            continuation.onTermination = { _ in task.cancel() }
        }
    }

    /// Gives the speaker to the person's own Spotify and returns once it plays there: what they
    /// last had, or else their recent songs. False when that is not signed in there yet: they
    /// choose BlueRelief in the Spotify app, on the home Wi-Fi, once and for good.
    public func claimSpeaker() async throws -> Bool {
        struct Reply: Decodable { let choose: Bool }
        return try await !send(request("speaker", method: "POST"), as: Reply.self).choose
    }

    /// Stops the person's own Spotify on the speaker and lets the speaker go. A claim brings it back.
    public func releaseSpeaker() async throws {
        _ = try await data(for: request("speaker", method: "DELETE"))
    }

    /// Resumes what is on the speaker.
    public func play() async throws { try await tell("player/play") }
    /// Plays a playlist of the person's own, which gives them the speaker.
    public func play(_ playlist: Playlist) async throws { try await tell("player/play", ["context": playlist.uri]) }
    /// Plays the tracks in order, from the first, which gives them the speaker.
    public func play(_ tracks: [RecentTrack]) async throws {
        try await tell("player/play", ["tracks": tracks.map(\.uri)])
    }
    public func pause() async throws { try await tell("player/pause") }
    public func next() async throws { try await tell("player/next") }
    public func previous() async throws { try await tell("player/previous") }
    public func setVolume(_ percent: Int) async throws { try await tell("player/volume", ["percent": percent]) }
    public func seek(to seconds: TimeInterval) async throws {
        try await tell("player/seek", ["position_ms": Int(seconds * 1000)])
    }
    public func setShuffle(_ on: Bool) async throws { try await tell("player/shuffle", ["on": on]) }
    public func setRepeat(_ mode: Player.Repeat) async throws { try await tell("player/repeat", ["mode": mode.rawValue]) }

    // MARK: Library

    public func playlists() async throws -> [Playlist] {
        struct Reply: Decodable { let playlists: [Playlist] }
        return try await send(request("library/playlists"), as: Reply.self).playlists
    }

    public func recent() async throws -> [RecentTrack] {
        struct Reply: Decodable { let tracks: [RecentTrack] }
        return try await send(request("library/recent"), as: Reply.self).tracks
    }

    /// A cover's bytes. Only the service itself is ever sent the key.
    public func artwork(_ url: URL) async throws -> Data {
        guard url.host() == nil else { return try await data(for: URLRequest(url: url)) }
        guard let resolved = resolve().flatMap({ URL(string: url.relativeString, relativeTo: $0.url) }) else {
            throw BlueReliefError.notConfigured
        }
        return try await data(for: keyed(resolved.absoluteURL))
    }

    // MARK: Spotify account

    public func account() async throws -> SpotifyAccount? {
        try await send(request("account"), as: AccountReply.self).account
    }

    /// The Spotify page that asks the person to sign in. It ends on `callbackScheme`.
    public func beginSignIn() async throws -> URL {
        struct Reply: Decodable { let url: URL }
        return try await send(request("account/login", method: "POST"), as: Reply.self).url
    }

    /// Hands back the URL Spotify ended on; nil when the person declined.
    public func finishSignIn(_ callback: URL) async throws -> SpotifyAccount? {
        let answer = URLComponents(url: callback, resolvingAgainstBaseURL: false)?.queryItems ?? []
        func value(_ name: String) -> String? { answer.first { $0.name == name }?.value }
        if value("error") == "access_denied" { return nil }
        guard let code = value("code"), let state = value("state") else { throw BlueReliefError.badResponse }
        return try await send(request("account", method: "POST", body: ["code": code, "state": state]),
                              as: AccountReply.self).account
    }

    public func signOut() async throws {
        _ = try await data(for: request("account", method: "DELETE"))
    }

    // MARK: Plumbing

    private struct AccountReply: Decodable { let account: SpotifyAccount? }

    func request(
        _ path: String, method: String = "GET", body: [String: Any]? = nil, accept: String = "application/json"
    ) throws -> URLRequest {
        guard let endpoint = resolve() else { throw BlueReliefError.notConfigured }
        var request = keyed(endpoint.url.appending(path: "v1/" + path))
        // The stream is idle between changes except for the server's 15 s keepalive.
        request.timeoutInterval = accept == "text/event-stream" ? 45 : 15
        request.httpMethod = method
        request.setValue(accept, forHTTPHeaderField: "Accept")
        if let body {
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
            request.httpBody = try JSONSerialization.data(withJSONObject: body, options: .sortedKeys)
        }
        return request
    }

    private func keyed(_ url: URL) -> URLRequest {
        var request = URLRequest(url: url)
        if let key = key() { request.setValue("Bearer \(key)", forHTTPHeaderField: "Authorization") }
        return request
    }

    private func tell(_ path: String, _ body: [String: Any]? = nil) async throws {
        _ = try await data(for: request(path, method: "POST", body: body))
    }

    private func data(for request: URLRequest) async throws -> Data {
        let (data, response) = try await session.data(for: request)
        try Self.check(response, data: data)
        return data
    }

    private func send<T: Decodable>(_ request: URLRequest, as type: T.Type) async throws -> T {
        let data = try await data(for: request)
        do { return try JSONDecoder().decode(T.self, from: data) } catch { throw BlueReliefError.badResponse }
    }

    static func check(_ response: URLResponse, data: Data) throws {
        guard let http = response as? HTTPURLResponse else { throw BlueReliefError.badResponse }
        switch http.statusCode {
        case 200..<300: return
        case 401: throw BlueReliefError.unauthorized
        default:
            let payload = try? JSONSerialization.jsonObject(with: data) as? [String: Any]
            let reason = (payload?["error"] ?? payload?["detail"]) as? String ?? ""
            throw BlueReliefError.http(status: http.statusCode, reason: reason)
        }
    }
}

/// Server-sent events, one byte at a time; only `player` frames carry a player.
struct PlayerFramer {
    private var line: [UInt8] = []
    private var name = ""
    private var data = ""

    mutating func consume(_ byte: UInt8) throws -> Player? {
        guard byte == UInt8(ascii: "\n") else {
            line.append(byte)
            guard line.count <= 1_000_000 else { throw BlueReliefError.badResponse }
            return nil
        }
        let text = String(decoding: line, as: UTF8.self)
        line.removeAll(keepingCapacity: true)
        if text.isEmpty {
            defer { name = ""; data = "" }
            guard name == "player" else { return nil }
            guard let player = try? JSONDecoder().decode(Player.self, from: Data(data.utf8)) else {
                throw BlueReliefError.badResponse
            }
            return player
        }
        if text.hasPrefix("event: ") { name = String(text.dropFirst(7)) }
        if text.hasPrefix("data: ") { data = String(text.dropFirst(6)) }
        return nil
    }
}
