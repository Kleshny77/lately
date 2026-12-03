#if DEBUG
import Foundation
import HistoryCore
import Observation
import SwiftUI

enum HabitReadIssue: Equatable {
    case offline
    case unavailable
    case failed
}

fileprivate struct HabitDemoRoute: Hashable {
    enum Destination: Hashable {
        case currentWeek
        case month(anchor: String, fromYear: Bool)
        case year(anchor: String)
        case week(anchor: String)
    }

    let habitID: String
    let destination: Destination
}

fileprivate enum HabitCreationCommand {
    case simple(SimpleHabitCreationCommand)
    case compound(CompoundHabitCreationCommand)
}

fileprivate enum HabitCreationOutcome {
    case accepted(HabitListEntry)
    case authRequired
    case invalid
    case idReused
    case unconfirmed
}

fileprivate struct HabitCreationPart: Identifiable {
    let id = UUID()
    var name = ""
}

fileprivate struct HabitCreationDraft {
    enum Phase {
        case editing
        case saving
        case unconfirmed(HabitCreationCommand)
        case invalid
        case idReused
    }

    let kind: HabitKind
    var name = ""
    var parts: [HabitCreationPart]
    var phase: Phase = .editing

    init(kind: HabitKind) {
        self.kind = kind
        parts = kind == .compound ? [HabitCreationPart(), HabitCreationPart()] : []
    }

    var canEdit: Bool {
        switch phase {
        case .saving, .unconfirmed: return false
        default: return true
        }
    }

    var canSave: Bool {
        canEdit && Self.hasText(name) && (kind != .compound || parts.count >= 2 && parts.allSatisfy { Self.hasText($0.name) })
    }

    private static func hasText(_ text: String) -> Bool {
        text.unicodeScalars.contains { !$0.properties.isWhitespace }
    }
}

fileprivate struct HabitCompletionCommand {
    let habitID: String
    let completionID: String
    let date: String
    let window: HabitCalendarWindow
    let generation: Int
}

fileprivate enum HabitMarkState {
    case saving(HabitCompletionCommand)
    case unconfirmed(HabitCompletionCommand)
    case refreshing
    case refreshFailed
    case saved
    case rejected(String)

    var isPending: Bool {
        switch self {
        case .saving, .unconfirmed, .refreshing, .refreshFailed: return true
        case .saved, .rejected: return false
        }
    }
}

fileprivate struct HabitPartCommand {
    let habitID: String
    let partID: String
    let date: String
    let window: HabitCalendarWindow
    let generation: Int
}

fileprivate enum HabitPartMarkState {
    case saving(HabitPartCommand)
    case unconfirmed(HabitPartCommand)
    case refreshing(HabitPartCommand)
    case refreshFailed(HabitPartCommand)
    case saved
    case rejected(String)

    var pendingCommand: HabitPartCommand? {
        switch self {
        case let .saving(command), let .unconfirmed(command), let .refreshing(command), let .refreshFailed(command):
            return command
        case .saved, .rejected:
            return nil
        }
    }
}

fileprivate struct HabitPartsRead {
    let date: String
    var day: HabitDayParts?
    var loading = false
    var issue: HabitReadIssue?
    var mark: HabitPartMarkState?

    var canMark: Bool {
        guard !loading, issue == nil, day?.goal != nil else { return false }
        switch mark {
        case .saving, .unconfirmed, .refreshing, .refreshFailed: return false
        default: return true
        }
    }
}

fileprivate struct HabitGoalDraft {
    enum Phase {
        case editing
        case saving
        case checking
        case needsCheck(String, confirmed: Bool)
        case rejected(String)
    }

    var date: Date
    var repetitions: String
    var phase: Phase = .editing
    private static let maximumExactJSONInteger: Int64 = 9_007_199_254_740_991

    var canEdit: Bool {
        switch phase {
        case .editing, .rejected: return true
        default: return false
        }
    }

    var timesPerDay: Int64? {
        guard let value = Int64(repetitions), (1...Self.maximumExactJSONInteger).contains(value) else { return nil }
        return value
    }
}

fileprivate enum HabitGoalFeedback {
    case saved(String)
    case observed(String, goal: String?)
}

struct HabitWeekRead {
    let habitID: String
    var window: HabitCalendarWindow?
    var days: [HabitHistoryPeriod] = []
    var loading = false
    var issue: HabitReadIssue?
    fileprivate var mark: HabitMarkState?
    fileprivate var parts: HabitPartsRead?
    fileprivate var goalDraft: HabitGoalDraft?
    fileprivate var goalFeedback: HabitGoalFeedback?

    fileprivate var canEditSimpleHabit: Bool {
        !loading && issue == nil && !days.isEmpty && mark?.isPending != true && goalDraft == nil
    }

    fileprivate var hasPendingMark: Bool {
        mark?.isPending == true || parts?.mark?.pendingCommand != nil
    }
}

fileprivate struct HabitSummaryRead {
    let window: HabitCalendarWindow?
    var periods: [HabitHistoryPeriod] = []
    var loading = false
    var issue: HabitReadIssue?
}

@MainActor
@Observable
final class HabitWeekDemo {
    private let client: HistoryClient?
    private var generation = 0
    @ObservationIgnored private var detailTask: Task<Void, Never>?
    @ObservationIgnored private var creationTask: Task<Void, Never>?
    private(set) var isPresented = false
    private(set) var needsSignIn = false
    private(set) var habits: [HabitListEntry] = []
    private(set) var nextAfter: String?
    private(set) var listLoaded = false
    private(set) var listLoading = false
    private(set) var listIssue: HabitReadIssue?
    private(set) var week: HabitWeekRead?
    fileprivate private(set) var summary: HabitSummaryRead?
    fileprivate private(set) var creation: HabitCreationDraft?
    fileprivate var path: [HabitDemoRoute] = [] {
        didSet {
            guard oldValue != path else { return }
            generation += 1
            clearCreation()
            detailTask?.cancel()
            detailTask = nil
            listLoading = false
            week = nil
            summary = nil
            if let route = path.last { showDetail(route) }
        }
    }

    init(client: HistoryClient?) {
        self.client = client
    }

    func open() {
        guard !needsSignIn else { return }
        isPresented = true
    }

    func close() {
        clear()
        isPresented = false
    }

    func requireSignIn() {
        clear()
        needsSignIn = true
    }

    func didSignIn() {
        needsSignIn = false
    }

    private func clear() {
        generation += 1
        clearCreation()
        path = []
        week = nil
        habits = []
        nextAfter = nil
        listLoaded = false
        listLoading = false
        listIssue = nil
    }

    private func isCurrent(_ selectedID: String?, _ requestGeneration: Int) -> Bool {
        generation == requestGeneration && path.last?.habitID == selectedID && isPresented && !needsSignIn && !Task.isCancelled
    }

    private func clearCreation() {
        creationTask?.cancel()
        creationTask = nil
        creation = nil
    }

    func loadList() async {
        let requestGeneration = generation
        guard let client, isCurrent(nil, requestGeneration), creation == nil,
              !listLoading, !listLoaded || nextAfter != nil else { return }
        listLoading = true
        listIssue = nil
        defer {
            if isCurrent(nil, requestGeneration) { listLoading = false }
        }

        do {
            let result = try await client.habitList(after: nextAfter, limit: 2)
            guard isCurrent(nil, requestGeneration) else { return }
            switch result {
            case let loaded as HabitListResult.Loaded:
                // A newly created habit can also appear on a subsequent server page.
                let knownIDs = Set(habits.map(\.id))
                habits.append(contentsOf: loaded.page.habits.filter { !knownIDs.contains($0.id) })
                nextAfter = loaded.page.nextAfter
                listLoaded = true
            case is HabitListResult.AuthRequired:
                requireSignIn()
            case is HabitListResult.Offline:
                listIssue = .offline
            default:
                listIssue = .failed
            }
        } catch {
            if isCurrent(nil, requestGeneration) { listIssue = .failed }
        }
    }

