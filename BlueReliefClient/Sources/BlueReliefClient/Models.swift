import Foundation

/// What the speaker is doing, as of `received`.
public struct Player: Decodable, Equatable, Sendable {
    public enum Source: String, Decodable, Sendable { case spotify, airplay }
    public enum Repeat: String, Decodable, CaseIterable, Sendable { case off, context, track }

    /// Nil while nothing has the speaker.
    public let source: Source?
    /// Whose Spotify it is, by the name of their device key.
    public let person: String?
    /// The phone that is sending AirPlay, by its name.
    public let sender: String?
    /// The person's own Spotify has been chosen once, and is signed in on the speaker since.
    public let isReady: Bool
    public var isPlaying: Bool
    /// Nil until the source has reported one.
    public var volume: Int?
    public var shuffle: Bool
    public var `repeat`: Repeat
    public let track: Track?
    /// How fast the position runs while it plays: a podcast's own speed, or 0 for a song that is loading.
    public let speed: Double
    private var position: TimeInterval
    private var received: Date

    private enum CodingKeys: String, CodingKey {
        case source, person, sender, volume, shuffle, track, speed
        case `repeat`
        case isReady = "ready"
        case isPlaying = "is_playing"
        case position = "position_ms"
    }

    public init(from decoder: Decoder) throws {
        let values = try decoder.container(keyedBy: CodingKeys.self)
        source = try values.decodeIfPresent(Source.self, forKey: .source)
        person = try values.decodeIfPresent(String.self, forKey: .person)
        sender = try values.decodeIfPresent(String.self, forKey: .sender)
        isReady = try values.decode(Bool.self, forKey: .isReady)
        isPlaying = try values.decode(Bool.self, forKey: .isPlaying)
        volume = try values.decodeIfPresent(Int.self, forKey: .volume)
        shuffle = try values.decode(Bool.self, forKey: .shuffle)
        `repeat` = try values.decode(Repeat.self, forKey: .repeat)
        track = try values.decodeIfPresent(Track.self, forKey: .track)
        speed = try values.decodeIfPresent(Double.self, forKey: .speed) ?? 1
        position = try values.decode(Double.self, forKey: .position) / 1000
        received = .now
    }

    /// Seconds into the track at `date`, never past its end.
    public func position(at date: Date) -> TimeInterval {
        let now = isPlaying ? position + max(date.timeIntervalSince(received), 0) * speed : position
        return min(now, track?.duration ?? now)
    }

    public mutating func seek(to seconds: TimeInterval) {
        position = seconds
        received = .now
    }

    public mutating func setPlaying(_ playing: Bool) {
        seek(to: position(at: .now))
        isPlaying = playing
    }
}

public struct Track: Decodable, Equatable, Sendable {
    public let id: String
    public let title: String
    public let artists: [String]
    public let album: String?
    public let duration: TimeInterval?
    /// Load it with `BlueReliefClient.artwork`: AirPlay's is on the service.
    public let artwork: URL?

    private enum CodingKeys: String, CodingKey {
        case id, title, artists, album, artwork
        case duration = "duration_ms"
    }

    public init(from decoder: Decoder) throws {
        let values = try decoder.container(keyedBy: CodingKeys.self)
        id = try values.decode(String.self, forKey: .id)
        title = try values.decode(String.self, forKey: .title)
        artists = try values.decode([String].self, forKey: .artists)
        album = try values.decodeIfPresent(String.self, forKey: .album)
        duration = try values.decodeIfPresent(Double.self, forKey: .duration).map { $0 / 1000 }
        artwork = try values.decodeIfPresent(URL.self, forKey: .artwork)
    }
}

public struct Playlist: Decodable, Equatable, Identifiable, Sendable {
    public let uri: String
    public let name: String
    public let artwork: URL?
    public let tracks: Int
    public var id: String { uri }
}

/// A track from the person's own listening.
public struct RecentTrack: Decodable, Equatable, Identifiable, Sendable {
    public let uri: String
    public let name: String
    public let artists: [String]
    public let artwork: URL?
    public var id: String { uri }
}

/// The Spotify account a device key connected.
public struct SpotifyAccount: Decodable, Equatable, Sendable {
    public let id: String
    public let name: String
    /// The day on which Spotify ends the connection. Nil for one from before that was kept.
    public let until: Date?

    private enum CodingKeys: String, CodingKey { case id, name, until }

    public init(from decoder: Decoder) throws {
        let values = try decoder.container(keyedBy: CodingKeys.self)
        id = try values.decode(String.self, forKey: .id)
        name = try values.decode(String.self, forKey: .name)
        until = try values.decodeIfPresent(String.self, forKey: .until).flatMap {
            try? Date($0, strategy: Date.ISO8601FormatStyle(timeZone: .current).year().month().day())
        }
    }
}
