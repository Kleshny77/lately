#if DEBUG
import HistoryCore
import Observation
import SwiftUI

@MainActor
@Observable
final class WellbeingDemo {
    private enum SavePhase {
        case editing
        case preparing
        case sending(WellbeingEntryCommand)
        case unconfirmed(WellbeingEntryCommand)
    }

    static var calendar: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = .autoupdatingCurrent
        return calendar
    }

    private let client: HistoryClient?
    private var readTask: Task<Void, Never>?
    private var writeTask: Task<Void, Never>?
    private var generation = 0
    private var phase: SavePhase = .editing
    private var entries: [WellbeingEntry] = []
    private var confirmed: [WellbeingEntry] = []
    private(set) var isPresented = false
    private(set) var needsSignIn = false
    private(set) var date: Date
    private(set) var mood: Int?
    private(set) var energy: Int?
    private(set) var loaded = false
    private(set) var reading = false
    private(set) var nextAfter: String?
    private(set) var readMessage: String?
    private(set) var saveMessage: String?
    private(set) var saved = false

    init(client: HistoryClient?) {
        self.client = client
        date = Self.initialDate()
    }

    var visibleEntries: [WellbeingEntry] { entries + confirmed }
    var canEdit: Bool {
        if case .editing = phase { return isPresented && !needsSignIn }
        return false
    }
    var canSave: Bool { canEdit && !reading && (mood != nil || energy != nil) }
    var isSaving: Bool {
        switch phase {
        case .preparing, .sending: true
        default: false
        }
    }
    var isUnconfirmed: Bool {
        if case .unconfirmed = phase { return true }
        return false
    }

    func open() {
        guard !isPresented, !needsSignIn else { return }
        isPresented = true
        load()
    }

    func close() {
        invalidateRequests()
        clearRead()
        saved = false
        saveMessage = nil
        switch phase {
        case let .sending(command):
            // The server might have committed before the screen closed.
            phase = .unconfirmed(command)
        case .unconfirmed:
            break
        case .editing, .preparing:
            clearDraft()
        }
        isPresented = false
    }

    func resetSession() {
        close()
        clearDraft()
        date = Self.initialDate()
    }

    func requireSignIn() {
        let wasPresented = isPresented
        resetSession()
        needsSignIn = true
        isPresented = wasPresented
    }

    func didSignIn() {
        needsSignIn = false
    }

    func selectDate(_ newDate: Date) {
        let day = Self.calendar.startOfDay(for: newDate)
        guard canEdit, day != date, day <= Self.calendar.startOfDay(for: .now) else { return }
        invalidateRequests()
        clearRead()
        clearDraft()
        date = day
        load()
    }

    func moveDate(by days: Int) {
        if let day = Self.calendar.date(byAdding: .day, value: days, to: date) {
            selectDate(day)
        }
    }

    func selectRating(_ value: Int?, forMood: Bool) {
        guard canEdit else { return }
        if forMood {
            mood = value
        } else {
            energy = value
        }
        saved = false
        saveMessage = nil
    }

    func load() {
        let requestGeneration = generation
        guard isCurrent(requestGeneration), !reading, !isSaving,
              !loaded || nextAfter != nil else { return }
        guard let client else {
            readMessage = "Не удалось открыть хранилище."
            return
        }

        reading = true
        readMessage = nil
        let day = Self.serverDay(date)
        let after = nextAfter
        readTask = Task {
            defer {
                if isCurrent(requestGeneration) {
                    reading = false
                    readTask = nil
                }
            }
            let result = try? await client.wellbeingDay(date: day, after: after, limit: 20)
            guard isCurrent(requestGeneration) else { return }
            switch result {
            case let result as WellbeingDayResult.Loaded:
                let existingIDs = Set(entries.map(\.id))
                let page = result.page
                guard page.entries.allSatisfy({ !existingIDs.contains($0.id) }) else {
                    readMessage = "Не удалось загрузить отметки."
                    return
                }
                entries.append(contentsOf: page.entries)
                let pageIDs = Set(page.entries.map(\.id))
                confirmed.removeAll { pageIDs.contains($0.id) }
                nextAfter = page.nextAfter
                loaded = true
            case is WellbeingDayResult.AuthRequired:
                requireSignIn()
            case is WellbeingDayResult.Offline:
                readMessage = "Отметки недоступны без связи с сервером."
            default:
                readMessage = "Не удалось загрузить отметки."
            }
        }
    }

    func save() {
        let requestGeneration = generation
        guard canSave, let client else { return }
        let day = Self.serverDay(date)
        let id = UUID().uuidString.lowercased()
        let mood = mood.map { KotlinInt(value: Int32($0)) }
        let energy = energy.map { KotlinInt(value: Int32($0)) }
        phase = .preparing
        saved = false
        saveMessage = nil
        writeTask = Task {
            let result = try? await client.prepareWellbeingEntry(date: day, entryId: id, mood: mood, energy: energy)
            guard isCurrent(requestGeneration) else { return }
            switch result {
            case let result as WellbeingEntryPreparationResult.Ready:
                await send(result.command, using: client, generation: requestGeneration)
            case is WellbeingEntryPreparationResult.AuthRequired:
                requireSignIn()
            case is WellbeingEntryPreparationResult.InvalidRequest:
                finishWithError("Проверьте оценки и дату.")
            default:
                finishWithError("Не удалось подготовить отметку.")
            }
        }
    }

    func retry() {
        let requestGeneration = generation
        guard isCurrent(requestGeneration), !reading, let client,
              case let .unconfirmed(command) = phase else { return }
        phase = .sending(command)
        writeTask = Task {
            guard isCurrent(requestGeneration) else { return }
            await send(command, using: client, generation: requestGeneration)
        }
    }

    private func send(_ command: WellbeingEntryCommand, using client: HistoryClient, generation requestGeneration: Int) async {
        phase = .sending(command)
        let result = try? await client.sendWellbeingEntry(command: command)
        guard isCurrent(requestGeneration) else { return }
        writeTask = nil
        switch result {
        case let result as WellbeingEntryWriteResult.Accepted:
            let item = result.entry
            if !visibleEntries.contains(where: { $0.id == item.id }) {
                // Later pages still belong before a newly accepted entry.
                confirmed.append(item)
            }
            clearDraft()
            saved = true
        case is WellbeingEntryWriteResult.AuthRequired, is WellbeingEntryWriteResult.StaleCommand:
            requireSignIn()
        case is WellbeingEntryWriteResult.InvalidRequest:
            finishWithError("Проверьте оценки и дату.")
        case is WellbeingEntryWriteResult.IdReused:
            finishWithError("Не удалось начать отдельную отметку. Попробуйте сохранить ещё раз.")
        default:
            phase = .unconfirmed(command)
        }
    }

    private func finishWithError(_ message: String) {
        writeTask = nil
        phase = .editing
        saveMessage = message
    }

    private func isCurrent(_ requestGeneration: Int) -> Bool {
        generation == requestGeneration && isPresented && !needsSignIn && !Task.isCancelled
    }

    private func invalidateRequests() {
        generation += 1
        readTask?.cancel()
        readTask = nil
        writeTask?.cancel()
        writeTask = nil
    }

    private func clearRead() {
        entries = []
        confirmed = []
        loaded = false
        reading = false
        nextAfter = nil
        readMessage = nil
    }

    private func clearDraft() {
        phase = .editing
        mood = nil
        energy = nil
        saved = false
        saveMessage = nil
    }

    private static func initialDate() -> Date {
        #if targetEnvironment(simulator)
        if let override = PlatformStorage.wellbeingDateOverride {
            let parts = override.split(separator: "-").compactMap { Int($0) }
            if parts.count == 3,
               let day = calendar.date(from: DateComponents(year: parts[0], month: parts[1], day: parts[2])),
               serverDay(day) == override {
                return calendar.startOfDay(for: day)
            }
        }
        #endif
        return calendar.startOfDay(for: .now)
    }

    private static func serverDay(_ date: Date) -> String {
        let parts = calendar.dateComponents([.year, .month, .day], from: date)
        return String(format: "%04d-%02d-%02d", parts.year ?? 0, parts.month ?? 0, parts.day ?? 0)
    }
}