    fileprivate func openCreation(_ kind: HabitKind) {
        guard isCurrent(nil, generation), listLoaded, !listLoading, creation == nil else { return }
        creation = HabitCreationDraft(kind: kind)
    }

    func changeCreationName(_ name: String) {
        guard isCurrent(nil, generation), var draft = creation, draft.canEdit else { return }
        draft.name = name
        draft.phase = .editing
        creation = draft
    }

    func addCreationPart() {
        guard isCurrent(nil, generation), var draft = creation, draft.canEdit, draft.kind == .compound else { return }
        draft.parts.append(HabitCreationPart())
        draft.phase = .editing
        creation = draft
    }

    func changeCreationPart(_ id: UUID, name: String) {
        guard isCurrent(nil, generation), var draft = creation, draft.canEdit,
              let index = draft.parts.firstIndex(where: { $0.id == id }) else { return }
        draft.parts[index].name = name
        draft.phase = .editing
        creation = draft
    }

    func removeCreationPart(_ id: UUID) {
        guard isCurrent(nil, generation), var draft = creation, draft.canEdit, draft.parts.count > 2,
              let index = draft.parts.firstIndex(where: { $0.id == id }) else { return }
        draft.parts.remove(at: index)
        draft.phase = .editing
        creation = draft
    }

    func cancelCreation() {
        guard isCurrent(nil, generation), creation?.canEdit == true else { return }
        clearCreation()
    }

    func saveCreation() {
        guard let draft = creation, draft.canSave else { return }
        let habitID = UUID().uuidString.lowercased()
        if draft.kind == .compound {
            guard let today = Self.todayAndWeek() else {
                creation?.phase = .invalid
                return
            }
            let command = CompoundHabitCreationCommand(
                habitId: habitID, name: draft.name, startDate: today.date, parts: draft.parts.map(\.name)
            )
            submitCreation(.compound(command))
        } else {
            submitCreation(.simple(SimpleHabitCreationCommand(habitId: habitID, name: draft.name)))
        }
    }

    func retryCreation() {
        guard case let .unconfirmed(command)? = creation?.phase else { return }
        submitCreation(command)
    }

    private func submitCreation(_ command: HabitCreationCommand) {
        let requestGeneration = generation
        guard let client, isCurrent(nil, requestGeneration) else { return }
        creation?.phase = .saving
        creationTask = Task {
            guard isCurrent(nil, requestGeneration) else { return }
            let result = await sendCreation(command, client: client)
            guard isCurrent(nil, requestGeneration) else { return }
            creationTask = nil
            switch result {
            case let .accepted(item):
                if let index = habits.firstIndex(where: { $0.id == item.id }) {
                    habits[index] = item
                } else {
                    habits.insert(item, at: 0)
                }
                path = [HabitDemoRoute(habitID: item.id, destination: .currentWeek)]
            case .authRequired:
                requireSignIn()
            case .invalid:
                creation?.phase = .invalid
            case .idReused:
                creation?.phase = .idReused
            case .unconfirmed:
                creation?.phase = .unconfirmed(command)
            }
        }
    }

    private func sendCreation(_ command: HabitCreationCommand, client: HistoryClient) async -> HabitCreationOutcome {
        switch command {
        case let .simple(request):
            switch try? await client.createSimpleHabit(command: request) {
            case let accepted as SimpleHabitCreationResult.Accepted:
                return .accepted(HabitListEntry(id: accepted.habit.id, name: accepted.habit.name, kind: .simple))
            case is SimpleHabitCreationResult.AuthRequired: return .authRequired
            case is SimpleHabitCreationResult.InvalidRequest: return .invalid
            case is SimpleHabitCreationResult.IdReused: return .idReused
            default: return .unconfirmed
            }
        case let .compound(request):
            switch try? await client.createCompoundHabit(command: request) {
            case let accepted as CompoundHabitCreationResult.Accepted:
                return .accepted(HabitListEntry(id: accepted.habit.id, name: accepted.habit.name, kind: .compound))
            case is CompoundHabitCreationResult.AuthRequired: return .authRequired
            case is CompoundHabitCreationResult.InvalidRequest: return .invalid
            case is CompoundHabitCreationResult.IdReused: return .idReused
            default: return .unconfirmed
            }
        }
    }

    fileprivate func canOpenMonth(from route: HabitDemoRoute) -> Bool {
        // Changing the route clears the current week's state, including any mark that can still be resolved.
        path.last == route && route.destination == .currentWeek && week?.hasPendingMark == false
    }

    fileprivate func openMonth(from route: HabitDemoRoute) {
        guard canOpenMonth(from: route), let today = Self.todayAndWeek() else { return }
        path.append(HabitDemoRoute(habitID: route.habitID, destination: .month(anchor: today.date, fromYear: false)))
    }

    fileprivate func openYear(from route: HabitDemoRoute) {
        guard path.last == route, case let .month(anchor, false) = route.destination else { return }
        path.append(HabitDemoRoute(habitID: route.habitID, destination: .year(anchor: anchor)))
    }

    fileprivate func openYearMonth(firstDay: String, from route: HabitDemoRoute) {
        guard path.last == route, case .year = route.destination,
              summary?.periods.contains(where: { $0.firstDay == firstDay }) == true else { return }
        path.append(HabitDemoRoute(habitID: route.habitID, destination: .month(anchor: firstDay, fromYear: true)))
    }

    fileprivate func openMonthWeek(firstDay: String, from route: HabitDemoRoute) {
        guard path.last == route, case .month = route.destination,
              summary?.periods.contains(where: { $0.firstDay == firstDay }) == true else { return }
        path.append(HabitDemoRoute(habitID: route.habitID, destination: .week(anchor: firstDay)))
    }

    fileprivate func openCurrentWeek(from route: HabitDemoRoute) {
        guard path.last == route, route.destination != .currentWeek else { return }
        path = [HabitDemoRoute(habitID: route.habitID, destination: .currentWeek)]
    }

    private func showDetail(_ route: HabitDemoRoute) {
        switch route.destination {
        case .currentWeek:
            week = HabitWeekRead(habitID: route.habitID, window: Self.todayAndWeek()?.window)
            loadWeek(route)
        case let .week(anchor):
            let window = HabitCalendar.shared.window(scale: .week, anchor: anchor)
            week = HabitWeekRead(habitID: route.habitID, window: window)
            loadWeek(route)
        case let .month(anchor, _):
            summary = HabitSummaryRead(window: HabitCalendar.shared.window(scale: .month, anchor: anchor))
            loadSummary(route)
        case let .year(anchor):
            summary = HabitSummaryRead(window: HabitCalendar.shared.window(scale: .year, anchor: anchor))
            loadSummary(route)
        }
    }

    fileprivate func loadWeek(_ route: HabitDemoRoute) {
        let habitID = route.habitID
        let requestGeneration = generation
        guard let client, path.last == route, let selected = week,
              !selected.loading, selected.mark == nil, selected.parts == nil,
              isCurrent(habitID, requestGeneration) else { return }
        guard let window = selected.window else {
            week?.issue = .failed
            return
        }
        week?.loading = true
        week?.issue = nil
        detailTask = Task {
            defer {
                if isCurrent(habitID, requestGeneration) { detailTask = nil }
            }
            await readVisibleWeek(client, habitID: habitID, window: window, generation: requestGeneration)
        }
    }

