#if DEBUG
import Foundation
import HealthKit
import HistoryCore
import Network
import Observation
import UIKit

@MainActor
@Observable
final class WeightBackgroundSync {
    static let shared = WeightBackgroundSync()

    private(set) var isEnabled = false
    private(set) var isBusy = false
    private(set) var canEnable = false
    private(set) var canDisable = false
    private(set) var lastSyncedAt: Date?
    private(set) var message: String?

    @ObservationIgnored private var clientProvider: (@MainActor () -> HistoryClient?)?
    @ObservationIgnored private var worker: Task<Void, Never>?
    @ObservationIgnored private var needsWork = false
    @ObservationIgnored private var sessionChanging = false
    @ObservationIgnored private var generation = 0
    @ObservationIgnored private var deliveryUnavailable = false
    @ObservationIgnored private var backgroundTask = UIBackgroundTaskIdentifier.invalid
    @ObservationIgnored private var deliveryTask: Task<Void, Never>?
    @ObservationIgnored private var wantsDelivery = false
    @ObservationIgnored private var deliveryEnabled: Bool?
    @ObservationIgnored private var monitor: NWPathMonitor?
    @ObservationIgnored private var protectedDataObserver: (any NSObjectProtocol)?
    @ObservationIgnored private var healthObserver: HKObserverQuery?
    @ObservationIgnored private let healthStore = HKHealthStore()
    @ObservationIgnored private let weightType = HKQuantityType(.bodyMass)

    private init() {}

    func launch(client: @escaping @MainActor () -> HistoryClient?) {
        guard clientProvider == nil else { return }
        clientProvider = client
        if marker == .observe { setObservation(active: true) }
        if marker == .disable { setObservation(active: false) }
        protectedDataObserver = NotificationCenter.default.addObserver(
            forName: UIApplication.protectedDataDidBecomeAvailableNotification,
            object: nil,
            queue: .main
        ) { [weak self] _ in
            Task { @MainActor in self?.resumeAfterAvailabilityChange() }
        }
        let monitor = NWPathMonitor()
        monitor.pathUpdateHandler = { [weak self] path in
            guard path.status == .satisfied else { return }
            Task { @MainActor in self?.resumeAfterAvailabilityChange() }
        }
        monitor.start(queue: DispatchQueue(label: "health-weight-reachability"))
        self.monitor = monitor
        requestWork()
    }

    func foreground() {
        requestWork()
    }

    func suspendForSessionChange() {
        sessionChanging = true
        invalidateWork()
        setObservation(active: false)
        isBusy = false
        clearPresentation()
    }

    func sessionDidChange() {
        sessionChanging = false
        requestWork()
    }

    func enable() async {
        guard canEnable, !sessionChanging, !isBusy else { return }
        let operation = beginAction()
        defer { finishAction(operation) }
        guard let client = clientProvider?(),
              let scope = try? await client.weightSyncScope(),
              acceptsFixtureScope(scope),
              isCurrent(operation) else { return }
        do {
            let previous = try Journal.load()
            let localScope = Scope(scope)
            if let previous, previous.scope != localScope {
                canEnable = false
                message = "На этом iPhone синхронизация настроена для другого аккаунта."
                return
            }
            if fixture == nil {
                try await healthStore.requestAuthorization(toShare: [], read: [weightType])
            }
            guard isCurrent(operation), try await client.weightSyncScope().map(Scope.init) == localScope,
                  isCurrent(operation) else { return }
            var journal: Journal
            if let previous {
                journal = previous
            } else {
                let now = Date()
                let start = Calendar.current.date(byAdding: .day, value: -14, to: now) ?? now
                journal = Journal(sourceID: UUID().uuidString.lowercased(),
                                  scope: localScope, from: start)
            }
            journal.phase = .enabling
            journal.settings = nil
            journal.batch = nil
            try persist(journal)
            present(journal)
        } catch {
            guard isCurrent(operation) else { return }
            message = "Не удалось подготовить синхронизацию веса."
        }
    }

    func disable() async {
        guard canDisable, !sessionChanging, !isBusy else { return }
        let operation = beginAction()
        defer { finishAction(operation) }
        storeMarker(.disable)
        setObservation(active: false)
        isEnabled = false
        canEnable = false
        canDisable = false
        message = "Отправка остановлена. Ожидаю подтверждения выключения."
        do {
            guard var journal = try Journal.load(), journal.phase.canDisable else { return }
            journal.phase = .disabling
            journal.settings = nil
            journal.batch = nil
            try persist(journal)
            present(journal)
        } catch {
            // The cleared marker still fences transmission until the journal becomes writable.
            message = "Отправка остановлена. Сохраню выключение после разблокировки."
        }
    }

