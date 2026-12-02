#if DEBUG
import HealthKit
import HistoryCore
import SwiftUI

struct FoodDaySleepControls: View {
    private enum SleepState {
        case waiting
        case loading
        case unavailable
        case unsupportedHistoryAccess
        case loaded([Date])
        case failed
    }

    private enum Write: Equatable {
        case settings(timeZone: String, bedtime: String?)
        case confirm(Date)
        case revoke

        var successMessage: String {
            switch self {
            case .settings: "Настройки сохранены."
            case .confirm: "Начало основного сна сохранено."
            case .revoke: "Восстановлена запасная граница."
            }
        }
    }

    let presenter: HistoryPresenter
    let context: FoodDayContext
    @Binding var isSaving: Bool
    let reload: (String) -> Void

    @Environment(\.scenePhase) private var scenePhase
    @State private var zoneText: String
    @State private var bedtimeText: String
    @State private var sleepState: SleepState = .waiting
    @State private var searchID: UUID?
    @State private var startedSearch: UUID?
    @State private var selectedSleep: Date?
    @State private var pendingWrite: Write?
    @State private var writing = false
    @State private var presentedError: String?

    init(presenter: HistoryPresenter, context: FoodDayContext, isSaving: Binding<Bool>,
         reload: @escaping (String) -> Void) {
        self.presenter = presenter
        self.context = context
        self._isSaving = isSaving
        self.reload = reload
        self._zoneText = State(initialValue: context.settings?.timeZone ?? TimeZone.autoupdatingCurrent.identifier)
        self._bedtimeText = State(initialValue: context.settings?.bedtime ?? "")
    }

    private var timeZoneInput: String { zoneText.trimmingCharacters(in: .whitespacesAndNewlines) }
    private var bedtimeInput: String? {
        let value = bedtimeText.trimmingCharacters(in: .whitespacesAndNewlines)
        return value.isEmpty ? nil : value
    }
    private var savedTimeZone: TimeZone? { context.settings.flatMap { TimeZone(identifier: $0.timeZone) } }
    private var settingsChanged: Bool {
        context.settings?.timeZone != timeZoneInput || context.settings?.bedtime != bedtimeInput
    }
    private var reading: Bool {
        if case .loading = sleepState { return true }
        return false
    }

    var body: some View {
        Group {
            settings
            sleep
            if let presentedError {
                Text(presentedError).foregroundStyle(.secondary)
                    .accessibilityIdentifier("foodDay.writeError")
            }
        }
        .task(id: searchID) { [searchID] in await readRequestedSleep(searchID) }
        .task(id: pendingWrite) { [pendingWrite] in await writeRequestedChange(pendingWrite) }
        .onChange(of: scenePhase) { _, phase in
            // HealthKit's own permission sheet can make the scene inactive.
            if phase == .background { invalidateSleepSelection() }
        }
    }

    private var settings: some View {
        Section {
            TextField("Часовой пояс", text: $zoneText, prompt: Text("Europe/Moscow"))
                .textInputAutocapitalization(.never)
                .autocorrectionDisabled()
                .accessibilityIdentifier("foodDay.timeZone")
            TextField("Обычное засыпание", text: $bedtimeText, prompt: Text("03:00"))
                .keyboardType(.numbersAndPunctuation)
                .accessibilityIdentifier("foodDay.bedtime")
            Button("Сохранить настройки") {
                begin(.settings(timeZone: timeZoneInput, bedtime: bedtimeInput))
            }
            .disabled(!settingsChanged || timeZoneInput.isEmpty)
            .accessibilityIdentifier("foodDay.saveSettings")
        } header: {
            Text("Настройки пищевого дня")
        } footer: {
            Text("Если обычное время не указано, запасная граница – 03:00.")
        }
        .disabled(reading || isSaving)
    }

    private var sleep: some View {
        Section {
            if let startsAt = context.boundary.startsAt {
                LabeledContent("Подтверждённое начало", value: boundaryLabel(startsAt))
                    .accessibilityIdentifier("foodDay.boundary")
                Button("Отозвать границу", role: .destructive) { begin(.revoke) }
                    .disabled(reading)
                    .accessibilityIdentifier("foodDay.revokeSleep")
            }
            Button("Посмотреть сон в «Здоровье»") {
                sleepState = .loading
                selectedSleep = nil
                presentedError = nil
                searchID = UUID()
            }
            .disabled(savedTimeZone == nil || settingsChanged || reading)
            .accessibilityIdentifier("foodDay.readSleep")
            sleepChoices
        } header: {
            Text("Основной сон")
        } footer: {
            Text("В аккаунте сохраняются только выбранное начало сна, дата пищевого дня и часовой пояс.")
        }
        .disabled(isSaving)
    }

