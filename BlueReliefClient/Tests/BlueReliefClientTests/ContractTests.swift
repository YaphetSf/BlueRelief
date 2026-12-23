import Foundation
import Testing
@testable import BlueReliefClient

/// The bodies here are the ones internal/server's tests hold the server to.
@Suite struct ContractTests {
    private static let playing = """
        {"source":"spotify","person":"ding","ready":false,"is_playing":true,"position_ms":30000,"volume":72,"shuffle":true,"repeat":"context",\
        "track":{"id":"t1","title":"Song","artists":["A"],"album":"Album","duration_ms":60000,"artwork":"https://art"}}
        """
    private static let podcast = """
        {"source":"spotify","person":"ding","ready":false,"is_playing":true,"position_ms":1000,"speed":1.5,"shuffle":false,"repeat":"off",\
        "track":{"id":"e1","title":"Episode","artists":["Show"],"duration_ms":3600000}}
        """
    private static let airplay = """
        {"source":"airplay","sender":"Phone","ready":false,"is_playing":true,"position_ms":0,"volume":50,"shuffle":false,"repeat":"off",\
        "track":{"id":"airplay:1","title":"Cast","artists":[],"artwork":"/v1/artwork?rev=cover-1.jpg"}}
        """

    private func client(_ answer: @escaping @Sendable (URLRequest, Data) -> (Int, String)) -> (BlueReliefClient, String) {
        let host = UUID().uuidString.lowercased()
        Stub.answers.withLock { $0[host] = answer }
        let configuration = URLSessionConfiguration.ephemeral
        configuration.protocolClasses = [Stub.self]
        return (BlueReliefClient(
            configuration: configuration, endpoint: { BlueReliefEndpoint(url: URL(string: "http://\(host):8085")!) },
            key: { "secret" }
        ), host)
    }