    private func beginAction() -> Int {
        invalidateWork()
        isBusy = true
        message = nil
        return generation
    }

    private func finishAction(_ operation: Int) {
        guard generation == operation else { return }
        isBusy = false
        requestWork()
    }

    private func invalidateWork() {
        generation += 1
        worker?.cancel()
        worker = nil
        needsWork = false
    }

    private func isCurrent(_ operation: Int) -> Bool {
        generation == operation && !sessionChanging && !Task.isCancelled
    }

    private func requestWork() {
        guard !sessionChanging else {
            finishBackgroundTask()
            return
        }
        needsWork = true
        guard !isBusy, worker == nil else { return }
        let operation = generation
        worker = Task {
            while needsWork, isCurrent(operation) {
                needsWork = false
                await reconcile(operation)
            }
            guard generation == operation else { return }
            worker = nil
            finishBackgroundTask()
        }
    }

    private func resumeAfterAvailabilityChange() {
        if marker != nil { beginBackgroundTask() }
        requestWork()
    }

    private func reconcile(_ operation: Int) async {
        guard UIApplication.shared.isProtectedDataAvailable || fixture != nil else { return }
        guard let client = clientProvider?(),
              let scope = try? await client.weightSyncScope(),
              acceptsFixtureScope(scope),
              isCurrent(operation) else {
            if isCurrent(operation) {
                clearPresentation()
            }
            return
        }

        do {
            guard var journal = try Journal.load() else {
                setObservation(active: false)
                clearPresentation()
                canEnable = healthIsAvailable
                return
            }
            guard journal.scope == Scope(scope) else {
                setObservation(active: false)
                clearPresentation()
                message = "На этом iPhone синхронизация настроена для другого аккаунта."
                return
            }
            if journal.phase.canDisable, marker == .disable {
                journal.phase = .disabling
                journal.settings = nil
                journal.batch = nil
                try persist(journal)
            }
            present(journal)

            if journal.phase == .enabling || journal.phase == .disabling {
                guard try await syncSettings(&journal, using: client, scope: scope, operation: operation) else { return }
            }
            guard journal.phase == .enabled, isCurrent(operation) else { return }
            setObservation(active: true)
            if journal.batch == nil {
                guard try await verifyRemote(&journal, using: client, scope: scope, operation: operation) else { return }
            }
            try await drain(&journal, using: client, scope: scope, operation: operation)
        } catch {
            guard isCurrent(operation) else { return }
            message = "Синхронизация отложена. Повторю, когда данные станут доступны."
        }
    }

    private func syncSettings(
        _ journal: inout Journal, using client: HistoryClient, scope: WeightSyncScope, operation: Int
    ) async throws -> Bool {
        let enabling = journal.phase == .enabling
        // A conflict can invalidate a disable prepared before an in-flight enable arrived.
        // Only a new read of this account can authorize a replacement disable.
        for _ in 0..<2 {
            if journal.settings == nil {
                let result = try await client.readWeightSync(scope: scope)
                guard isCurrent(operation) else { return false }
                guard result.status == .ready, let remote = result.state else {
                    message = retryMessage(result.status)
                    return false
                }
                if let remoteSource = remote.sourceID, remoteSource != journal.sourceID {
                    journal.phase = enabling ? .blocked : .disabled
                    try persist(journal)
                    setObservation(active: false)
                    present(journal)
                    message = enabling ? "У аккаунта уже выбран другой источник веса." : "Отправка с этого iPhone выключена."
                    return false
                }
                journal.settings = Settings(revision: remote.revision)
                try persist(journal)
            }
            guard let settings = journal.settings else { return false }
            let result = try await client.setWeightSync(
                scope: scope,
                sourceID: enabling ? journal.sourceID : nil,
                enabled: enabling,
                baseRevision: settings.revision
            )
            guard isCurrent(operation) else { return false }
            if result.status == .conflict {
                journal.settings = nil
                if enabling { journal.phase = .blocked }
                try persist(journal)
                present(journal)
                if enabling {
                    setObservation(active: false)
                    message = "Настройка изменилась. Включите импорт ещё раз."
                    return false
                }
                continue
            }
            guard result.status == .ready, let remote = result.state else {
                message = retryMessage(result.status)
                return false
            }
            journal.settings = nil
            journal.phase = enabling ? .enabled : .disabled
            journal.revision = remote.revision
            journal.lastSyncedAt = Self.parseDate(remote.lastSyncedAt)
            try persist(journal)
            present(journal)
            if !enabling { setObservation(active: false) }
            return true
        }
        message = "Ожидаю подтверждения выключения."
        return false
    }