    @ViewBuilder
    private var sleepChoices: some View {
        switch sleepState {
        case .waiting:
            EmptyView()
        case .loading:
            ProgressView().accessibilityIdentifier("foodDay.sleepLoading")
        case .unavailable:
            sleepStatus("«Здоровье» недоступно на этом устройстве.")
        case .unsupportedHistoryAccess:
            sleepStatus("В этой сборке нельзя проверить глубину доступа к истории сна на этой версии iOS.")
        case .failed:
            sleepStatus("Не удалось прочитать записи сна.")
        case .loaded(let candidates):
            if candidates.isEmpty {
                sleepStatus("Для этой даты нет доступных записей о сне.")
            } else if let zone = savedTimeZone {
                Text("Выберите начало основного сна.").foregroundStyle(.secondary)
                ForEach(Array(candidates.enumerated()), id: \.element) { index, candidate in
                    Button {
                        selectedSleep = candidate
                    } label: {
                        Label(sleepLabel(candidate, in: zone),
                              systemImage: selectedSleep == candidate ? "checkmark.circle.fill" : "circle")
                    }
                    .accessibilityAddTraits(selectedSleep == candidate ? .isSelected : [])
                    .accessibilityIdentifier("foodDay.sleepCandidate.\(index)")
                }
                Button(context.boundary.startsAt == nil ? "Подтвердить начало сна" : "Исправить начало сна") {
                    if let selectedSleep { begin(.confirm(selectedSleep)) }
                }
                .disabled(selectedSleep == nil || settingsChanged)
                .accessibilityIdentifier("foodDay.confirmSleep")
            }
        }
    }

    private func sleepStatus(_ message: String) -> some View {
        Text(message).foregroundStyle(.secondary).accessibilityIdentifier("foodDay.sleepStatus")
    }

    private func readRequestedSleep(_ id: UUID?) async {
        guard !Task.isCancelled, let id, searchID == id, startedSearch != id, let zone = savedTimeZone else { return }
        startedSearch = id
        guard HKHealthStore.isHealthDataAvailable() else {
            sleepState = .unavailable
            return
        }
        do {
            let reader = HealthKitSleepReader()
            try await reader.requestReadAccess()
            try Task.checkCancellation()
            let candidates = try await reader.starts(for: context.boundary.date, in: zone)
            guard !Task.isCancelled, searchID == id else { return }
            sleepState = .loaded(candidates)
        } catch HealthKitSleepReader.ReadError.unsupportedHistoryAccess {
            guard !Task.isCancelled, searchID == id else { return }
            sleepState = .unsupportedHistoryAccess
        } catch {
            guard !Task.isCancelled, searchID == id else { return }
            sleepState = .failed
        }
    }

    private func invalidateSleepSelection() {
        searchID = nil
        selectedSleep = nil
        sleepState = .waiting
    }

    private func canConfirm(_ selected: Date) -> Bool {
        !Task.isCancelled && scenePhase == .active && selectedSleep == selected
    }

    private func selectionIsCurrent(_ selected: Date) async -> Bool {
        guard canConfirm(selected), let zone = savedTimeZone else { return false }
        do {
            let candidates = try await HealthKitSleepReader().starts(for: context.boundary.date, in: zone)
            guard canConfirm(selected) else { return false }
            if candidates.contains(selected) { return true }
            invalidateSleepSelection()
            presentedError = "Выбранное начало больше недоступно. Перечитайте записи сна."
        } catch {
            guard canConfirm(selected) else { return false }
            invalidateSleepSelection()
            presentedError = "Не удалось перепроверить сон. Прочитайте записи снова."
        }
        return false
    }

    private func begin(_ write: Write) {
        guard !isSaving else { return }
        presentedError = nil
        isSaving = true
        pendingWrite = write
    }

    private func writeRequestedChange(_ write: Write?) async {
        guard !Task.isCancelled, let write, pendingWrite == write, !writing else { return }
        writing = true
        defer {
            isSaving = false
            pendingWrite = nil
            writing = false
        }

        let result: FoodDayContextResult?
        switch write {
        case let .settings(zone, bedtime):
            result = await presenter.saveFoodDaySettings(context: context, timeZone: zone, bedtime: bedtime)
        case let .confirm(date):
            guard await selectionIsCurrent(date) else { return }
            result = await presenter.saveFoodDayBoundary(context: context, startsAt: boundaryTimestamp(date))
        case .revoke:
            result = await presenter.saveFoodDayBoundary(context: context, startsAt: nil)
        }
        guard !Task.isCancelled else { return }

        switch result {
        case is FoodDayContextResult.Loaded:
            reload(write.successMessage)
        case is FoodDayContextResult.Conflict:
            reload("Границу уже изменили. Проверьте новое значение и подтвердите снова.")
        case is FoodDayContextResult.AuthRequired, is FoodDayContextResult.StaleSession:
            reload("Проверьте текущий аккаунт перед сохранением.")
        case is FoodDayContextResult.InvalidRequest:
            presentedError = "Проверьте часовой пояс и время в формате ЧЧ:ММ."
        case is FoodDayContextResult.TimeZoneRequired:
            reload("Сначала укажите часовой пояс аккаунта.")
        case is FoodDayContextResult.BoundaryOrder:
            presentedError = "Выбранное начало пересекается с соседней границей пищевого дня."
        case is FoodDayContextResult.Offline:
            reload("Связь с сервером прервалась. Проверьте, сохранилось ли изменение.")
        default:
            reload("Сервер не подтвердил изменение. Проверьте текущую границу и настройки.")
        }
    }

