#if DEBUG
import Foundation
import HealthKit

@MainActor
struct MainSleepReader {
    private let maximumSamples = 512

    func episodes(for day: MainSleepDay, requestingAccess: Bool) async throws -> [MainSleepEpisode] {
        guard HKHealthStore.isHealthDataAvailable() else { throw MainSleepReadError.unavailable }
        if #available(iOS 27.0, *) {
            // The current SDK cannot verify the earliest sample authorized on iOS 27.
            throw MainSleepReadError.incompleteHistory
        }
        let store = HKHealthStore()
        let type = HKCategoryType(.sleepAnalysis)
        if requestingAccess {
            try await store.requestAuthorization(toShare: [], read: [type])
            try Task.checkCancellation()
        }

        let now = Date.now
        // Read across both edges to catch episodes continuing outside this day's window.
        let start = day.readWindow.lowerBound.addingTimeInterval(-1)
        let end = min(day.readWindow.upperBound.addingTimeInterval(1), now)
        guard start < end else { return [] }
        guard store.earliestPermittedSampleDate() <= start else { throw MainSleepReadError.incompleteHistory }
        let predicate = HKQuery.predicateForSamples(withStart: start, end: end, options: [])
        let query = HKSampleQueryDescriptor(
            predicates: [.categorySample(type: type, predicate: predicate)],
            sortDescriptors: [SortDescriptor(\.startDate)],
            limit: maximumSamples + 1
        )
        let samples = try await query.result(for: store)
        guard samples.count <= maximumSamples else { throw MainSleepReadError.incompleteHistory }
        let stages = samples.compactMap { sample -> MainSleepSample? in
            let asleep: Bool
            switch HKCategoryValueSleepAnalysis(rawValue: sample.value) {
            case .asleepUnspecified, .asleepCore, .asleepDeep, .asleepREM: asleep = true
            case .awake: asleep = false
            default: return nil
            }
            return MainSleepSample(
                source: .init(bundle: sample.sourceRevision.source.bundleIdentifier, device: sample.device?.localIdentifier),
                start: sample.startDate, end: sample.endDate, asleep: asleep
            )
        }
        return try mainSleepEpisodes(from: stages, day: day, now: now)
    }
}
#endif