    private func verifyRemote(
        _ journal: inout Journal, using client: HistoryClient, scope: WeightSyncScope, operation: Int
    ) async throws -> Bool {
        let result = try await client.readWeightSync(scope: scope)
        guard isCurrent(operation) else { return false }
        guard result.status == .ready, let remote = result.state else {
            message = retryMessage(result.status)
            return false
        }
        if remote.enabled, remote.sourceID == journal.sourceID, remote.revision == journal.revision {
            return true
        }
        journal.phase = remote.enabled ? .blocked : .disabled
        try persist(journal)
        setObservation(active: false)
        present(journal)
        return false
    }

    private func drain(
        _ journal: inout Journal, using client: HistoryClient, scope: WeightSyncScope, operation: Int
    ) async throws {
        // Bound each pass so a background wake can finish; the confirmed cursor is durable.
        for _ in 0..<4 {
            guard isCurrent(operation) else { return }
            if journal.batch == nil {
                let changes = try await anchoredChanges(since: journal.from, anchorData: journal.anchor)
                guard isCurrent(operation) else { return }
                guard changes.didReadChanges else { return }
                let deletions = changes.deletions.filter { journal.knownIDs.contains($0) }
                if changes.upserts.isEmpty, deletions.isEmpty {
                    // This page contained no transferable records, for example a deletion that
                    // this installation never imported. It does not update the server timestamp.
                    journal.anchor = changes.anchor
                    try persist(journal)
                    continue
                }
                journal.knownIDs.formUnion(changes.upserts.map(\.id))
                journal.batch = Batch(
                    revision: journal.revision, anchor: changes.anchor,
                    upserts: changes.upserts, deletions: deletions
                )
                try persist(journal)
            }
            guard let batch = journal.batch else { return }
            let result = try await client.applyWeightSync(
                scope: scope, sourceID: journal.sourceID, baseRevision: batch.revision,
                upserts: batch.upserts.map(\.remote), deletes: batch.deletions
            )
            guard isCurrent(operation) else { return }
            if result.status == .conflict || result.status == .invalidRequest {
                journal.phase = .blocked
                try persist(journal)
                setObservation(active: false)
                present(journal)
                message = "Синхронизация приостановлена. Проверьте настройку и включите её снова."
                return
            }
            guard result.status == .ready, let remote = result.state else {
                message = retryMessage(result.status)
                return
            }
            journal.anchor = batch.anchor
            journal.batch = nil
            journal.revision = remote.revision
            journal.lastSyncedAt = Self.parseDate(remote.lastSyncedAt)
            journal.knownIDs.subtract(batch.deletions)
            try persist(journal)
            present(journal)
        }
        if UIApplication.shared.applicationState == .active { needsWork = true }
    }

    private func present(_ journal: Journal) {
        isEnabled = journal.phase.isImportRequested
        canEnable = healthIsAvailable && journal.phase != .disabling && !isEnabled
        canDisable = journal.phase.canDisable
        lastSyncedAt = journal.lastSyncedAt
        switch journal.phase {
        case .enabling: message = "Подключаю синхронизацию…"
        case .disabling: message = "Отправка остановлена. Ожидаю подтверждения выключения."
        case .blocked: message = "Синхронизация приостановлена. Включите её снова."
        case .enabled: message = deliveryUnavailable ? "Фоновая доставка Apple Health пока недоступна." : nil
        case .disabled: message = nil
        }
    }

    private func clearPresentation() {
        isEnabled = false
        canEnable = false
        canDisable = false
        lastSyncedAt = nil
        message = nil
    }

    private func retryMessage(_ status: WeightSyncStatus) -> String {
        switch status {
        case .authRequired, .staleScope:
            "Войдите в тот же аккаунт, чтобы продолжить синхронизацию."
        case .unavailable:
            "Сервер пока не поддерживает синхронизацию веса."
        default:
            "Синхронизация отложена. Повторю при следующем подключении."
        }
    }

    private var healthIsAvailable: Bool {
        fixture != nil || (!fixtureRequested && HKHealthStore.isHealthDataAvailable())
    }