struct WellbeingDemoScreen: View {
    let presenter: HistoryPresenter

    private var demo: WellbeingDemo { presenter.wellbeing }

    var body: some View {
        NavigationStack {
            Group {
                if demo.needsSignIn {
                    ContentUnavailableView("Войдите снова, чтобы открыть самочувствие", systemImage: "lock")
                } else if demo.isPresented {
                    Form {
                        Section { datePicker }
                        Section("Новая отметка") {
                            rating("Настроение", value: demo.mood, field: "mood") { demo.selectRating($0, forMood: true) }
                            rating("Энергия", value: demo.energy, field: "energy") { demo.selectRating($0, forMood: false) }
                            saveControls
                        }
                        Section("Отметки") { entries }
                    }
                }
            }
            .environment(\.calendar, WellbeingDemo.calendar)
            .navigationTitle("Самочувствие")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Готово") { demo.close() }.accessibilityIdentifier("wellbeing.close")
                }
                ToolbarItem(placement: .topBarTrailing) {
                    Button("Выйти", role: .destructive) { Task { await presenter.signOut() } }
                        .accessibilityIdentifier("wellbeing.signOut")
                }
            }
        }
    }

    private var datePicker: some View {
        HStack {
            Button("Предыдущий день", systemImage: "chevron.left") { demo.moveDate(by: -1) }
                .labelStyle(.iconOnly)
                .buttonStyle(.borderless)
                .accessibilityIdentifier("wellbeing.previousDay")
            DatePicker(
                "Дата", selection: Binding(get: { demo.date }, set: demo.selectDate),
                in: ...WellbeingDemo.calendar.startOfDay(for: .now), displayedComponents: .date
            )
            .datePickerStyle(.compact)
            .labelsHidden()
            .accessibilityIdentifier("wellbeing.date")
            Button("Следующий день", systemImage: "chevron.right") { demo.moveDate(by: 1) }
                .labelStyle(.iconOnly)
                .buttonStyle(.borderless)
                .accessibilityIdentifier("wellbeing.nextDay")
                .disabled(WellbeingDemo.calendar.isDateInToday(demo.date))
        }
        .disabled(!demo.canEdit)
    }

    private func rating(_ title: String, value: Int?, field: String, set: @escaping (Int?) -> Void) -> some View {
        Menu {
            if value != nil {
                Button("Сбросить") { set(nil) }
                    .accessibilityIdentifier("wellbeing.\(field).clear")
            }
            ForEach(1...10, id: \.self) { score in
                Button(score.formatted()) { set(score) }
                    .accessibilityIdentifier("wellbeing.\(field).\(score)")
            }
        } label: {
            LabeledContent(title, value: value?.formatted() ?? "Не выбрано")
        }
        .accessibilityIdentifier("wellbeing.\(field)")
        .disabled(!demo.canEdit)
    }

    @ViewBuilder
    private var saveControls: some View {
        if demo.isUnconfirmed {
            Text("Сервер не подтвердил сохранение.")
                .accessibilityIdentifier("wellbeing.unconfirmed")
            Button("Повторить сохранение") { demo.retry() }
                .accessibilityIdentifier("wellbeing.retry")
                .disabled(demo.reading)
        } else {
            Button("Сохранить") { demo.save() }
                .disabled(!demo.canSave)
                .accessibilityIdentifier("wellbeing.save")
        }
        if demo.isSaving {
            ProgressView("Сохраняю отметку")
                .accessibilityIdentifier("wellbeing.saving")
        }
        if demo.saved {
            Label("Отметка сохранена", systemImage: "checkmark")
                .accessibilityIdentifier("wellbeing.saved")
        }
        if let message = demo.saveMessage {
            Text(message).foregroundStyle(.secondary)
        }
    }

    @ViewBuilder
    private var entries: some View {
        let entries = demo.visibleEntries
        ForEach(entries, id: \.id) { entry in
            VStack(alignment: .leading, spacing: 4) {
                if let mood = entry.mood {
                    Text("Настроение: \(mood.intValue.formatted())")
                }
                if let energy = entry.energy {
                    Text("Энергия: \(energy.intValue.formatted())")
                }
            }
            .accessibilityElement(children: .combine)
            .accessibilityIdentifier("wellbeing.entry.\(entry.id)")
        }
        if demo.reading {
            ProgressView("Загружаю отметки")
                .accessibilityIdentifier("wellbeing.loading")
        } else if let message = demo.readMessage {
            Text(message).foregroundStyle(.secondary)
            Button("Повторить загрузку") { demo.load() }
                .accessibilityIdentifier("wellbeing.reload")
        } else if demo.nextAfter != nil {
            Button("Показать ещё") { demo.load() }
                .disabled(demo.isSaving)
                .accessibilityIdentifier("wellbeing.more")
        } else if demo.loaded && entries.isEmpty {
            Text("За этот день отметок нет")
                .foregroundStyle(.secondary)
                .accessibilityIdentifier("wellbeing.empty")
        }
    }
}
#endif