    fileprivate func loadSummary(_ route: HabitDemoRoute) {
        let habitID = route.habitID
        let requestGeneration = generation
        guard let client, path.last == route, let selected = summary, !selected.loading,
              isCurrent(habitID, requestGeneration) else { return }
        guard let window = selected.window else {
            summary?.issue = .failed
            return
        }
        summary?.loading = true
        summary?.issue = nil
        detailTask = Task {
            guard isCurrent(habitID, requestGeneration) else { return }
            let result = try? await client.habitHistory(
                habitId: habitID, from: window.from, to: window.to, grouping: window.grouping
            )
            guard isCurrent(habitID, requestGeneration) else { return }
            detailTask = nil
            summary?.loading = false
            switch result {
            case let loaded as HabitHistoryResult.Loaded where Self.matchesSummary(loaded.history.periods, window: window):
                summary?.periods = loaded.history.periods
            case is HabitHistoryResult.AuthRequired:
                requireSignIn()
            case is HabitHistoryResult.Unavailable:
                summary?.issue = .unavailable
            case is HabitHistoryResult.Offline:
                summary?.issue = .offline
            default:
                summary?.issue = .failed
            }
        }
    }

    private func readVisibleWeek(
        _ client: HistoryClient, habitID: String, window: HabitCalendarWindow, generation: Int
    ) async {
        defer {
            if isCurrent(habitID, generation) { week?.loading = false }
        }
        await readWeek(client, habitID: habitID, window: window, generation: generation, afterMark: false)
    }

    fileprivate func openGoal(habitID: String) {
        guard path.last?.destination == .currentWeek, isCurrent(habitID, generation),
              let selected = week, selected.habitID == habitID, selected.canEditSimpleHabit,
              habits.contains(where: { $0.id == habitID && $0.kind == .simple }),
              let today = Self.todayAndWeek()?.date, let date = Self.goalDate(today) else { return }
        let currentGoal = selected.days.first(where: { $0.firstDay == today })?.goalTotal
        week?.goalDraft = HabitGoalDraft(date: date, repetitions: currentGoal ?? "")
        week?.goalFeedback = nil
    }

    fileprivate func changeGoalDate(_ date: Date) {
        guard week?.goalDraft?.canEdit == true, Self.serverDay(date) != nil else { return }
        week?.goalDraft?.date = date
        week?.goalDraft?.phase = .editing
    }

    fileprivate func moveGoalDate(by days: Int) {
        guard let date = week?.goalDraft?.date,
              let next = Self.goalCalendar.date(byAdding: .day, value: days, to: date) else { return }
        changeGoalDate(next)
    }

    fileprivate func changeGoalRepetitions(_ repetitions: String) {
        guard week?.goalDraft?.canEdit == true else { return }
        week?.goalDraft?.repetitions = repetitions
        week?.goalDraft?.phase = .editing
    }

    fileprivate func cancelGoal() {
        guard week?.goalDraft?.canEdit == true else { return }
        week?.goalDraft = nil
    }

    fileprivate func saveGoal(habitID: String, remove: Bool = false) {
        let requestGeneration = generation
        guard let client, let selected = week, let window = selected.window, let draft = selected.goalDraft,
              draft.canEdit, isCurrent(habitID, requestGeneration), let date = Self.serverDay(draft.date) else { return }
        let timesPerDay = remove ? nil : draft.timesPerDay
        guard remove || timesPerDay != nil else { return }
        week?.goalDraft?.phase = .saving
        detailTask = Task {
            defer {
                if isCurrent(habitID, requestGeneration) { detailTask = nil }
            }
            guard isCurrent(habitID, requestGeneration) else { return }
            let result = try? await client.setHabitGoal(
                habitId: habitID, date: date, timesPerDay: timesPerDay.map { KotlinLong(value: $0) }
            )
            guard isCurrent(habitID, requestGeneration) else { return }
            switch result {
            case is HabitGoalUpdateResult.Accepted:
                week?.goalDraft?.phase = .checking
                await readAfterGoal(client, habitID: habitID, date: date, window: window,
                                    generation: requestGeneration, confirmed: true)
            case is HabitGoalUpdateResult.AuthRequired:
                requireSignIn()
            case is HabitGoalUpdateResult.Unavailable:
                week?.goalDraft?.phase = .rejected("Привычка недоступна.")
            case is HabitGoalUpdateResult.DateConflict:
                week?.goalDraft?.phase = .rejected("На более позднюю дату уже есть настройка. Выберите дату не раньше неё.")
            case is HabitGoalUpdateResult.UsesParts:
                week?.goalDraft?.phase = .rejected("Цель этой привычки определяется её частями.")
            case is HabitGoalUpdateResult.InvalidRequest:
                week?.goalDraft?.phase = .rejected("Проверьте дату и число повторов.")
            default:
                week?.goalDraft?.phase = .needsCheck(date, confirmed: false)
            }
        }
    }

    fileprivate func checkGoal(habitID: String) {
        let requestGeneration = generation
        guard let client, let window = week?.window,
              case let .needsCheck(date, confirmed)? = week?.goalDraft?.phase,
              isCurrent(habitID, requestGeneration) else { return }
        week?.goalDraft?.phase = .checking
        detailTask = Task {
            defer {
                if isCurrent(habitID, requestGeneration) { detailTask = nil }
            }
            await readAfterGoal(client, habitID: habitID, date: date, window: window,
                                generation: requestGeneration, confirmed: confirmed)
        }
    }

    private func readAfterGoal(
        _ client: HistoryClient, habitID: String, date: String, window: HabitCalendarWindow,
        generation: Int, confirmed: Bool
    ) async {
        guard isCurrent(habitID, generation) else { return }
        let result = try? await client.habitHistory(
            habitId: habitID, from: window.from, to: window.to, grouping: window.grouping
        )
        guard isCurrent(habitID, generation) else { return }
        if result is HabitHistoryResult.AuthRequired {
            requireSignIn()
            return
        }
        guard let loaded = result as? HabitHistoryResult.Loaded,
              Self.matchesWeek(loaded.history.periods, window: window) else {
            week?.goalDraft?.phase = .needsCheck(date, confirmed: confirmed)
            return
        }
        let feedback: HabitGoalFeedback
        if confirmed {
            feedback = .saved(date)
        } else if let selectedDay = loaded.history.periods.first(where: { $0.firstDay == date }) {
            feedback = .observed(date, goal: selectedDay.goalTotal)
        } else {
            let selected = try? await client.habitHistory(
                habitId: habitID, from: date, to: date, grouping: window.grouping
            )
            guard isCurrent(habitID, generation) else { return }
            if selected is HabitHistoryResult.AuthRequired {
                requireSignIn()
                return
            }
            guard let days = (selected as? HabitHistoryResult.Loaded)?.history.periods,
                  days.count == 1, let day = days.first,
                  day.periodStart == date, day.firstDay == date, day.lastDay == date else {
                week?.goalDraft?.phase = .needsCheck(date, confirmed: false)
                return
            }
            feedback = .observed(date, goal: day.goalTotal)
        }
        week?.days = loaded.history.periods
        week?.goalDraft = nil
        week?.goalFeedback = feedback
    }

    func markToday(habitID: String) {
        guard path.last?.destination == .currentWeek,
              let client, let selected = week, selected.habitID == habitID, selected.canEditSimpleHabit,
              isCurrent(habitID, generation), habits.contains(where: { $0.id == habitID && $0.kind == .simple }),
              let today = Self.todayAndWeek() else { return }
        let command = HabitCompletionCommand(
            habitID: habitID, completionID: UUID().uuidString.lowercased(), date: today.date,
            window: today.window, generation: generation
        )
        // Reserve the command before another tap or a navigation change can occur.
        week?.mark = .saving(command)
        detailTask = Task { await sendMark(command, client: client) }
    }

