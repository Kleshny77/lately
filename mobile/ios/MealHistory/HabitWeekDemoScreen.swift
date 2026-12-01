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
}

struct HabitWeekRead {
    let habitID: String
    var window: HabitCalendarWindow?
    var days: [HabitHistoryPeriod] = []
    var loading = false
    var issue: HabitReadIssue?
    fileprivate var mark: HabitMarkState?

    fileprivate var canMark: Bool {
        guard !loading, issue == nil, !days.isEmpty else { return false }
        switch mark {
        case .saving, .unconfirmed, .refreshing, .refreshFailed: return false
        default: return true
        }
    }
}

@MainActor
@Observable
final class HabitWeekDemo {
    private let client: HistoryClient?
    private var generation = 0
    @ObservationIgnored private var markTask: Task<Void, Never>?
    private(set) var isPresented = false
    private(set) var needsSignIn = false
    private(set) var habits: [HabitListEntry] = []
    private(set) var nextAfter: String?
    private(set) var listLoaded = false
    private(set) var listLoading = false
    private(set) var listIssue: HabitReadIssue?
    private(set) var week: HabitWeekRead?
    var path: [String] = [] {
        didSet {
            guard oldValue != path else { return }
            generation += 1
            markTask?.cancel()
            markTask = nil
            listLoading = false
            week = path.last.map { HabitWeekRead(habitID: $0, window: Self.todayAndWeek()?.window) }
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
        path = []
        week = nil
        habits = []
        nextAfter = nil
        listLoaded = false
        listLoading = false
        listIssue = nil
    }

    private func isCurrent(_ selectedID: String?, _ requestGeneration: Int) -> Bool {
        generation == requestGeneration && path.last == selectedID && isPresented && !needsSignIn && !Task.isCancelled
    }

    func loadList() async {
        let requestGeneration = generation
        guard let client, isCurrent(nil, requestGeneration), !listLoading, !listLoaded || nextAfter != nil else { return }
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
                habits.append(contentsOf: loaded.page.habits)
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

    func loadWeek(habitID: String) async {
        let requestGeneration = generation
        guard let client, let selected = week, selected.habitID == habitID,
              !selected.loading, selected.mark == nil, isCurrent(habitID, requestGeneration) else { return }
        guard let window = selected.window else {
            week?.issue = .failed
            return
        }
        week?.loading = true
        week?.issue = nil
        defer {
            if isCurrent(habitID, requestGeneration) { week?.loading = false }
        }
        await readWeek(client, habitID: habitID, window: window, generation: requestGeneration, afterMark: false)
    }

    func markToday(habitID: String) {
        guard let client, let selected = week, selected.habitID == habitID, selected.canMark,
              isCurrent(habitID, generation), habits.contains(where: { $0.id == habitID && $0.kind == .simple }),
              let today = Self.todayAndWeek() else { return }
        let command = HabitCompletionCommand(
            habitID: habitID, completionID: UUID().uuidString.lowercased(), date: today.date,
            window: today.window, generation: generation
        )
        // Reserve the command before another tap or a navigation change can occur.
        week?.mark = .saving(command)
        markTask = Task { await sendMark(command, client: client) }
    }

    func retryMark(habitID: String) {
        guard let client, case let .unconfirmed(command)? = week?.mark, command.habitID == habitID,
              isCurrent(habitID, command.generation) else { return }
        week?.mark = .saving(command)
        markTask = Task { await sendMark(command, client: client) }
    }

    private func sendMark(_ command: HabitCompletionCommand, client: HistoryClient) async {
        let habitID = command.habitID
        let requestGeneration = command.generation
        guard isCurrent(habitID, requestGeneration) else { return }
        defer {
            if isCurrent(habitID, requestGeneration) { markTask = nil }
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
        markTask = Task {
            defer {
                if isCurrent(habitID, requestGeneration) { markTask = nil }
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

    private static func todayAndWeek() -> (date: String, window: HabitCalendarWindow)? {
        #if targetEnvironment(simulator)
        if let day = PlatformStorage.habitTodayOverride,
           let window = HabitCalendar.shared.currentWeek(today: day) {
            return (day, window)
        }
        #endif
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = .current
        let today = calendar.dateComponents([.year, .month, .day], from: Date())
        guard let year = today.year, let month = today.month, let day = today.day else { return nil }
        let canonical = String(format: "%04d-%02d-%02d", locale: Locale(identifier: "en_US_POSIX"), year, month, day)
        guard let window = HabitCalendar.shared.currentWeek(today: canonical) else { return nil }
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
}

struct HabitWeekDemoScreen: View {
    let presenter: HistoryPresenter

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
            .navigationDestination(for: String.self) { habitID in
                if demo.isPresented && !demo.needsSignIn,
                   let habit = demo.habits.first(where: { $0.id == habitID }) {
                    habitWeek(demo, habit: habit)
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
            ForEach(demo.habits, id: \.id) { habit in
                NavigationLink(value: habit.id) {
                    Text(verbatim: habit.name)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .contentShape(Rectangle())
                }
                .disabled(demo.listLoading)
                .accessibilityIdentifier("habit.item.\(habit.id)")
            }
            if demo.listLoading {
                ProgressView("Загрузка привычек…")
                    .accessibilityIdentifier("habit.list.loading")
            } else if let issue = demo.listIssue {
                Text(issue == .offline ? "Привычки недоступны без связи с сервером." : "Не удалось загрузить привычки.")
                    .accessibilityIdentifier(issue == .offline ? "habit.offline" : "habit.list.error")
                Button("Повторить") { Task { await demo.loadList() } }
                    .accessibilityIdentifier("habit.list.retry")
            } else if demo.nextAfter != nil {
                Button("Ещё привычки") { Task { await demo.loadList() } }
                    .accessibilityIdentifier("habit.list.more")
            } else if demo.listLoaded && demo.habits.isEmpty {
                ContentUnavailableView("Привычек пока нет", systemImage: "list.bullet")
                    .accessibilityIdentifier("habit.empty")
            }
        }
        .accessibilityIdentifier("habit.list")
    }

    private func habitWeek(_ demo: HabitWeekDemo, habit: HabitListEntry) -> some View {
        List {
            if let week = demo.week, week.habitID == habit.id {
                if habit.kind == .simple {
                    markControls(demo, week: week)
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
                        Button("Повторить") { Task { await demo.loadWeek(habitID: habit.id) } }
                            .accessibilityIdentifier("habit.week.retry")
                    }
                } else {
                    ForEach(week.days, id: \.firstDay, content: dayRow)
                }
            }
        }
        .accessibilityIdentifier("habit.week.\(habit.id)")
        .navigationTitle(habit.name)
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .topBarTrailing) { signOut }
        }
        .task(id: habit.id) { await demo.loadWeek(habitID: habit.id) }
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
        if week.canMark {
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
            HStack {
                Text("Отметки")
                Text(verbatim: String(period.completedCount))
                    .accessibilityIdentifier("habit.count.\(date)")
                if let goal = period.goalTotal {
                    Text("Цель")
                    Text(verbatim: goal)
                        .accessibilityIdentifier("habit.goal.\(date)")
                }
            }
        }
    }
}
#endif
