#if DEBUG
import HistoryCore
import Observation
import SwiftUI

private let diaryPageSize: Int32 = 2

@MainActor
@Observable
final class DiaryDemo {
    let client: HistoryClient?
    private(set) var isPresented = false
    private(set) var needsSignIn = false
    private(set) var generation = 0
    private(set) var days: [DiaryDayListItem] = []
    private(set) var nextBefore: String?
    private(set) var loaded = false
    private(set) var loading = false
    private(set) var message: String?
    var path: [String] = []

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

    func isCurrent(_ requestGeneration: Int) -> Bool {
        generation == requestGeneration && isPresented && !needsSignIn && !Task.isCancelled
    }

    func loadDays() async {
        let requestGeneration = generation
        guard let client, isCurrent(requestGeneration), !loading, !loaded || nextBefore != nil else { return }
        loading = true
        message = nil
        defer {
            if isCurrent(requestGeneration) { loading = false }
        }

        do {
            let result = try await client.diaryDays(before: nextBefore, limit: diaryPageSize)
            guard isCurrent(requestGeneration) else { return }
            switch result {
            case let loadedPage as DiaryDaysResult.Loaded:
                days.append(contentsOf: loadedPage.page.days)
                nextBefore = loadedPage.page.nextBefore
                loaded = true
            case is DiaryDaysResult.AuthRequired:
                requireSignIn()
            case is DiaryDaysResult.Offline:
                message = "Дневник недоступен без связи с сервером."
            default:
                message = "Не удалось загрузить дни."
            }
        } catch {
            if isCurrent(requestGeneration) { message = "Не удалось загрузить дни." }
        }
    }

    private func clear() {
        generation += 1
        path = []
        days = []
        nextBefore = nil
        loaded = false
        loading = false
        message = nil
    }
}

struct DiaryDemoScreen: View {
    let presenter: HistoryPresenter

    var body: some View {
        @Bindable var diary = presenter.diary
        NavigationStack(path: $diary.path) {
            Group {
                if diary.needsSignIn {
                    ContentUnavailableView("Войдите снова, чтобы открыть дневник", systemImage: "lock")
                } else if diary.isPresented {
                    days(diary)
                }
            }
            .navigationTitle("Дневник")
            .navigationDestination(for: String.self) { date in
                if diary.isPresented && !diary.needsSignIn {
                    DiaryDayScreen(diary: diary, date: date, signOut: signOut)
                }
            }
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Закрыть") { diary.close() }
                        .accessibilityIdentifier("diary.close")
                }
                ToolbarItem(placement: .topBarTrailing) {
                    Button("Выйти", role: .destructive, action: signOut)
                        .accessibilityIdentifier("diary.signOut")
                }
            }
        }
        .task { await diary.loadDays() }
    }

    private func days(_ diary: DiaryDemo) -> some View {
        List {
            ForEach(diary.days, id: \.date) { day in
                NavigationLink(value: day.date) {
                    VStack(alignment: .leading) {
                        Text(verbatim: day.date)
                        if let title = day.title {
                            Text(verbatim: title)
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .contentShape(Rectangle())
                }
                .accessibilityIdentifier("diary.day.\(day.date)")
            }
            if diary.loaded && diary.days.isEmpty {
                ContentUnavailableView("Дневник пуст", systemImage: "book.closed")
                    .accessibilityIdentifier("diary.empty")
            }
            if diary.loading {
                ProgressView("Загрузка дней…")
                    .accessibilityIdentifier("diary.loading")
            } else {
                if let message = diary.message {
                    Text(message)
                    Button("Повторить") { Task { await diary.loadDays() } }
                } else if diary.nextBefore != nil {
                    Button {
                        Task { await diary.loadDays() }
                    } label: {
                        Text("Более ранние дни")
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .contentShape(Rectangle())
                    }
                    .accessibilityIdentifier("diary.more")
                }
            }
        }
        .accessibilityIdentifier("diary.list")
    }

    private func signOut() {
        Task { await presenter.signOut() }
    }
}

private struct DiaryDayScreen: View {
    let diary: DiaryDemo
    let date: String
    let signOut: () -> Void
    @State private var entries: [DiaryDayEntry] = []
    @State private var title: String?
    @State private var nextAfter: String?
    @State private var pageRequest = 0
    @State private var loading = true
    @State private var message: String?

    var body: some View {
        List {
            if let title {
                Text(verbatim: title)
            }
            ForEach(entries, id: \.id) { entry in
                Section {
                    Text(verbatim: entry.transcript)
                        .accessibilityIdentifier("diary.transcript.\(entry.id)")
                    if !entry.events.isEmpty {
                        Text("Подтверждённые события").font(.subheadline)
                        ForEach(Array(entry.events.enumerated()), id: \.offset) { index, event in
                            Text(verbatim: event)
                                .accessibilityIdentifier("diary.event.\(entry.id).\(index)")
                        }
                    }
                }
            }
            if loading {
                ProgressView("Загрузка записей…")
            } else if let message {
                Text(message)
                Button("Повторить", action: requestNextPage)
            } else if nextAfter != nil {
                Button(action: requestNextPage) {
                    Text("Ещё записи")
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .contentShape(Rectangle())
                }
                .accessibilityIdentifier("diary.entries.more")
            } else if entries.isEmpty {
                Text("За этот день нет записей.")
            }
        }
        .accessibilityIdentifier("diary.detail.\(date)")
        .navigationTitle(date)
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .topBarTrailing) {
                Button("Выйти", role: .destructive, action: signOut)
                    .accessibilityIdentifier("diary.signOut")
            }
        }
        .task(id: pageRequest) { await loadEntries() }
    }

    private func requestNextPage() {
        guard !loading else { return }
        loading = true
        message = nil
        pageRequest += 1
    }

    private func loadEntries() async {
        let requestGeneration = diary.generation
        guard let client = diary.client, diary.isCurrent(requestGeneration) else { return }
        defer {
            if diary.isCurrent(requestGeneration) { loading = false }
        }

        do {
            let result = try await client.diaryDay(date: date, after: nextAfter, limit: diaryPageSize)
            guard diary.isCurrent(requestGeneration) else { return }
            switch result {
            case let loadedPage as DiaryDayResult.Loaded:
                entries.append(contentsOf: loadedPage.page.entries)
                title = loadedPage.page.title
                nextAfter = loadedPage.page.nextAfter
            case is DiaryDayResult.AuthRequired:
                diary.requireSignIn()
            case is DiaryDayResult.Offline:
                message = "Записи недоступны без связи с сервером."
            default:
                message = "Не удалось загрузить записи."
            }
        } catch {
            if diary.isCurrent(requestGeneration) { message = "Не удалось загрузить записи." }
        }
    }
}
#endif