    private var fixtureRequested: Bool {
        #if targetEnvironment(simulator)
        ProcessInfo.processInfo.environment["LATELY_IOS_WEIGHT_SYNC_FIXTURE"] != nil
        #else
        false
        #endif
    }

    private var fixture: String? {
        #if targetEnvironment(simulator)
        switch PlatformStorage.weightSyncFixture {
        case "sample": "sample"
        case "deleted": "deleted"
        default: nil
        }
        #else
        nil
        #endif
    }

    private func acceptsFixtureScope(_ scope: WeightSyncScope) -> Bool {
        #if targetEnvironment(simulator)
        !fixtureRequested || (fixture != nil && PlatformStorage.weightSyncFixtureOrigin == scope.origin)
        #else
        true
        #endif
    }

    private var markerKey: String {
        let raw = ProcessInfo.processInfo.environment["LATELY_IOS_DEMO_NAMESPACE"]
        let namespace = raw.flatMap(UUID.init(uuidString:))?.uuidString ?? "current"
        return "WeightSyncObservation.\(namespace)"
    }

    private var marker: Marker? {
        UserDefaults.standard.string(forKey: markerKey).flatMap(Marker.init(rawValue:))
    }

    private func storeMarker(_ marker: Marker?) {
        UserDefaults.standard.set(marker?.rawValue, forKey: markerKey)
    }

    private func persist(_ journal: Journal) throws {
        if journal.phase.isImportRequested {
            // Restore the observer at process launch even before protected files can be read.
            storeMarker(.observe)
        }
        try journal.save()
        if !journal.phase.isImportRequested {
            storeMarker(journal.phase == .disabling ? .disable : nil)
        }
    }

    private func setObservation(active: Bool) {
        guard !fixtureRequested, HKHealthStore.isHealthDataAvailable() else { return }
        if active, healthObserver == nil {
            let query = HKObserverQuery(sampleType: weightType, predicate: nil) { [weak self] _, completion, error in
                Task { @MainActor in
                    defer { completion() }
                    guard let self, error == nil else { return }
                    // A wake always rescans from the durable anchor. Acknowledgment is safe
                    // even if the device is locked, since no unconfirmed cursor has advanced.
                    self.beginBackgroundTask()
                    self.requestWork()
                }
            }
            healthStore.execute(query)
            healthObserver = query
        } else if !active, let query = healthObserver {
            healthStore.stop(query)
            healthObserver = nil
        }
        #if !targetEnvironment(simulator)
        if !active, !wantsDelivery, deliveryEnabled == nil, marker != .disable { return }
        wantsDelivery = active
        updateDelivery()
        #endif
    }

    private func updateDelivery() {
        guard deliveryTask == nil, wantsDelivery != deliveryEnabled else { return }
        deliveryTask = Task {
            defer { deliveryTask = nil }
            while wantsDelivery != deliveryEnabled {
                let requested = wantsDelivery
                do {
                    if requested {
                        try await healthStore.enableBackgroundDelivery(for: weightType, frequency: .immediate)
                    } else {
                        try await healthStore.disableBackgroundDelivery(for: weightType)
                    }
                    deliveryEnabled = requested
                    deliveryUnavailable = false
                } catch {
                    if requested && isEnabled {
                        deliveryUnavailable = true
                        message = "Фоновая доставка Apple Health пока недоступна."
                    }
                    if wantsDelivery == requested { return }
                }
            }
        }
    }

    private func beginBackgroundTask() {
        guard backgroundTask == .invalid, UIApplication.shared.applicationState != .active else { return }
        backgroundTask = UIApplication.shared.beginBackgroundTask(withName: "Sync weight") { [weak self] in
            Task { @MainActor in
                if self?.worker != nil { self?.invalidateWork() }
                self?.finishBackgroundTask()
            }
        }
    }

    private func finishBackgroundTask() {
        guard backgroundTask != .invalid else { return }
        let task = backgroundTask
        backgroundTask = .invalid
        UIApplication.shared.endBackgroundTask(task)
    }

