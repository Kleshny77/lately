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

struct HabitWeekRead {
    let habitID: String
    let window: HabitCalendarWindow?
    var days: [HabitHistoryPeriod] = []
    var loading = false
    var issue: HabitReadIssue?
}

@MainActor
@Observable
final class HabitWeekDemo {
    private let client: HistoryClient?
    private var generation = 0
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
            listLoading = false
            week = path.last.map { HabitWeekRead(habitID: $0, window: Self.currentWindow()) }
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
              !selected.loading, isCurrent(habitID, requestGeneration) else { return }
        guard let window = selected.window else {
            week?.issue = .failed
            return
        }
        week?.loading = true
        week?.issue = nil
        defer {
            if isCurrent(habitID, requestGeneration) { week?.loading = false }
        }

        do {
            let result = try await client.habitHistory(
                habitId: habitID, from: window.from, to: window.to, grouping: window.grouping
            )
            guard isCurrent(habitID, requestGeneration) else { return }
            switch result {
            case let loaded as HabitHistoryResult.Loaded:
                if Self.matchesWeek(loaded.history.periods, window: window) {
                    week?.days = loaded.history.periods
                } else {
                    week?.issue = .failed
                }
            case is HabitHistoryResult.AuthRequired:
                requireSignIn()
            case is HabitHistoryResult.Unavailable:
                week?.issue = .unavailable
            case is HabitHistoryResult.Offline:
                week?.issue = .offline
            default:
                week?.issue = .failed
            }
        } catch {
            if isCurrent(habitID, requestGeneration) { week?.issue = .failed }
        }
    }

    private static func currentWindow() -> HabitCalendarWindow? {
        #if targetEnvironment(simulator)
        if let day = PlatformStorage.habitTodayOverride,
           let window = HabitCalendar.shared.currentWeek(today: day) {
            return window
        }
        #endif
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = .current
        let today = calendar.dateComponents([.year, .month, .day], from: Date())
        guard let year = today.year, let month = today.month, let day = today.day else { return nil }
        let canonical = String(format: "%04d-%02d-%02d", locale: Locale(identifier: "en_US_POSIX"), year, month, day)
        return HabitCalendar.shared.currentWeek(today: canonical)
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
