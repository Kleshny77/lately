#if DEBUG
import HealthKit
import Observation
import SwiftUI

struct WeightMeasurement: Identifiable {
    let id: UUID
    let date: Date
    let kilograms: Double

    fileprivate init(_ sample: HKQuantitySample) {
        id = sample.uuid
        date = sample.startDate
        kilograms = sample.quantity.doubleValue(for: .gramUnit(with: .kilo))
    }
}

struct WeightSnapshot {
    let latest: WeightMeasurement?
    let history: [WeightMeasurement]
}

@MainActor
private struct HealthKitWeightReader {
    private let store = HKHealthStore()
    private let bodyMass = HKQuantityType(.bodyMass)

    func requestReadAccess() async throws {
        try await store.requestAuthorization(toShare: [], read: [bodyMass])
    }

    func snapshot(at date: Date) async throws -> WeightSnapshot {
        var calendar = Calendar(identifier: .iso8601)
        calendar.timeZone = .autoupdatingCurrent
        guard let currentWeek = calendar.dateInterval(of: .weekOfYear, for: date),
              let start = calendar.date(byAdding: .weekOfYear, value: -1, to: currentWeek.start) else {
            throw ReadError.invalidCalendarRange
        }

        // A sample dated in the future must not become the latest measurement.
        let period = HKQuery.predicateForSamples(
            withStart: start, end: date, options: .strictStartDate
        )
        let history = try await samples(matching: period).map(WeightMeasurement.init).sorted { left, right in
            if left.date == right.date {
                return left.id.uuidString < right.id.uuidString
            }
            return left.date > right.date
        }
        if let latest = history.first {
            return WeightSnapshot(latest: latest, history: history)
        }

        try Task.checkCancellation()
        let previous = HKQuery.predicateForSamples(withStart: nil, end: start, options: .strictStartDate)
        let latest = try await samples(matching: previous, limit: 1).first.map(WeightMeasurement.init)
        return WeightSnapshot(latest: latest, history: [])
    }

    private func samples(matching predicate: NSPredicate?, limit: Int? = nil) async throws -> [HKQuantitySample] {
        let query = HKSampleQueryDescriptor(
            predicates: [.quantitySample(type: bodyMass, predicate: predicate)],
            sortDescriptors: [SortDescriptor(\.startDate, order: .reverse)],
            limit: limit
        )
        return try await query.result(for: store)
    }

    private enum ReadError: Error {
        case invalidCalendarRange
    }
}

@MainActor
@Observable
final class WeightDemo {
    enum State {
        case loading
        case unavailable
        case loaded(WeightSnapshot)
        case failed
    }

    private let reader = HKHealthStore.isHealthDataAvailable() ? HealthKitWeightReader() : nil
    @ObservationIgnored private var readTask: Task<Void, Never>?
    @ObservationIgnored private var generation = 0
    @ObservationIgnored private var requestingAccess = false
    private(set) var isPresented = false
    private(set) var state: State = .loading

    func open() {
        guard !isPresented else { return }
        isPresented = true
        refresh(requestingAccess: true)
    }

    func refresh() {
        refresh(requestingAccess: false)
    }

    func close() {
        invalidateRead()
        isPresented = false
        state = .loading
    }

    private func refresh(requestingAccess: Bool) {
        guard isPresented, !self.requestingAccess else { return }
        guard let reader else {
            state = .unavailable
            return
        }

        invalidateRead()
        let requestGeneration = generation
        self.requestingAccess = requestingAccess
        state = .loading
        readTask = Task {
            defer {
                if isCurrent(requestGeneration) {
                    self.requestingAccess = false
                    readTask = nil
                }
            }
            do {
                if requestingAccess {
                    try await reader.requestReadAccess()
                    guard isCurrent(requestGeneration) else { return }
                    self.requestingAccess = false
                }
                let snapshot = try await reader.snapshot(at: .now)
                guard isCurrent(requestGeneration) else { return }
                state = .loaded(snapshot)
            } catch {
                guard isCurrent(requestGeneration) else { return }
                state = .failed
            }
        }
    }

    private func invalidateRead() {
        generation += 1
        readTask?.cancel()
        readTask = nil
        requestingAccess = false
    }

    private func isCurrent(_ requestGeneration: Int) -> Bool {
        generation == requestGeneration && isPresented && !Task.isCancelled
    }
}

struct WeightDemoScreen: View {
    let presenter: HistoryPresenter
    @Environment(\.scenePhase) private var scenePhase

    private var demo: WeightDemo { presenter.weight }

    var body: some View {
        NavigationStack {
            Group {
                if demo.isPresented {
                    content
                }
            }
            .navigationTitle("Вес")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Готово") { demo.close() }
                        .accessibilityIdentifier("weight.close")
                }
                ToolbarItem(placement: .topBarTrailing) {
                    Button("Выйти", role: .destructive) { Task { await presenter.signOut() } }
                        .accessibilityIdentifier("weight.signOut")
                        .disabled(presenter.isBusy)
                }
            }
        }
        .onChange(of: scenePhase) { _, phase in
            if phase == .active { demo.refresh() }
        }
    }

    @ViewBuilder
    private var content: some View {
        switch demo.state {
        case .loading:
            ProgressView("Загружаю замеры")
                .accessibilityIdentifier("weight.loading")
        case .unavailable:
            ContentUnavailableView {
                Label("Здоровье недоступно", systemImage: "heart.slash")
                    .accessibilityIdentifier("weight.unavailable")
            }
        case .failed:
            ContentUnavailableView {
                Label("Не удалось прочитать замеры", systemImage: "exclamationmark.triangle")
                    .accessibilityIdentifier("weight.error")
            }
        case let .loaded(snapshot):
            if let latest = snapshot.latest {
                measurements(latest: latest, history: snapshot.history)
            } else {
                ContentUnavailableView {
                    Label("Нет замеров", systemImage: "scalemass")
                        .accessibilityIdentifier("weight.empty")
                }
            }
        }
    }

    private func measurements(latest: WeightMeasurement, history: [WeightMeasurement]) -> some View {
        List {
            Section("Последний замер") {
                VStack(alignment: .leading, spacing: 4) {
                    Text(formattedWeight(latest))
                        .font(.title2)
                        .accessibilityIdentifier("weight.latest")
                    Text(formattedDate(latest))
                        .font(.subheadline)
                        .foregroundStyle(.secondary)
                        .accessibilityIdentifier("weight.latest.date")
                }
            }
            Section {
                if history.isEmpty {
                    Text("За эти две недели замеров нет")
                        .foregroundStyle(.secondary)
                        .accessibilityIdentifier("weight.history.empty")
                }
                ForEach(history) { measurement in
                    VStack(alignment: .leading, spacing: 4) {
                        Text(formattedWeight(measurement))
                        Text(formattedDate(measurement))
                            .font(.subheadline)
                            .foregroundStyle(.secondary)
                    }
                    .accessibilityElement(children: .combine)
                    .accessibilityIdentifier("weight.measurement.\(measurement.id.uuidString)")
                }
            } header: {
                Text("Текущая и предыдущая недели")
                    .accessibilityIdentifier("weight.history")
            }
        }
    }

    private func formattedWeight(_ measurement: WeightMeasurement) -> String {
        "\(measurement.kilograms.formatted(.number.precision(.fractionLength(0...3)))) кг"
    }

    private func formattedDate(_ measurement: WeightMeasurement) -> String {
        measurement.date.formatted(.dateTime.day().month(.wide).year().hour().minute())
    }
}
#endif