    func retryMark(habitID: String) {
        guard let client, case let .unconfirmed(command)? = week?.mark, command.habitID == habitID,
              isCurrent(habitID, command.generation) else { return }
        week?.mark = .saving(command)
        detailTask = Task { await sendMark(command, client: client) }
    }

    private func sendMark(_ command: HabitCompletionCommand, client: HistoryClient) async {
        let habitID = command.habitID
        let requestGeneration = command.generation
        guard isCurrent(habitID, requestGeneration) else { return }
        defer {
            if isCurrent(habitID, requestGeneration) { detailTask = nil }
        }
        let result = try? await client.markHabitCompletion(
            habitId: habitID, completionId: command.completionID, date: command.date
        )
        guard isCurrent(habitID, requestGeneration) else { return }
        switch result {
        case is HabitCompletionMarkResult.Accepted:
            if week?.window?.from != command.window.from || week?.window?.to != command.window.to {
                week?.days = []
            }
            week?.window = command.window
            week?.mark = .refreshing
            await readWeek(client, habitID: habitID, window: command.window, generation: requestGeneration, afterMark: true)
        case is HabitCompletionMarkResult.AuthRequired:
            requireSignIn()
        case is HabitCompletionMarkResult.Unavailable:
            week?.mark = .rejected("Привычка недоступна.")
        case is HabitCompletionMarkResult.UsesParts:
            week?.mark = .rejected("У этой привычки отмечаются части.")
        case is HabitCompletionMarkResult.InvalidRequest, is HabitCompletionMarkResult.CompletionIdReused:
            week?.mark = .rejected("Сервер отклонил отметку.")
        default:
            week?.mark = .unconfirmed(command)
        }
    }

    func reloadAfterMark(habitID: String) {
        let requestGeneration = generation
        guard let client, let window = week?.window, case .refreshFailed? = week?.mark,
              isCurrent(habitID, requestGeneration) else { return }
        week?.mark = .refreshing
        detailTask = Task {
            defer {
                if isCurrent(habitID, requestGeneration) { detailTask = nil }
            }
            await readWeek(client, habitID: habitID, window: window, generation: requestGeneration, afterMark: true)
        }
    }

    private func readWeek(
        _ client: HistoryClient, habitID: String, window: HabitCalendarWindow, generation: Int, afterMark: Bool
    ) async {
        guard isCurrent(habitID, generation) else { return }
        let result = try? await client.habitHistory(
            habitId: habitID, from: window.from, to: window.to, grouping: window.grouping
        )
        guard isCurrent(habitID, generation) else { return }
        let issue: HabitReadIssue
        switch result {
        case let loaded as HabitHistoryResult.Loaded where Self.matchesWeek(loaded.history.periods, window: window):
            week?.days = loaded.history.periods
            if afterMark { week?.mark = .saved }
            return
        case is HabitHistoryResult.AuthRequired:
            requireSignIn()
            return
        case is HabitHistoryResult.Unavailable:
            issue = .unavailable
        case is HabitHistoryResult.Offline:
            issue = .offline
        default:
            issue = .failed
        }
        if afterMark {
            week?.mark = .refreshFailed
        } else {
            week?.issue = issue
        }
    }

    func openParts(habitID: String) {
        guard path.last?.destination == .currentWeek,
              isCurrent(habitID, generation), let selected = week, selected.habitID == habitID,
              !selected.loading, selected.issue == nil, !selected.days.isEmpty, selected.parts == nil,
              habits.contains(where: { $0.id == habitID && $0.kind == .compound }),
              let today = Self.todayAndWeek() else { return }
        week?.parts = HabitPartsRead(date: today.date)
        loadParts(habitID: habitID)
    }

    func closeParts(habitID: String) {
        guard isCurrent(habitID, generation), var selected = week, let parts = selected.parts else { return }
        generation += 1
        detailTask?.cancel()
        detailTask = nil
        selected.parts = nil
        guard let client, let command = parts.mark?.pendingCommand else {
            week = selected
            return
        }
        // A dismissed write may have reached the server. Re-read the visible week with a new generation.
        let window = command.window
        let requestGeneration = generation
        if selected.window?.from != window.from || selected.window?.to != window.to {
            selected.days = []
        }
        selected.window = window
        selected.loading = true
        selected.issue = nil
        week = selected
        detailTask = Task {
            defer {
                if isCurrent(habitID, requestGeneration) { detailTask = nil }
            }
            await readVisibleWeek(client, habitID: habitID, window: window, generation: requestGeneration)
        }
    }

    func loadParts(habitID: String) {
        let requestGeneration = generation
        guard let client, let parts = week?.parts, !parts.loading, parts.mark == nil,
              isCurrent(habitID, requestGeneration) else { return }
        week?.parts?.loading = true
        week?.parts?.issue = nil
        detailTask = Task {
            guard isCurrentParts(habitID, parts.date, requestGeneration) else { return }
            let result = try? await client.habitDayParts(habitId: habitID, date: parts.date)
            guard isCurrentParts(habitID, parts.date, requestGeneration) else { return }
            detailTask = nil
            week?.parts?.loading = false
            switch result {
            case let loaded as HabitDayPartsResult.Loaded where Self.validParts(loaded.day, date: parts.date):
                week?.parts?.day = loaded.day
            case is HabitDayPartsResult.AuthRequired:
                requireSignIn()
            case is HabitDayPartsResult.Unavailable, is HabitDayPartsResult.NoParts:
                week?.parts?.issue = .unavailable
            case is HabitDayPartsResult.Offline:
                week?.parts?.issue = .offline
            default:
                week?.parts?.issue = .failed
            }
        }
    }

    func markPart(habitID: String, partID: String) {
        guard let client, let parts = week?.parts, parts.canMark, isCurrent(habitID, generation),
              parts.day?.parts.contains(where: { $0.id == partID && !$0.completed }) == true,
              let today = Self.todayAndWeek() else { return }
        if parts.date != today.date {
            // Recheck today's part state before offering a mark if the local day changed.
            closeParts(habitID: habitID)
            openParts(habitID: habitID)
            return
        }
        let command = HabitPartCommand(
            habitID: habitID, partID: partID, date: today.date, window: today.window, generation: generation
        )
        week?.parts?.mark = .saving(command)
        detailTask = Task { await sendPartMark(command, client: client) }
    }

    func retryPartMark(habitID: String) {
        guard let client, case let .unconfirmed(command)? = week?.parts?.mark, command.habitID == habitID,
              isCurrentParts(habitID, command.date, command.generation) else { return }
        week?.parts?.mark = .saving(command)
        detailTask = Task { await sendPartMark(command, client: client) }
    }

    private func sendPartMark(_ command: HabitPartCommand, client: HistoryClient) async {
        guard isCurrentParts(command.habitID, command.date, command.generation) else { return }
        defer {
            if isCurrentParts(command.habitID, command.date, command.generation) { detailTask = nil }
        }
        let result = try? await client.markHabitPart(habitId: command.habitID, partId: command.partID, date: command.date)
        guard isCurrentParts(command.habitID, command.date, command.generation) else { return }
        switch result {
        case is HabitPartMarkResult.Accepted:
            week?.parts?.mark = .refreshing(command)
            await readAfterPartMark(command, client: client)
        case is HabitPartMarkResult.AuthRequired:
            requireSignIn()
        case is HabitPartMarkResult.Unavailable:
            week?.parts?.mark = .rejected("Часть недоступна.")
        case is HabitPartMarkResult.NotStarted:
            week?.parts?.mark = .rejected("Привычка ещё не началась.")
        case is HabitPartMarkResult.InvalidRequest:
            week?.parts?.mark = .rejected("Сервер отклонил отметку.")
        default:
            week?.parts?.mark = .unconfirmed(command)
        }
    }