    private func boundaryTimestamp(_ date: Date) -> String {
        let interval = date.timeIntervalSinceReferenceDate
        let seconds = interval.rounded(.down)
        let microseconds = Int(((interval - seconds) * 1_000_000).rounded(.up))
        let wholeDate = Date(timeIntervalSinceReferenceDate: seconds + Double(microseconds / 1_000_000))
        let fraction = String(format: "%06d", Int32(microseconds % 1_000_000))
        let formatter = ISO8601DateFormatter()
        formatter.timeZone = .gmt
        let wholeTimestamp = formatter.string(from: wholeDate)
        return "\(wholeTimestamp.dropLast()).\(fraction)Z"
    }

    private func boundaryLabel(_ raw: String) -> String {
        let formatter = ISO8601DateFormatter()
        let zone = context.boundary.timeZone.flatMap(TimeZone.init(identifier:)) ?? savedTimeZone ?? .gmt
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let date = formatter.date(from: raw) { return sleepLabel(date, in: zone) }
        formatter.formatOptions = [.withInternetDateTime]
        return formatter.date(from: raw).map { sleepLabel($0, in: zone) } ?? raw
    }

    private func sleepLabel(_ date: Date, in zone: TimeZone) -> String {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "ru_RU")
        formatter.timeZone = zone
        formatter.dateFormat = "dd.MM, HH:mm"
        return formatter.string(from: date)
    }
}

@MainActor
private struct HealthKitSleepReader {
    private struct SampleSource: Hashable {
        let bundle: String
        let device: String?
    }

    private let store = HKHealthStore()
    private let type = HKCategoryType(.sleepAnalysis)
    private let maximumSamples = 512

    func requestReadAccess() async throws {
        try ensureHistoryAccessCanBeChecked()
        try await store.requestAuthorization(toShare: [], read: [type])
    }

    func starts(for day: String, in zone: TimeZone) async throws -> [Date] {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = zone
        let parts = day.split(separator: "-").compactMap { Int($0) }
        guard parts.count == 3,
              let end = calendar.date(from: DateComponents(year: parts[0], month: parts[1], day: parts[2], hour: 12)),
              let start = calendar.date(byAdding: .day, value: -1, to: end) else {
            throw ReadError.invalidDate
        }

        try ensureHistoryAccessCanBeChecked()
        let now = Date.now
        guard start < now else { return [] }

        // Include stages touching the opening boundary so a continuous episode keeps its earlier onset.
        let queryStart = start.addingTimeInterval(-1)
        guard store.earliestPermittedSampleDate() <= queryStart else { throw ReadError.incompleteWindow }
        let window = HKQuery.predicateForSamples(withStart: queryStart, end: min(end, now), options: [])
        let query = HKSampleQueryDescriptor(
            predicates: [.categorySample(type: type, predicate: window)],
            sortDescriptors: [SortDescriptor(\.startDate)],
            limit: maximumSamples + 1
        )
        let samples = try await query.result(for: store)
        guard samples.count <= maximumSamples else { throw ReadError.incompleteWindow }

        var endsBySource: [SampleSource: Date] = [:]
        var candidates = Set<Date>()
        for sample in samples where sample.endDate <= now && sample.startDate < end && isAsleep(sample) {
            let source = SampleSource(bundle: sample.sourceRevision.source.bundleIdentifier,
                                      device: sample.device?.localIdentifier)
            if let previousEnd = endsBySource[source], sample.startDate <= previousEnd {
                endsBySource[source] = max(previousEnd, sample.endDate)
            } else {
                candidates.insert(sample.startDate)
                endsBySource[source] = sample.endDate
            }
        }
        return candidates.filter { $0 >= start && $0 < end }.sorted()
    }

    private func ensureHistoryAccessCanBeChecked() throws {
        if #available(iOS 27.0, *) {
            // SDK 26.5 lacks earliestAuthorizedSampleDate. iOS 27 can hide the start of a sleep episode.
            throw ReadError.unsupportedHistoryAccess
        }
    }

    private func isAsleep(_ sample: HKCategorySample) -> Bool {
        switch HKCategoryValueSleepAnalysis(rawValue: sample.value) {
        case .asleepUnspecified, .asleepCore, .asleepDeep, .asleepREM: true
        default: false
        }
    }

    enum ReadError: Error {
        case invalidDate
        case incompleteWindow
        case unsupportedHistoryAccess
    }
}
#endif