    private func anchoredChanges(since start: Date, anchorData: Data?) async throws -> Changes {
        #if targetEnvironment(simulator)
        if let fixture { return fixtureChanges(fixture, anchorData: anchorData) }
        guard !fixtureRequested else { throw SyncError.invalidFixture }
        #endif
        let anchor: HKQueryAnchor?
        if let anchorData {
            guard let saved = try NSKeyedUnarchiver.unarchivedObject(ofClass: HKQueryAnchor.self, from: anchorData) else {
                throw SyncError.invalidAnchor
            }
            anchor = saved
        } else {
            anchor = nil
        }
        let predicate = HKQuery.predicateForSamples(withStart: start, end: nil, options: .strictStartDate)
        let descriptor = HKAnchoredObjectQueryDescriptor(
            predicates: [.quantitySample(type: weightType, predicate: predicate)], anchor: anchor, limit: 50
        )
        let result = try await descriptor.result(for: healthStore)
        let next = try NSKeyedArchiver.archivedData(withRootObject: result.newAnchor, requiringSecureCoding: true)
        let deleted = Set(result.deletedObjects.map { $0.uuid.uuidString.lowercased() })
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        var readings: [String: Sample] = [:]
        for item in result.addedSamples {
            let id = item.uuid.uuidString.lowercased()
            let kilograms = item.quantity.doubleValue(for: .gramUnit(with: .kilo))
            guard !deleted.contains(id), kilograms.isFinite, kilograms > 0 else { continue }
            readings[id] = Sample(id: id, measuredAt: formatter.string(from: item.startDate), kilograms: kilograms)
        }
        return Changes(anchor: next, upserts: readings.values.sorted { $0.id < $1.id },
                       deletions: deleted.sorted(),
                       didReadChanges: !result.addedSamples.isEmpty || !result.deletedObjects.isEmpty)
    }

    #if targetEnvironment(simulator)
    private func fixtureChanges(_ fixture: String, anchorData: Data?) -> Changes {
        let id = "4ab81d0a-5e3a-40c8-8ba2-aa9e98cadabf"
        if fixture == "sample", anchorData == nil {
            let sample = Sample(id: id, measuredAt: ISO8601DateFormatter().string(from: .now.addingTimeInterval(-3600)),
                                kilograms: 71.25)
            return Changes(anchor: Data([1]), upserts: [sample], deletions: [], didReadChanges: true)
        }
        if fixture == "deleted", anchorData == Data([1]) {
            return Changes(anchor: Data([2]), upserts: [], deletions: [id], didReadChanges: true)
        }
        return Changes(anchor: anchorData ?? Data(), upserts: [], deletions: [], didReadChanges: false)
    }
    #endif

    private static func parseDate(_ text: String?) -> Date? {
        guard let text else { return nil }
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let date = formatter.date(from: text) { return date }
        formatter.formatOptions = [.withInternetDateTime]
        return formatter.date(from: text)
    }
}

private extension WeightBackgroundSync {
    enum SyncError: Error { case invalidAnchor, invalidFixture }
    enum Marker: String { case observe, disable }

    struct Scope: Codable, Equatable {
        let origin: String
        let accountID: String

        init(_ scope: WeightSyncScope) {
            origin = scope.origin
            accountID = scope.accountID
        }
    }

    enum Phase: String, Codable {
        case enabling, enabled, disabling, disabled, blocked

        var isImportRequested: Bool { self == .enabling || self == .enabled }
        var canDisable: Bool { isImportRequested || self == .blocked }
    }

    struct Settings: Codable {
        let revision: Int64
    }

    struct Sample: Codable {
        let id: String
        let measuredAt: String
        let kilograms: Double

        var remote: AccountWeightSample {
            AccountWeightSample(id: id, measuredAt: measuredAt, kilograms: kilograms)
        }
    }

    struct Batch: Codable {
        let revision: Int64
        let anchor: Data
        let upserts: [Sample]
        let deletions: [String]
    }

    struct Changes {
        let anchor: Data
        let upserts: [Sample]
        let deletions: [String]
        let didReadChanges: Bool
    }

    struct Journal: Codable {
        let sourceID: String
        let scope: Scope
        let from: Date
        var phase: Phase = .enabling
        var revision: Int64 = 0
        var anchor: Data?
        var settings: Settings?
        var batch: Batch?
        var knownIDs: Set<String> = []
        var lastSyncedAt: Date?

        @MainActor private static func url() throws -> URL {
            try PlatformStorage.weightSyncDirectory().appendingPathComponent("weight-sync.json")
        }

        @MainActor static func load() throws -> Journal? {
            do {
                return try JSONDecoder().decode(Self.self, from: Data(contentsOf: url()))
            } catch let error as CocoaError where error.code == .fileReadNoSuchFile {
                return nil
            }
        }

        @MainActor func save() throws {
            try JSONEncoder().encode(self).write(to: Self.url(), options: [.atomic, .completeFileProtection])
        }
    }
}
#endif