    func reloadAfterPartMark(habitID: String) {
        guard let client, case let .refreshFailed(command)? = week?.parts?.mark, command.habitID == habitID,
              isCurrentParts(habitID, command.date, command.generation) else { return }
        week?.parts?.mark = .refreshing(command)
        detailTask = Task {
            defer {
                if isCurrentParts(habitID, command.date, command.generation) { detailTask = nil }
            }
            await readAfterPartMark(command, client: client)
        }
    }

    private func readAfterPartMark(_ command: HabitPartCommand, client: HistoryClient) async {
        let habitID = command.habitID, date = command.date, requestGeneration = command.generation
        guard isCurrentParts(habitID, date, requestGeneration) else { return }
        let parts = try? await client.habitDayParts(habitId: habitID, date: date)
        guard isCurrentParts(habitID, date, requestGeneration) else { return }
        if parts is HabitDayPartsResult.AuthRequired {
            requireSignIn()
            return
        }
        guard let loadedParts = parts as? HabitDayPartsResult.Loaded, Self.validParts(loadedParts.day, date: date),
              loadedParts.day.parts.contains(where: { $0.id == command.partID && $0.completed }) else {
            week?.parts?.mark = .refreshFailed(command)
            return
        }
        let window = command.window
        let history = try? await client.habitHistory(
            habitId: habitID, from: window.from, to: window.to, grouping: window.grouping
        )
        guard isCurrentParts(habitID, date, requestGeneration) else { return }
        if history is HabitHistoryResult.AuthRequired {
            requireSignIn()
            return
        }
        guard let loadedWeek = history as? HabitHistoryResult.Loaded,
              Self.matchesWeek(loadedWeek.history.periods, window: window),
              let period = loadedWeek.history.periods.first(where: { $0.firstDay == date }),
              period.completedCount == loadedParts.day.completedCount,
              period.goalTotal == loadedParts.day.goal?.stringValue, var updated = week else {
            week?.parts?.mark = .refreshFailed(command)
            return
        }
        // Publish only the validated pair so the list and the total describe the same progress.
        updated.window = window
        updated.days = loadedWeek.history.periods
        updated.parts?.day = loadedParts.day
        updated.parts?.mark = .saved
        week = updated
    }

    private func isCurrentParts(_ habitID: String, _ date: String, _ requestGeneration: Int) -> Bool {
        isCurrent(habitID, requestGeneration) && week?.parts?.date == date
    }

    private static func validParts(_ day: HabitDayParts, date: String) -> Bool {
        guard day.date == date, Set(day.parts.map(\.id)).count == day.parts.count,
              day.parts.allSatisfy({ UUID(uuidString: $0.id)?.uuidString.lowercased() == $0.id }),
              day.completedCount == Int64(day.parts.filter(\.completed).count) else { return false }
        if let goal = day.goal {
            return goal.intValue == day.parts.count
        }
        return day.completedCount == 0
    }

    fileprivate static var goalCalendar: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = .current
        return calendar
    }

    private static func serverDay(_ date: Date) -> String? {
        let parts = goalCalendar.dateComponents([.era, .year, .month, .day], from: date)
        guard parts.era == 1, let year = parts.year, (1...9999).contains(year),
              let month = parts.month, let day = parts.day else { return nil }
        return String(format: "%04d-%02d-%02d", locale: Locale(identifier: "en_US_POSIX"), year, month, day)
    }

    private static func goalDate(_ day: String) -> Date? {
        let parts = day.split(separator: "-").compactMap { Int($0) }
        guard parts.count == 3 else { return nil }
        let date = goalCalendar.date(from: DateComponents(year: parts[0], month: parts[1], day: parts[2], hour: 12))
        return date.flatMap { serverDay($0) == day ? $0 : nil }
    }

    private static func todayAndWeek() -> (date: String, window: HabitCalendarWindow)? {
        #if targetEnvironment(simulator)
        if let day = PlatformStorage.habitTodayOverride,
           let window = HabitCalendar.shared.currentWeek(today: day) {
            return (day, window)
        }
        #endif
        guard let canonical = serverDay(.now),
              let window = HabitCalendar.shared.currentWeek(today: canonical) else { return nil }
        return (canonical, window)
    }

    private static func matchesWeek(_ days: [HabitHistoryPeriod], window: HabitCalendarWindow) -> Bool {
        // A week spanning months is complete. A same-month window can be clipped at the limit of the API.
        let expectedCount: Int
        if window.from.prefix(7) == window.to.prefix(7),
           let first = Int(window.from.suffix(2)), let last = Int(window.to.suffix(2)) {
            expectedCount = last - first + 1
        } else {
            expectedCount = 7
        }
        guard (1...7).contains(expectedCount), days.count == expectedCount,
              days.first?.firstDay == window.from, days.last?.firstDay == window.to else { return false }
        // With the full cardinality, distinct canonical dates within the trusted KMP bounds fill the whole window.
        var previous: String?
        for day in days {
            let date = day.firstDay
            guard day.periodStart == date, day.lastDay == date, day.completedCount >= 0,
                  date >= window.from, date <= window.to, previous.map({ $0 < date }) ?? true,
                  HabitCalendar.shared.currentWeek(today: date) != nil else { return false }
            previous = date
        }
        return true
    }

    private static func matchesSummary(_ periods: [HabitHistoryPeriod], window: HabitCalendarWindow) -> Bool {
        switch window.scale {
        case .month: return matchesMonth(periods, window: window)
        case .year: return matchesYear(periods, window: window)
        default: return false
        }
    }

    private static func matchesMonth(_ weeks: [HabitHistoryPeriod], window: HabitCalendarWindow) -> Bool {
        guard (4...6).contains(weeks.count), let lastMonthDay = Int(window.to.suffix(2)) else { return false }
        var nextDay = 1
        for week in weeks {
            // The first and last rows can be clipped by the month even though their ISO weeks extend past it.
            guard let full = HabitCalendar.shared.window(scale: .week, anchor: week.firstDay),
                  week.periodStart == full.from,
                  week.firstDay == max(window.from, full.from), week.lastDay == min(window.to, full.to),
                  week.firstDay <= week.lastDay,
                  Int(week.firstDay.suffix(2)) == nextDay, let lastDay = Int(week.lastDay.suffix(2)),
                  hasValidSummaryTotals(week, dayCount: lastDay - nextDay + 1) else { return false }
            nextDay = lastDay + 1
        }
        return nextDay == lastMonthDay + 1
    }

    private static func matchesYear(_ months: [HabitHistoryPeriod], window: HabitCalendarWindow) -> Bool {
        guard months.count == 12 else { return false }
        let year = window.from.prefix(4)
        for (index, month) in months.enumerated() {
            let ordinal = String(format: "%02d", locale: Locale(identifier: "en_US_POSIX"), index + 1)
            let firstDay = "\(year)-\(ordinal)-01"
            guard let full = HabitCalendar.shared.window(scale: .month, anchor: firstDay),
                  month.periodStart == full.from, month.firstDay == full.from, month.lastDay == full.to,
                  let dayCount = Int(full.to.suffix(2)),
                  hasValidSummaryTotals(month, dayCount: dayCount) else { return false }
        }
        return true
    }

    private static func hasValidSummaryTotals(_ period: HabitHistoryPeriod, dayCount: Int) -> Bool {
        period.completedCount >= 0 && (0...dayCount).contains(Int(period.daysWithGoal)) &&
        (0...period.daysWithGoal).contains(period.daysMeetingGoal) &&
        (period.goalTotal == nil) == (period.daysWithGoal == 0)
    }
}

struct HabitWeekDemoScreen: View {
    let presenter: HistoryPresenter
    private static let monthNames = [
        "Январь", "Февраль", "Март", "Апрель", "Май", "Июнь",
        "Июль", "Август", "Сентябрь", "Октябрь", "Ноябрь", "Декабрь",
    ]
    private enum CreationField: Hashable { case name, part(UUID) }
    @FocusState private var creationFocus: CreationField?
    @FocusState private var goalRepetitionsFocused: Bool

