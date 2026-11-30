#if DEBUG
import HistoryCore
import Observation
import SwiftUI

private let diaryPageSize: Int32 = 2

fileprivate struct DiaryEntryDraft {
    var text = ""
    var command: DiaryEntryCommand?
    var message: String?

    var hasText: Bool { text.unicodeScalars.contains { !$0.properties.isWhitespace } }
}

fileprivate struct DiaryClarificationDraft {
    let entryID: String
    var text = ""
    var command: DiaryClarificationCommand?
    var message: String?

    var hasText: Bool { text.unicodeScalars.contains { !$0.properties.isWhitespace } }
}

fileprivate struct DiaryClarificationRefresh {
    enum Phase { case reading, loaded, failed }

    let entryID: String
    var phase: Phase = .reading
}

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
    private(set) var detailGeneration = 0
    fileprivate var entryDraft: DiaryEntryDraft?
    fileprivate var clarificationDraft: DiaryClarificationDraft?
    fileprivate var clarificationRefresh: DiaryClarificationRefresh?
    var path: [String] = [] {
        didSet {
            if oldValue != path {
                detailGeneration += 1
                entryDraft = nil
                clarificationDraft = nil
                clarificationRefresh = nil
            }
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

    func isCurrent(_ requestGeneration: Int) -> Bool {
        generation == requestGeneration && isPresented && !needsSignIn && !Task.isCancelled
    }

    func updateTitle(_ title: String?, for date: String) {
        if let index = days.firstIndex(where: { $0.date == date }) {
            days[index] = DiaryDayListItem(date: date, title: title)
        }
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
        entryDraft = nil
        clarificationDraft = nil
        clarificationRefresh = nil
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
    private enum Request: Equatable {
        case entries
        case sendEntry
        case sendClarification
        case readClarification
        case saveTitle(String)
        case readTitle
    }

    private struct PendingRequest {
        let action: Request
        let generation: Int
        let detailGeneration: Int

        @MainActor
        init(_ action: Request, diary: DiaryDemo) {
            self.action = action
            generation = diary.generation
            detailGeneration = diary.detailGeneration
        }
    }

    private enum TitleNotice {
        case saved
        case unconfirmed
        case invalid
        case unavailable
        case preparationFailed
    }

    let diary: DiaryDemo
    let date: String
    let signOut: () -> Void
    @State private var entries: [DiaryDayEntry] = []
    @State private var acceptedEntries: [DiaryDayEntry] = []
    @State private var entriesNeedRefresh = false
    @State private var entrySaved = false
    @State private var title: String?
    @State private var nextAfter: String?
    @State private var loadedEntries = false
    @State private var entriesMessage: String?
    @State private var requestID = 0
    @State private var pendingRequest: PendingRequest?
    @State private var activeRequest: Request?
    @State private var editing = false
    @State private var draft = ""
    @State private var titleNotice: TitleNotice?
    @State private var titleObserved: Bool?
    @FocusState private var titleFocused: Bool
    @FocusState private var entryFocused: Bool
    @FocusState private var clarificationFocused: Bool

    @MainActor
    init(diary: DiaryDemo, date: String, signOut: @escaping () -> Void) {
        self.diary = diary
        self.date = date
        self.signOut = signOut
        _pendingRequest = State(initialValue: PendingRequest(.entries, diary: diary))
    }

    private var request: Request? { activeRequest ?? pendingRequest?.action }
    private var clarificationPending: Bool {
        diary.clarificationDraft != nil || diary.clarificationRefresh?.phase == .failed
    }

    private var canStartEditor: Bool {
        loadedEntries && request == nil && !editing && diary.entryDraft == nil && !clarificationPending
    }

    private var isSaving: Bool {
        if case .saveTitle? = request { return true }
        return false
    }

    private var visibleEntries: [DiaryDayEntry] {
        guard !acceptedEntries.isEmpty else { return entries }
        let loadedIDs = Set(entries.map(\.id))
        return acceptedEntries.filter { !loadedIDs.contains($0.id) } + entries
    }

    var body: some View {
        List {
            if let title {
                Text(verbatim: title)
                    .accessibilityIdentifier("diary.title.current")
            }
            if editing {
                titleEditor
            }
            titleFeedback
            if let draft = diary.entryDraft {
                entryEditor(draft)
            }
            if entrySaved && request == nil {
                Text("Запись сохранена.")
                    .accessibilityIdentifier("diary.entry.saved")
            }
            ForEach(visibleEntries, id: \.id) { entry in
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
                    clarificationControls(for: entry.id)
                }
            }
            if request == .entries {
                ProgressView("Загрузка записей…")
            } else if let entriesMessage {
                Text(entriesMessage)
                Button("Повторить") { enqueue(.entries) }
                    .disabled(request != nil || clarificationPending)
            } else if nextAfter != nil {
                Button {
                    enqueue(.entries)
                } label: {
                    Text("Ещё записи")
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .contentShape(Rectangle())
                }
                .disabled(request != nil || clarificationPending)
                .accessibilityIdentifier("diary.entries.more")
            } else if loadedEntries && visibleEntries.isEmpty {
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
            ToolbarItem(placement: .topBarTrailing) {
                Button("Изменить заголовок", systemImage: "pencil") {
                    guard canStartEditor else { return }
                    draft = title ?? ""
                    titleNotice = nil
                    titleObserved = nil
                    editing = true
                }
                .disabled(!canStartEditor)
                .accessibilityIdentifier("diary.title.edit")
            }
            ToolbarItem(placement: .topBarTrailing) {
                Button("Добавить запись", systemImage: "plus") {
                    guard canStartEditor else { return }
                    entrySaved = false
                    diary.entryDraft = DiaryEntryDraft()
                }
                .labelStyle(.iconOnly)
                .disabled(!canStartEditor)
                .accessibilityIdentifier("diary.entry.add")
            }
        }
        .task(id: requestID) { [requestID] in await performRequest(requestID) }
    }

    private func entryEditor(_ draft: DiaryEntryDraft) -> some View {
        Section("Новая запись") {
            TextField("Текст записи", text: Binding(
                get: { diary.entryDraft?.text ?? "" },
                set: { value in
                    guard request == nil, var current = diary.entryDraft, current.command == nil else { return }
                    current.text = value
                    current.message = nil
                    diary.entryDraft = current
                }
            ), axis: .vertical)
            .lineLimit(2...4)
            .focused($entryFocused)
            .disabled(request != nil || draft.command != nil)
            .accessibilityIdentifier("diary.entry.field")

            if request == .sendEntry {
                ProgressView("Сохранение записи…")
                    .accessibilityIdentifier("diary.entry.saving")
            } else if draft.command != nil {
                Text("Сохранение записи не подтверждено.")
                    .accessibilityIdentifier("diary.entry.unconfirmed")
                Button(action: submitEntry) {
                    Text("Повторить сохранение записи")
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .contentShape(Rectangle())
                }
                .disabled(request != nil)
                .accessibilityIdentifier("diary.entry.retry")
            } else {
                if let message = draft.message { Text(message) }
                Button(action: submitEntry) {
                    Text("Сохранить запись")
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .contentShape(Rectangle())
                }
                .disabled(request != nil || !draft.hasText)
                .accessibilityIdentifier("diary.entry.save")
                Button("Отмена", role: .cancel) { diary.entryDraft = nil }
                    .disabled(request != nil)
            }
        }
    }

    private func submitEntry() {
        guard let draft = diary.entryDraft, draft.hasText else { return }
        entryFocused = false
        enqueue(.sendEntry)
    }

    @ViewBuilder
    private func clarificationControls(for entryID: String) -> some View {
        if let editor = diary.clarificationDraft, editor.entryID == entryID {
            clarificationEditor(editor)
        } else {
            if let refresh = diary.clarificationRefresh, refresh.entryID == entryID {
                Text("Уточнение сохранено.")
                    .accessibilityIdentifier("diary.clarification.saved")
                if refresh.phase == .reading {
                    ProgressView("Чтение событий…")
                        .accessibilityIdentifier("diary.clarification.reading")
                } else if refresh.phase == .failed {
                    Text("Не удалось перечитать события.")
                        .accessibilityIdentifier("diary.clarification.refreshFailed")
                    Button {
                        enqueue(.readClarification)
                    } label: {
                        Text("Перечитать события")
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .contentShape(Rectangle())
                    }
                    .disabled(request != nil)
                    .accessibilityIdentifier("diary.clarification.reload")
                }
            }
            Button {
                guard canStartEditor else { return }
                diary.clarificationRefresh = nil
                diary.clarificationDraft = DiaryClarificationDraft(entryID: entryID)
            } label: {
                Text("Добавить уточнение")
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .contentShape(Rectangle())
            }
            .disabled(!canStartEditor)
            .accessibilityIdentifier("diary.clarification.add.\(entryID)")
        }
    }

    private func clarificationEditor(_ editor: DiaryClarificationDraft) -> some View {
        VStack(alignment: .leading) {
            TextField("Подтверждённое событие", text: Binding(
                get: { diary.clarificationDraft?.text ?? "" },
                set: { value in
                    guard request == nil, var current = diary.clarificationDraft,
                        current.entryID == editor.entryID, current.command == nil else { return }
                    current.text = value
                    current.message = nil
                    diary.clarificationDraft = current
                }
            ), axis: .vertical)
            .lineLimit(2...4)
            .focused($clarificationFocused)
            .disabled(request != nil || editor.command != nil)
            .accessibilityIdentifier("diary.clarification.field")

            if request == .sendClarification {
                ProgressView("Сохранение уточнения…")
                    .accessibilityIdentifier("diary.clarification.saving")
            } else if editor.command != nil {
                Text("Сохранение уточнения не подтверждено.")
                    .accessibilityIdentifier("diary.clarification.unconfirmed")
                Button("Повторить сохранение уточнения", action: submitClarification)
                    .disabled(request != nil)
                    .accessibilityIdentifier("diary.clarification.retry")
            } else {
                if let message = editor.message { Text(message) }
                Button("Сохранить уточнение", action: submitClarification)
                    .disabled(request != nil || !editor.hasText)
                    .accessibilityIdentifier("diary.clarification.save")
                Button("Отмена", role: .cancel) {
                    guard request == nil, diary.clarificationDraft?.entryID == editor.entryID,
                        diary.clarificationDraft?.command == nil else { return }
                    diary.clarificationDraft = nil
                }
                .disabled(request != nil)
            }
        }
        .buttonStyle(.borderless)
    }

    private func submitClarification() {
        guard diary.clarificationDraft?.hasText == true else { return }
        clarificationFocused = false
        enqueue(.sendClarification)
    }

    private var titleEditor: some View {
        Section("Заголовок") {
            TextField("Заголовок", text: $draft, axis: .vertical)
                .lineLimit(1...3)
                .focused($titleFocused)
                .disabled(request != nil)
                .accessibilityIdentifier("diary.title.field")
            Button {
                titleFocused = false
                enqueue(.saveTitle(draft))
            } label: {
                Text("Сохранить")
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .contentShape(Rectangle())
            }
            .disabled(request != nil || draft.unicodeScalars.allSatisfy { $0.properties.isWhitespace })
            .accessibilityIdentifier("diary.title.save")
        }
    }

    @ViewBuilder
    private var titleFeedback: some View {
        if isSaving {
            ProgressView("Сохранение заголовка…")
                .accessibilityIdentifier("diary.title.saving")
        } else {
            switch titleNotice {
            case .saved:
                Text("Заголовок сохранён.")
                    .accessibilityIdentifier("diary.title.saved")
            case .unconfirmed:
                Text("Сохранение не подтверждено.")
                    .accessibilityIdentifier("diary.title.unconfirmed")
                Button {
                    titleFocused = false
                    enqueue(.readTitle)
                } label: {
                    Text("Прочитать текущий заголовок")
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .contentShape(Rectangle())
                }
                .disabled(request != nil)
                .accessibilityIdentifier("diary.title.reload")
                if request == .readTitle {
                    ProgressView("Чтение заголовка…")
                } else if let titleObserved {
                    if titleObserved {
                        Text("Текущий заголовок прочитан с сервера.")
                            .accessibilityIdentifier("diary.title.observed")
                    } else {
                        Text("Не удалось прочитать текущий заголовок.")
                    }
                }
            case .invalid:
                Text("Проверьте заголовок.")
            case .unavailable:
                Text("День недоступен.")
            case .preparationFailed:
                Text("Не удалось подготовить заголовок к сохранению.")
            case nil:
                EmptyView()
            }
        }
    }

    private func enqueue(_ request: Request) {
        guard self.request == nil, request != .entries || !clarificationPending else { return }
        pendingRequest = PendingRequest(request, diary: diary)
        requestID += 1
    }

    private func performRequest(_ id: Int) async {
        guard let client = diary.client, id == requestID, let pendingRequest else { return }
        func isCurrent() -> Bool {
            diary.isCurrent(pendingRequest.generation)
                && diary.detailGeneration == pendingRequest.detailGeneration && diary.path.last == date
        }
        guard isCurrent() else { return }
        // Consume this action before the first await so a view task cannot replay it.
        let action = pendingRequest.action
        activeRequest = action
        self.pendingRequest = nil
        defer {
            if isCurrent() { activeRequest = nil }
        }
        switch action {
        case .entries, .readTitle:
            await readDay(client: client, titleOnly: action == .readTitle, isCurrent: isCurrent)
        case .sendEntry:
            await sendEntry(client: client, isCurrent: isCurrent)
        case .sendClarification:
            await sendClarification(client: client, isCurrent: isCurrent)
        case .readClarification:
            await readClarification(client: client, isCurrent: isCurrent)
        case let .saveTitle(value):
            await saveTitle(value, client: client, isCurrent: isCurrent)
        }
    }

    private func readDay(client: HistoryClient, titleOnly: Bool, isCurrent: () -> Bool) async {
        guard isCurrent() else { return }
        if !titleOnly { entriesMessage = nil }
        let after = titleOnly || entriesNeedRefresh ? nil : nextAfter
        let result = try? await client.diaryDay(date: date, after: after, limit: diaryPageSize)
        guard isCurrent() else { return }
        switch result {
        case let loaded as DiaryDayResult.Loaded:
            title = loaded.page.title
            diary.updateTitle(title, for: date)
            if titleOnly {
                titleObserved = true
            } else {
                if entriesNeedRefresh {
                    entries = loaded.page.entries
                    entriesNeedRefresh = false
                } else {
                    entries.append(contentsOf: loaded.page.entries)
                }
                nextAfter = loaded.page.nextAfter
                loadedEntries = true
            }
        case is DiaryDayResult.AuthRequired:
            diary.requireSignIn()
        default:
            if titleOnly {
                titleObserved = false
            } else if result is DiaryDayResult.Offline {
                entriesMessage = "Записи недоступны без связи с сервером."
            } else {
                entriesMessage = "Не удалось загрузить записи."
            }
        }
    }

    private func sendEntry(client: HistoryClient, isCurrent: () -> Bool) async {
        guard isCurrent(), var draft = diary.entryDraft else { return }
        let command: DiaryEntryCommand
        if let prepared = draft.command {
            command = prepared
        } else {
            let preparation = try? await client.prepareDiaryEntry(
                date: date, entryId: UUID().uuidString.lowercased(), transcript: draft.text, events: []
            )
            guard isCurrent() else { return }
            switch preparation {
            case let ready as DiaryEntryPreparationResult.Ready:
                command = ready.command
            case is DiaryEntryPreparationResult.AuthRequired:
                diary.requireSignIn()
                return
            default:
                draft.message = "Не удалось подготовить запись. Проверьте текст."
                diary.entryDraft = draft
                return
            }
        }
        let result = try? await client.sendDiaryEntry(command: command)
        guard isCurrent() else { return }
        switch result {
        case let accepted as DiaryEntryWriteResult.Accepted:
            diary.entryDraft = nil
            entrySaved = true
            acceptedEntries.insert(accepted.entry, at: 0)
            entriesNeedRefresh = true
            await readDay(client: client, titleOnly: false, isCurrent: isCurrent)
        case is DiaryEntryWriteResult.AuthRequired, is DiaryEntryWriteResult.StaleCommand:
            diary.requireSignIn()
        case is DiaryEntryWriteResult.InvalidRequest, is DiaryEntryWriteResult.IdReused:
            draft.command = nil
            draft.message = "Сервер отклонил запись. Проверьте текст и сохраните снова."
            diary.entryDraft = draft
        default:
            draft.command = command
            diary.entryDraft = draft
        }
    }

    private func sendClarification(client: HistoryClient, isCurrent: () -> Bool) async {
        guard isCurrent(), var editor = diary.clarificationDraft else { return }
        let command: DiaryClarificationCommand
        if let prepared = editor.command {
            command = prepared
        } else {
            let preparation = try? await client.prepareDiaryClarification(
                date: date, entryId: editor.entryID, clarificationId: UUID().uuidString.lowercased(), event: editor.text
            )
            guard isCurrent() else { return }
            switch preparation {
            case let ready as DiaryClarificationPreparationResult.Ready:
                command = ready.command
            case is DiaryClarificationPreparationResult.AuthRequired:
                diary.requireSignIn()
                return
            default:
                editor.message = "Не удалось подготовить уточнение. Проверьте текст."
                diary.clarificationDraft = editor
                return
            }
        }

        let result = try? await client.sendDiaryClarification(command: command)
        guard isCurrent() else { return }
        switch result {
        case is DiaryClarificationResult.Accepted:
            diary.clarificationDraft = nil
            diary.clarificationRefresh = DiaryClarificationRefresh(entryID: editor.entryID)
            await readClarification(client: client, isCurrent: isCurrent)
        case is DiaryClarificationResult.AuthRequired, is DiaryClarificationResult.StaleCommand:
            diary.requireSignIn()
        case is DiaryClarificationResult.Unavailable:
            editor.command = nil
            editor.message = "Эта запись недоступна."
            diary.clarificationDraft = editor
        case is DiaryClarificationResult.InvalidRequest, is DiaryClarificationResult.IdReused:
            editor.command = nil
            editor.message = "Сервер отклонил уточнение. Проверьте текст и сохраните снова."
            diary.clarificationDraft = editor
        default:
            editor.command = command
            diary.clarificationDraft = editor
        }
    }

    private func readClarification(client: HistoryClient, isCurrent: () -> Bool) async {
        guard isCurrent(), var refresh = diary.clarificationRefresh else { return }
        refresh.phase = .reading
        diary.clarificationRefresh = refresh
        let entryID = refresh.entryID
        // Start just before the chosen entry without disturbing the current page or its cursor.
        var after = visibleEntries.lazy.map(\.id).filter { $0 < entryID }.max()
        while isCurrent() {
            let result = try? await client.diaryDay(date: date, after: after, limit: diaryPageSize)
            guard isCurrent() else { return }
            if result is DiaryDayResult.AuthRequired {
                diary.requireSignIn()
                return
            }
            guard let loaded = result as? DiaryDayResult.Loaded else { break }
            if let updated = loaded.page.entries.first(where: { $0.id == entryID }) {
                if let index = entries.firstIndex(where: { $0.id == entryID }) {
                    entries[index] = updated
                }
                if let index = acceptedEntries.firstIndex(where: { $0.id == entryID }) {
                    acceptedEntries[index] = updated
                }
                title = loaded.page.title
                diary.updateTitle(title, for: date)
                refresh.phase = .loaded
                diary.clarificationRefresh = refresh
                return
            }
            guard let next = loaded.page.nextAfter, next < entryID else { break }
            after = next
        }
        guard isCurrent() else { return }
        refresh.phase = .failed
        diary.clarificationRefresh = refresh
    }

    private func saveTitle(_ value: String, client: HistoryClient, isCurrent: () -> Bool) async {
        guard isCurrent() else { return }
        let preparation = try? await client.prepareDiaryDayTitle(date: date, title: value)
        guard isCurrent() else { return }
        titleObserved = nil
        switch preparation {
        case let ready as DiaryDayTitlePreparationResult.Ready:
            let result = try? await client.sendDiaryDayTitle(command: ready.command)
            guard isCurrent() else { return }
            switch result {
            case let accepted as DiaryDayTitleWriteResult.Accepted:
                title = accepted.title
                diary.updateTitle(accepted.title, for: date)
                titleNotice = .saved
                editing = false
                draft = ""
            case is DiaryDayTitleWriteResult.AuthRequired, is DiaryDayTitleWriteResult.StaleCommand:
                diary.requireSignIn()
            case is DiaryDayTitleWriteResult.InvalidRequest:
                titleNotice = .invalid
            case is DiaryDayTitleWriteResult.Unavailable:
                titleNotice = .unavailable
            default:
                titleNotice = .unconfirmed
            }
        case is DiaryDayTitlePreparationResult.AuthRequired:
            diary.requireSignIn()
        case is DiaryDayTitlePreparationResult.InvalidRequest:
            titleNotice = .invalid
        default:
            titleNotice = .preparationFailed
        }
    }
}
#endif
