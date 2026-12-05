#if DEBUG
import Foundation

struct MainSleepDay {
    let date: String
    let timeZone: TimeZone
    let wakeDay: Range<Date>
    let readWindow: Range<Date>
    let nightWindow: Range<Date>

    var calendar: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = timeZone
        return calendar
    }

    init?(selection: Date, timeZone: TimeZone) {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = timeZone
        guard let day = calendar.dateInterval(of: .day, for: selection),
              let previous = calendar.date(byAdding: .day, value: -1, to: day.start),
              let readStart = calendar.date(bySettingHour: 12, minute: 0, second: 0, of: previous),
              let readEnd = calendar.date(bySettingHour: 12, minute: 0, second: 0, of: day.start),
              let nightStart = calendar.date(bySettingHour: 22, minute: 0, second: 0, of: previous),
              let nightEnd = calendar.date(bySettingHour: 5, minute: 0, second: 0, of: day.start),
              readStart < readEnd, nightStart < nightEnd else { return nil }
        let components = calendar.dateComponents([.year, .month, .day], from: selection)
        guard let year = components.year, let month = components.month, let dayNumber = components.day else { return nil }
        date = String(format: "%04d-%02d-%02d", year, month, dayNumber)
        self.timeZone = timeZone
        wakeDay = day.start..<day.end
        readWindow = readStart..<readEnd
        nightWindow = nightStart..<nightEnd
    }
}

struct MainSleepEpisode: Hashable {
    let startsAt: Date
    let wakesAt: Date
}

struct MainSleepSample {
    struct Source: Hashable {
        let bundle: String
        let device: String?
    }

    let source: Source
    let start: Date
    let end: Date
    let asleep: Bool
}

enum MainSleepReadError: Error {
    case unavailable
    case incompleteHistory
}

private struct MainSleepSegment {
    var coverageEnd: Date
    var episode: MainSleepEpisode?

    init(_ sample: MainSleepSample) {
        coverageEnd = sample.end
        extend(with: sample)
    }

    mutating func extend(with sample: MainSleepSample) {
        coverageEnd = max(coverageEnd, sample.end)
        // An awake stage can bridge asleep stages, but it does not give a sleep moment.
        if sample.asleep {
            episode = MainSleepEpisode(startsAt: episode?.startsAt ?? sample.start,
                                       wakesAt: max(episode?.wakesAt ?? sample.end, sample.end))
        }
    }
}

func mainSleepEpisodes(from samples: [MainSleepSample], day: MainSleepDay, now: Date) throws -> [MainSleepEpisode] {
    var currentBySource: [MainSleepSample.Source: MainSleepSegment] = [:]
    var candidatesBySource: [MainSleepSample.Source: MainSleepEpisode] = [:]

    func record(_ segment: MainSleepSegment, source: MainSleepSample.Source) throws {
        guard let episode = segment.episode,
              episode.startsAt < day.nightWindow.upperBound,
              episode.wakesAt > day.nightWindow.lowerBound else { return }
        // A gap without an explicit awake stage cannot establish one whole night.
        guard candidatesBySource[source] == nil,
              episode.startsAt >= day.readWindow.lowerBound,
              episode.wakesAt <= day.readWindow.upperBound else { throw MainSleepReadError.incompleteHistory }
        candidatesBySource[source] = episode
    }

    for sample in samples.sorted(by: { $0.start < $1.start }) {
        guard sample.start < sample.end else { continue }
        if var current = currentBySource[sample.source] {
            if sample.start <= current.coverageEnd {
                current.extend(with: sample)
                currentBySource[sample.source] = current
                continue
            }
            try record(current, source: sample.source)
        }
        currentBySource[sample.source] = MainSleepSegment(sample)
    }
    for (source, current) in currentBySource {
        try record(current, source: source)
    }
    var episodes = Set<MainSleepEpisode>()
    for episode in candidatesBySource.values {
        if episode.wakesAt <= now, day.wakeDay.contains(episode.wakesAt) {
            episodes.insert(episode)
        }
    }
    return episodes.sorted {
        if $0.startsAt == $1.startsAt { return $0.wakesAt < $1.wakesAt }
        return $0.startsAt < $1.startsAt
    }
}
#endif