    @Test func playerDecodes() throws {
        var player = try JSONDecoder().decode(Player.self, from: Data(Self.playing.utf8))
        #expect(player.person == "ding" && !player.isReady)
        #expect(player.source == .spotify && player.volume == 72 && player.shuffle && player.repeat == .context)
        #expect(player.track?.duration == 60 && player.track?.artwork == URL(string: "https://art"))
        #expect(abs(player.position(at: .now.addingTimeInterval(10)) - 40) < 1)
        #expect(player.position(at: .now.addingTimeInterval(600)) == 60)
        player.setPlaying(false)
        #expect(abs(player.position(at: .now.addingTimeInterval(10)) - 30) < 1)
        player.seek(to: 5)
        #expect(player.position(at: .now) == 5)

        let podcast = try JSONDecoder().decode(Player.self, from: Data(Self.podcast.utf8))
        #expect(abs(podcast.position(at: .now.addingTimeInterval(10)) - 16) < 1)

        let airplay = try JSONDecoder().decode(Player.self, from: Data(Self.airplay.utf8))
        #expect(airplay.source == .airplay && airplay.sender == "Phone" && airplay.speed == 1)

        let idle = try JSONDecoder().decode(
            Player.self, from: Data(#"{"ready":false,"is_playing":false,"position_ms":0,"shuffle":false,"repeat":"off"}"#.utf8))
        #expect(idle.source == nil && idle.track == nil && idle.volume == nil && idle.sender == nil)
    }

    @Test func commandsSendWhatTheServerReads() async throws {
        let sent = Mailbox()
        let (client, _) = client { request, body in
            sent.add("\(request.httpMethod!) \(request.url!.path()) \(String(decoding: body, as: UTF8.self))")
            #expect(request.value(forHTTPHeaderField: "Authorization") == "Bearer secret")
            return (204, "")
        }
        try await client.play()
        try await client.play(JSONDecoder().decode(Playlist.self, from: Data(#"{"uri":"p","name":"P","tracks":2}"#.utf8)))
        try await client.play([JSONDecoder().decode(RecentTrack.self, from: Data(#"{"uri":"t","name":"T","artists":[]}"#.utf8))])
        try await client.pause()
        try await client.next()
        try await client.previous()
        try await client.setVolume(30)
        try await client.seek(to: 1.5)
        try await client.setShuffle(true)
        try await client.setRepeat(.track)
        try await client.signOut()
        #expect(sent.all == [
            "POST /v1/player/play ", #"POST /v1/player/play {"context":"p"}"#, #"POST /v1/player/play {"tracks":["t"]}"#,
            "POST /v1/player/pause ", "POST /v1/player/next ", "POST /v1/player/previous ",
            #"POST /v1/player/volume {"percent":30}"#, #"POST /v1/player/seek {"position_ms":1500}"#,
            #"POST /v1/player/shuffle {"on":true}"#, #"POST /v1/player/repeat {"mode":"track"}"#, "DELETE /v1/account ",
        ])
    }

    @Test func libraryAndAccountDecode() async throws {
        let (client, _) = client { request, _ in
            switch (request.httpMethod!, request.url!.path()) {
            case ("POST", "/v1/speaker"): (200, #"{"choose":true}"#)
            case (_, "/v1/library/playlists"): (200, #"{"playlists":[{"uri":"p","name":"P","artwork":"https://a","tracks":2}]}"#)
            case (_, "/v1/library/recent"): (200, #"{"tracks":[{"uri":"t","name":"T","artists":["A"]}]}"#)
            case ("POST", "/v1/account/login"): (200, #"{"url":"https://accounts.spotify.com/authorize?a=b"}"#)
            case ("POST", "/v1/account"): (200, #"{"account":{"id":"u","name":"U","until":"2027-06-20"}}"#)
            default: (200, #"{"account":null}"#)
            }
        }
        #expect(try await !client.claimSpeaker())
        #expect(try await client.playlists().first?.tracks == 2)
        #expect(try await client.recent().first?.artists == ["A"])
        #expect(try await client.account() == nil)
        #expect(try await client.beginSignIn().host() == "accounts.spotify.com")
        let signedIn = try await client.finishSignIn(URL(string: "incandenza-spotify://callback?code=c&state=s")!)
        #expect(signedIn?.name == "U")
        #expect(try Calendar.current.dateComponents([.year, .month, .day, .hour], from: #require(signedIn?.until))
            == DateComponents(year: 2027, month: 6, day: 20, hour: 0))
        #expect(try JSONDecoder().decode(SpotifyAccount.self, from: Data(#"{"id":"u","name":"U"}"#.utf8)).until == nil)
        #expect(try await client.finishSignIn(URL(string: "incandenza-spotify://callback?error=access_denied&state=s")!) == nil)
        await #expect(throws: BlueReliefError.badResponse) {
            _ = try await client.finishSignIn(URL(string: "incandenza-spotify://callback")!)
        }
    }

    @Test func onlyTheServiceGetsTheKey() async throws {
        let asked = Mailbox()
        let answer: @Sendable (URLRequest, Data) -> (Int, String) = { request, _ in
            asked.add("\(request.url!.absoluteString) \(request.value(forHTTPHeaderField: "Authorization") ?? "none")")
            return (200, "art")
        }
        let (client, host) = client(answer)
        Stub.answers.withLock { $0["covers.example"] = answer }
        let own = try JSONDecoder().decode(Player.self, from: Data(Self.airplay.utf8)).track!.artwork!
        _ = try await client.artwork(own)
        _ = try await client.artwork(URL(string: "https://covers.example/1")!)
        #expect(asked.all == ["http://\(host):8085/v1/artwork?rev=cover-1.jpg Bearer secret", "https://covers.example/1 none"])
    }

    @Test func errorsCarryTheServersWords() async throws {
        let (refused, _) = client { _, _ in (409, #"{"error":"Choose BlueRelief in Spotify first"}"#) }
        await #expect(throws: BlueReliefError.http(status: 409, reason: "Choose BlueRelief in Spotify first")) {
            try await refused.play()
        }
        let (unknown, _) = client { _, _ in (401, #"{"detail":"device key required"}"#) }
        await #expect(throws: BlueReliefError.unauthorized) { try await unknown.pause() }
        let (ungranted, _) = client { _, _ in (403, #"{"detail":"service not granted"}"#) }
        await #expect(throws: BlueReliefError.http(status: 403, reason: "service not granted")) { _ = try await ungranted.player() }
    }

    @Test func streamYieldsPlayersAndThenThrows() async throws {
        let (client, _) = client { _, _ in
            (200, "event: player\ndata: \(Self.playing)\n\n: ping\n\nevent: other\ndata: {}\n\nevent: player\ndata: \(Self.airplay)\n\n")
        }
        var sources: [Player.Source?] = []
        await #expect(throws: BlueReliefError.disconnected) {
            for try await player in client.stream() { sources.append(player.source) }
        }
        #expect(sources == [.spotify, .airplay])
    }
}

private final class Mailbox: @unchecked Sendable {
    private let lock = NSLock()
    private var items: [String] = []
    func add(_ item: String) { lock.withLock { items.append(item) } }
    var all: [String] { lock.withLock { items } }
}

import os

private final class Stub: URLProtocol, @unchecked Sendable {
    typealias Answer = @Sendable (URLRequest, Data) -> (Int, String)
    static let answers = OSAllocatedUnfairLock<[String: Answer]>(initialState: [:])

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func stopLoading() {}

    override func startLoading() {
        var body = Data()
        if let stream = request.httpBodyStream {
            stream.open()
            var buffer = [UInt8](repeating: 0, count: 4096)
            while case let count = stream.read(&buffer, maxLength: buffer.count), count > 0 { body.append(contentsOf: buffer[..<count]) }
            stream.close()
        }
        let answer = Self.answers.withLock { $0[request.url!.host()!] }!
        let (status, text) = answer(request, body)
        client?.urlProtocol(self, didReceive: HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: nil, headerFields: nil)!,
                            cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data(text.utf8))
        client?.urlProtocolDidFinishLoading(self)
    }
}