    var body: some View {
        @Bindable var demo = presenter.habitWeek
        NavigationStack(path: $demo.path) {
            Group {
                if demo.needsSignIn {
                    ContentUnavailableView("Войдите снова, чтобы открыть привычки", systemImage: "lock")
                        .accessibilityIdentifier("habit.authRequired")
                } else if demo.isPresented {
                    habitList(demo)
                }
            }
            .navigationTitle("Привычки")
            .navigationDestination(for: HabitDemoRoute.self) { route in
                if demo.isPresented && !demo.needsSignIn,
                   let habit = demo.habits.first(where: { $0.id == route.habitID }) {
                    switch route.destination {
                    case .currentWeek, .week:
                        habitWeek(demo, habit: habit, route: route)
                    case .month:
                        habitMonth(demo, route: route)
                    case .year:
                        habitYear(demo, route: route)
                    }
                }
            }
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Закрыть") { demo.close() }
                        .accessibilityIdentifier("habit.close")
                }
                ToolbarItem(placement: .topBarTrailing) {
                    signOut
                }
            }
        }
        .task { await demo.loadList() }
    }

    private var signOut: some View {
        Button("Выйти", role: .destructive) { Task { await presenter.signOut() } }
            .accessibilityIdentifier("habit.signOut")
    }

    private func habitList(_ demo: HabitWeekDemo) -> some View {
        List {
            if let draft = demo.creation {
                creationEditor(demo, draft: draft)
            } else if demo.listLoaded && !demo.listLoading {
                markAction("Добавить простую привычку", id: "habit.create.open") { demo.openCreation(.simple) }
                markAction("Добавить составную привычку", id: "habit.create.compound.open") { demo.openCreation(.compound) }
            }
            ForEach(demo.habits, id: \.id) { habit in
                NavigationLink(value: HabitDemoRoute(habitID: habit.id, destination: .currentWeek)) {
                    Text(verbatim: habit.name)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .contentShape(Rectangle())
                }
                .disabled(demo.listLoading || demo.creation != nil)
                .accessibilityIdentifier("habit.item.\(habit.id)")
            }
            if demo.listLoading {
                ProgressView("Загрузка привычек…")
                    .accessibilityIdentifier("habit.list.loading")
            } else if let issue = demo.listIssue {
                Text(issue == .offline ? "Привычки недоступны без связи с сервером." : "Не удалось загрузить привычки.")
                    .accessibilityIdentifier(issue == .offline ? "habit.offline" : "habit.list.error")
                Button("Повторить") { Task { await demo.loadList() } }
                    .disabled(demo.creation != nil)
                    .accessibilityIdentifier("habit.list.retry")
            } else if demo.nextAfter != nil {
                Button("Ещё привычки") { Task { await demo.loadList() } }
                    .disabled(demo.creation != nil)
                    .accessibilityIdentifier("habit.list.more")
            } else if demo.listLoaded && demo.habits.isEmpty && demo.creation == nil {
                ContentUnavailableView("Привычек пока нет", systemImage: "list.bullet")
                    .accessibilityIdentifier("habit.empty")
            }
        }
        .accessibilityIdentifier("habit.list")
    }

    @ViewBuilder
    private func creationEditor(_ demo: HabitWeekDemo, draft: HabitCreationDraft) -> some View {
        Section {
            TextField("Название", text: Binding(
                get: { demo.creation?.name ?? "" },
                set: { demo.changeCreationName($0) }
            ))
            .focused($creationFocus, equals: .name)
            .disabled(!draft.canEdit)
            .accessibilityIdentifier(draft.kind == .compound ? "habit.create.compound.name" : "habit.create.name")

            if draft.kind == .compound {
                creationParts(demo, draft: draft)
            }

            switch draft.phase {
            case .saving:
                ProgressView("Сохранение привычки…")
                    .accessibilityIdentifier("habit.create.saving")
            case .unconfirmed:
                Text("Сохранение привычки не подтверждено.")
                    .accessibilityIdentifier("habit.create.unconfirmed")
                markAction("Повторить сохранение", id: "habit.create.retry") { demo.retryCreation() }
            case .invalid:
                Text(draft.kind == .compound ? "Проверьте название привычки и её части." : "Проверьте название привычки.")
                    .accessibilityIdentifier("habit.create.invalid")
            case .idReused:
                Text("Не удалось создать привычку. Сохраните ещё раз.")
                    .accessibilityIdentifier("habit.create.idReused")
            case .editing:
                EmptyView()
            }
            if draft.canEdit {
                markAction("Сохранить привычку", id: "habit.create.save") {
                    creationFocus = nil
                    demo.saveCreation()
                }
                .disabled(!draft.canSave)
                markAction("Отмена", id: "habit.create.cancel") {
                    creationFocus = nil
                    demo.cancelCreation()
                }
            }
        }
    }

    @ViewBuilder
    private func creationParts(_ demo: HabitWeekDemo, draft: HabitCreationDraft) -> some View {
        ForEach(Array(draft.parts.enumerated()), id: \.element.id) { index, part in
            HStack {
                TextField("Часть \(index + 1)", text: Binding(
                    get: { demo.creation?.parts.first(where: { $0.id == part.id })?.name ?? "" },
                    set: { demo.changeCreationPart(part.id, name: $0) }
                ))
                .focused($creationFocus, equals: .part(part.id))
                .disabled(!draft.canEdit)
                .accessibilityIdentifier("habit.create.compound.part.\(index)")
                Button("Удалить", systemImage: "minus.circle") {
                    if creationFocus == .part(part.id) { creationFocus = nil }
                    demo.removeCreationPart(part.id)
                }
                .labelStyle(.iconOnly)
                .buttonStyle(.borderless)
                .disabled(!draft.canEdit || draft.parts.count <= 2)
                .accessibilityIdentifier("habit.create.compound.removePart.\(index)")
            }
        }
        markAction("Добавить часть", id: "habit.create.compound.addPart") { demo.addCreationPart() }
            .disabled(!draft.canEdit)
    }

    private func habitWeek(_ demo: HabitWeekDemo, habit: HabitListEntry, route: HabitDemoRoute) -> some View {
        List {
            if demo.path.last == route, let week = demo.week {
                if route.destination == .currentWeek {
                    if habit.kind == .simple {
                        goalControls(demo, week: week)
                        markControls(demo, week: week)
                    } else if habit.kind == .compound {
                        if let parts = week.parts {
                            partsControls(demo, habitID: habit.id, parts: parts)
                        } else if !week.loading && week.issue == nil && !week.days.isEmpty {
                            markAction("Части сегодня", id: "habit.parts.open") { demo.openParts(habitID: habit.id) }
                        }
                    }
                } else if let window = week.window {
                    Text(verbatim: "\(window.from) – \(window.to)")
                        .accessibilityIdentifier("habit.week.range")
                }
                if week.loading {
                    ProgressView("Загрузка недели…")
                        .accessibilityIdentifier("habit.week.loading")
                } else if let issue = week.issue {
                    if issue == .unavailable {
                        ContentUnavailableView("Привычка недоступна", systemImage: "list.bullet")
                            .accessibilityIdentifier("habit.week.unavailable")
                    } else {
                        Text(issue == .offline ? "Неделя недоступна без связи с сервером." : "Не удалось загрузить неделю.")
                            .accessibilityIdentifier(issue == .offline ? "habit.offline" : "habit.week.error")
                        Button("Повторить") { demo.loadWeek(route) }
                            .accessibilityIdentifier("habit.week.retry")
                    }
                } else {
                    ForEach(week.days, id: \.firstDay, content: dayRow)
                }
            }
        }
        .accessibilityIdentifier("habit.week.\(habit.id)")
        .scrollDismissesKeyboard(.interactively)
        .navigationTitle(habit.name)
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItemGroup(placement: .topBarTrailing) {
                if route.destination == .currentWeek {
                    Button("Месяц") { demo.openMonth(from: route) }
                        .disabled(!demo.canOpenMonth(from: route))
                        .accessibilityIdentifier("habit.month.open")
                }
                signOut
            }
            if route.destination != .currentWeek {
                ToolbarItem(placement: .bottomBar) {
                    currentWeekButton(demo, from: route, id: "habit.week.current")
                }
            }
        }
    }

    private func habitMonth(_ demo: HabitWeekDemo, route: HabitDemoRoute) -> some View {
        List {
            if demo.path.last == route, let month = demo.summary {
                if let window = month.window {
                    Text(verbatim: "\(window.from) – \(window.to)")
                        .accessibilityIdentifier("habit.month.range")
                }
                if month.loading {
                    ProgressView("Загрузка месяца…")
                        .accessibilityIdentifier("habit.month.loading")
                } else if let issue = month.issue {
                    if issue == .unavailable {
                        ContentUnavailableView("Привычка недоступна", systemImage: "list.bullet")
                            .accessibilityIdentifier("habit.month.unavailable")
                    } else {
                        Text(issue == .offline ? "Месяц недоступен без связи с сервером." : "Не удалось загрузить месяц.")
                            .accessibilityIdentifier("habit.month.error")
                        Button("Повторить") { demo.loadSummary(route) }
                            .accessibilityIdentifier("habit.month.retry")
                    }
                } else {
                    ForEach(month.periods, id: \.firstDay) { period in
                        monthWeekRow(period) { demo.openMonthWeek(firstDay: period.firstDay, from: route) }
                    }
                }
            }
        }
        .accessibilityIdentifier("habit.month.\(route.habitID)")
        .navigationTitle("Месяц")
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItemGroup(placement: .topBarTrailing) {
                if case .month(_, false) = route.destination {
                    Button("Год") { demo.openYear(from: route) }
                        .accessibilityIdentifier("habit.year.open")
                }
                signOut
            }
            ToolbarItem(placement: .bottomBar) {
                currentWeekButton(demo, from: route, id: "habit.month.currentWeek")
            }
        }
    }

    private func habitYear(_ demo: HabitWeekDemo, route: HabitDemoRoute) -> some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 12) {
                if demo.path.last == route, let year = demo.summary {
                    if let window = year.window {
                        Text(verbatim: "\(window.from) – \(window.to)")
                            .accessibilityIdentifier("habit.year.range")
                    }
                    if year.loading {
                        ProgressView("Загрузка года…")
                            .accessibilityIdentifier("habit.year.loading")
                    } else if let issue = year.issue {
                        if issue == .unavailable {
                            ContentUnavailableView("Привычка недоступна", systemImage: "list.bullet")
                                .accessibilityIdentifier("habit.year.unavailable")
                        } else {
                            Text(issue == .offline ? "Год недоступен без связи с сервером." : "Не удалось загрузить год.")
                                .accessibilityIdentifier("habit.year.error")
                            Button("Повторить") { demo.loadSummary(route) }
                                .accessibilityIdentifier("habit.year.retry")
                        }
                    } else {
                        LazyVGrid(columns: [GridItem(.flexible()), GridItem(.flexible())], spacing: 8) {
                            ForEach(year.periods.indices, id: \.self) { index in
                                let period = year.periods[index]
                                yearMonthCell(period, name: Self.monthNames[index]) {
                                    demo.openYearMonth(firstDay: period.firstDay, from: route)
                                }
                            }
                        }
                        .accessibilityElement(children: .contain)
                        .accessibilityIdentifier("habit.year.grid")
                    }
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding()
        }
        .navigationTitle("Год")
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .topBarTrailing) { signOut }
            ToolbarItem(placement: .bottomBar) {
                currentWeekButton(demo, from: route, id: "habit.year.currentWeek")
            }
        }
    }

    private func yearMonthCell(_ period: HabitHistoryPeriod, name: String, action: @escaping () -> Void) -> some View {
        let marks = "Отметки \(period.completedCount)"
        let progress = period.goalTotal.map { "\(marks), цель \($0)" } ?? marks
        return Button(action: action) {
            VStack(alignment: .leading, spacing: 4) {
                Text(verbatim: name).font(.headline)
                Text(verbatim: marks).font(.footnote)
                if let goal = period.goalTotal {
                    Text("Цель \(goal)").font(.footnote)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .contentShape(Rectangle())
        }
        .buttonStyle(.bordered)
        .accessibilityLabel(Text(verbatim: name))
        .accessibilityValue(Text(verbatim: progress))
        .accessibilityIdentifier("habit.year.month.\(period.firstDay)")
    }

    private func currentWeekButton(_ demo: HabitWeekDemo, from route: HabitDemoRoute, id: String) -> some View {
        Button("Текущая неделя") { demo.openCurrentWeek(from: route) }
            .accessibilityIdentifier(id)
    }

    private func monthWeekRow(_ period: HabitHistoryPeriod, action: @escaping () -> Void) -> some View {
        let range = "\(period.firstDay) – \(period.lastDay)"
        let marks = "Отметки \(period.completedCount)"
        let progress = period.goalTotal.map { "\(marks), цель \($0)" } ?? marks
        return Button(action: action) {
            VStack(alignment: .leading, spacing: 4) {
                Text(verbatim: range)
                    .accessibilityIdentifier("habit.month.week.range.\(period.firstDay)")
                periodTotals(period, idPrefix: "habit.month")
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .contentShape(Rectangle())
        }
        .accessibilityLabel(Text(verbatim: range))
        .accessibilityValue(Text(verbatim: progress))
        .accessibilityIdentifier("habit.month.week.\(period.firstDay)")
    }

    @ViewBuilder
    private func partsControls(_ demo: HabitWeekDemo, habitID: String, parts: HabitPartsRead) -> some View {
        Section {
            HStack {
                Text("Части")
                    .accessibilityIdentifier("habit.parts")
                Spacer()
                Text(verbatim: parts.date)
                    .accessibilityIdentifier("habit.parts.date")
            }
            markAction("Закрыть части", id: "habit.parts.close") { demo.closeParts(habitID: habitID) }
            partMarkControls(demo, habitID: habitID, mark: parts.mark)

            if parts.loading {
                ProgressView("Загрузка частей…")
                    .accessibilityIdentifier("habit.parts.loading")
            } else if let issue = parts.issue {
                if issue == .unavailable {
                    Text("Части недоступны.")
                        .accessibilityIdentifier("habit.parts.unavailable")
                } else {
                    Text(issue == .offline ? "Части недоступны без связи с сервером." : "Не удалось загрузить части.")
                        .accessibilityIdentifier(issue == .offline ? "habit.parts.offline" : "habit.parts.error")
                    markAction("Перечитать части", id: "habit.parts.reload") { demo.loadParts(habitID: habitID) }
                }
            } else if let day = parts.day {
                if day.goal == nil {
                    Text("Привычка ещё не началась.")
                        .accessibilityIdentifier("habit.parts.notStarted")
                }
                ForEach(day.parts, id: \.id) { part in
                    VStack(alignment: .leading) {
                        Text(verbatim: part.name)
                            .accessibilityIdentifier("habit.part.\(part.id)")
                        if part.completed {
                            Text("Отмечено")
                                .accessibilityIdentifier("habit.part.completed.\(part.id)")
                        } else if parts.canMark {
                            markAction("Отметить", id: "habit.part.mark.\(part.id)") {
                                demo.markPart(habitID: habitID, partID: part.id)
                            }
                        }
                    }
                    .buttonStyle(.borderless)
                }
            }
        }
    }

    @ViewBuilder
    private func partMarkControls(_ demo: HabitWeekDemo, habitID: String, mark: HabitPartMarkState?) -> some View {
        switch mark {
        case .saving:
            ProgressView("Сохранение части…")
                .accessibilityIdentifier("habit.part.mark.saving")
        case .unconfirmed:
            Text("Сохранение отметки не подтверждено.")
                .accessibilityIdentifier("habit.part.mark.unconfirmed")
            markAction("Повторить отметку", id: "habit.part.mark.retry") { demo.retryPartMark(habitID: habitID) }
        case .refreshing, .refreshFailed, .saved:
            Text("Отметка сохранена.")
                .accessibilityIdentifier("habit.part.mark.saved")
            if case .refreshing? = mark {
                ProgressView("Перечитывание частей и недели…")
                    .accessibilityIdentifier("habit.part.mark.refreshing")
            } else if case .refreshFailed? = mark {
                Text("Не удалось перечитать части и неделю.")
                    .accessibilityIdentifier("habit.part.mark.refreshFailed")
                markAction("Перечитать части и неделю", id: "habit.part.mark.reload") {
                    demo.reloadAfterPartMark(habitID: habitID)
                }
            }
        case let .rejected(message):
            Text(verbatim: message)
                .accessibilityIdentifier("habit.part.mark.error")
        case nil:
            EmptyView()
        }
    }

    @ViewBuilder
    private func goalControls(_ demo: HabitWeekDemo, week: HabitWeekRead) -> some View {
        if let draft = week.goalDraft {
            Section("Дневная цель") {
                HStack {
                    Button("Предыдущий день", systemImage: "chevron.left") { demo.moveGoalDate(by: -1) }
                        .labelStyle(.iconOnly)
                        .buttonStyle(.borderless)
                        .accessibilityIdentifier("habit.goal.previousDay")
                    DatePicker("Действует с", selection: Binding(
                        get: { demo.week?.goalDraft?.date ?? draft.date }, set: demo.changeGoalDate
                    ), displayedComponents: .date)
                    .datePickerStyle(.compact)
                    .environment(\.calendar, HabitWeekDemo.goalCalendar)
                    Button("Следующий день", systemImage: "chevron.right") { demo.moveGoalDate(by: 1) }
                        .labelStyle(.iconOnly)
                        .buttonStyle(.borderless)
                        .accessibilityIdentifier("habit.goal.nextDay")
                }
                .disabled(!draft.canEdit)

                TextField("Раз в день", text: Binding(
                    get: { demo.week?.goalDraft?.repetitions ?? "" }, set: demo.changeGoalRepetitions
                ))
                .keyboardType(.numbersAndPunctuation)
                .submitLabel(.done)
                .onSubmit { goalRepetitionsFocused = false }
                .focused($goalRepetitionsFocused)
                .disabled(!draft.canEdit)
                .accessibilityIdentifier("habit.goal.repetitions")

                goalStatus(demo, habitID: week.habitID, phase: draft.phase)
                if draft.canEdit {
                    markAction("Сохранить цель", id: "habit.goal.save") {
                        goalRepetitionsFocused = false
                        demo.saveGoal(habitID: week.habitID)
                    }
                    .disabled(draft.timesPerDay == nil)
                    markAction("Снять цель", id: "habit.goal.remove") {
                        goalRepetitionsFocused = false
                        demo.saveGoal(habitID: week.habitID, remove: true)
                    }
                    markAction("Отмена", id: "habit.goal.cancel") {
                        goalRepetitionsFocused = false
                        demo.cancelGoal()
                    }
                }
            }
        } else {
            switch week.goalFeedback {
            case let .saved(date):
                Text("Изменение для \(date) сохранено.")
                    .accessibilityIdentifier("habit.goal.saved")
            case let .observed(date, goal):
                Text(goal.map { "На \(date) действует цель \($0) в день." } ?? "На \(date) цели нет.")
                    .accessibilityIdentifier("habit.goal.observed")
            case nil:
                EmptyView()
            }
            if week.canEditSimpleHabit {
                markAction("Дневная цель", id: "habit.goal.open") { demo.openGoal(habitID: week.habitID) }
            }
        }
    }

    @ViewBuilder
    private func goalStatus(_ demo: HabitWeekDemo, habitID: String, phase: HabitGoalDraft.Phase) -> some View {
        switch phase {
        case .editing:
            EmptyView()
        case .saving:
            ProgressView("Сохранение цели…")
                .accessibilityIdentifier("habit.goal.saving")
        case .checking:
            ProgressView("Обновление календаря…")
                .accessibilityIdentifier("habit.goal.checking")
        case let .needsCheck(date, confirmed):
            Text(confirmed ? "Изменение для \(date) сохранено. Не удалось обновить календарь." :
                "Сохранение цели на \(date) не подтверждено.")
                .accessibilityIdentifier("habit.goal.needsCheck")
            markAction(confirmed ? "Обновить неделю" : "Проверить цель", id: "habit.goal.check") {
                demo.checkGoal(habitID: habitID)
            }
        case let .rejected(message):
            Text(verbatim: message)
                .accessibilityIdentifier("habit.goal.error")
        }
    }

    @ViewBuilder
    private func markControls(_ demo: HabitWeekDemo, week: HabitWeekRead) -> some View {
        switch week.mark {
        case .saving:
            ProgressView("Сохранение отметки…")
                .accessibilityIdentifier("habit.mark.saving")
        case .unconfirmed:
            Text("Сохранение отметки не подтверждено.")
                .accessibilityIdentifier("habit.mark.unconfirmed")
            markAction("Повторить отметку", id: "habit.mark.retry") { demo.retryMark(habitID: week.habitID) }
        case .refreshing, .refreshFailed, .saved:
            Text("Отметка сохранена.")
                .accessibilityIdentifier("habit.mark.saved")
            if case .refreshing? = week.mark {
                ProgressView("Обновление недели…")
                    .accessibilityIdentifier("habit.mark.refreshing")
            } else if case .refreshFailed? = week.mark {
                Text("Не удалось перечитать неделю.")
                    .accessibilityIdentifier("habit.mark.refreshFailed")
                markAction("Перечитать неделю", id: "habit.mark.reload") { demo.reloadAfterMark(habitID: week.habitID) }
            }
        case let .rejected(message):
            Text(verbatim: message)
                .accessibilityIdentifier("habit.mark.error")
        case nil:
            EmptyView()
        }
        if week.canEditSimpleHabit {
            markAction("Отметить сегодня", id: "habit.mark") { demo.markToday(habitID: week.habitID) }
        }
    }

    private func markAction(_ title: LocalizedStringKey, id: String, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Text(title)
                .frame(maxWidth: .infinity, alignment: .leading)
                .contentShape(Rectangle())
        }
        .accessibilityIdentifier(id)
    }

    private func dayRow(_ period: HabitHistoryPeriod) -> some View {
        let date = period.firstDay
        return VStack(alignment: .leading, spacing: 4) {
            Text(verbatim: date)
                .accessibilityIdentifier("habit.day.\(date)")
            periodTotals(period, idPrefix: "habit")
        }
    }

    private func periodTotals(_ period: HabitHistoryPeriod, idPrefix: String) -> some View {
        HStack {
            Text("Отметки")
            Text(verbatim: String(period.completedCount))
                .accessibilityIdentifier("\(idPrefix).count.\(period.firstDay)")
            if let goal = period.goalTotal {
                Text("Цель")
                Text(verbatim: goal)
                    .accessibilityIdentifier("\(idPrefix).goal.\(period.firstDay)")
            }
        }
    }
}
#endif
