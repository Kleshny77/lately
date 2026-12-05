#if DEBUG
import Foundation
import HistoryCore
import Observation
import SwiftUI

@MainActor
@Observable
final class MainSleepDemo {
    enum NightState {
        case loading
        case loaded(FoodDayNightSnapshot)
        case failed(String)
    }

    enum LocalState {
        case waiting
        case loading
        case loaded([MainSleepEpisode])
        case warning(String)
    }

    enum OverviewState {
        case loading
        case loaded(FoodDayOverview)
        case failed(String)
    }

    private let client: HistoryClient?
    @ObservationIgnored private var task: Task<Void, Never>?
    @ObservationIgnored private var generation = 0
    private var retryCommand: FoodDayNightCommand?
    private(set) var isPresented = false
    private(set) var needsSignIn = false
    private(set) var isWorking = false
    private(set) var date = Date.now
    private(set) var timeZone = TimeZone.current
    private(set) var night: NightState = .loading
    private(set) var overview: OverviewState = .loading
    private(set) var local: LocalState = .waiting
    private(set) var selected: MainSleepEpisode?
    private(set) var notice: String?

    init(client: HistoryClient?) {
        self.client = client
    }

    var day: MainSleepDay? { MainSleepDay(selection: date, timeZone: timeZone) }
    var hasPendingWrite: Bool { retryCommand != nil }
    var canRead: Bool { snapshot != nil && !isWorking && !hasPendingWrite }
    var canConfirm: Bool { canRead && selected != nil }
    var canRevoke: Bool { canRead && snapshot?.interval != nil }

    private var snapshot: FoodDayNightSnapshot? {
        if case let .loaded(value) = night { return value }
        return nil
    }

    func open() {
        guard !isPresented, !needsSignIn else { return }
        timeZone = .current
        date = .now
        isPresented = true
        refresh()
    }

    func close() {
        clearWork()
        isPresented = false
        night = .loading
    }

    func requireSignIn() {
        clearWork()
        night = .loading
        needsSignIn = true
    }

    func didSignIn() {
        close()
        needsSignIn = false
    }

    func selectDate(_ newDate: Date) {
        guard let day, !day.calendar.isDate(newDate, inSameDayAs: date) else { return }
        date = newDate
        refresh()
    }

    func refresh() {
        guard isPresented, !needsSignIn else { return }
        clearWork()
        night = .loading
        guard let client, let day else {
            night = .failed("Не удалось открыть выбранную дату.")
            return
        }
        run { request in await self.loadDay(client: client, day: day.date, request: request) }
    }

    func pause() {
        guard isPresented, !needsSignIn else { return }
        clearWork()
        night = .loading
    }

    func resume() {
        guard case .loading = night, !isWorking else { return }
        refresh()
    }

    func readSleep() {
        guard canRead, let day else { return }
        selected = nil
        notice = nil
        local = .loading
        run { request in
            do {
                let episodes = try await MainSleepReader().episodes(for: day, requestingAccess: true)
                guard self.isCurrent(request) else { return }
                self.local = .loaded(episodes)
            } catch {
                guard self.isCurrent(request) else { return }
                self.reportReadError(error)
            }
        }
    }

    func select(_ episode: MainSleepEpisode) {
        guard canRead, case let .loaded(episodes) = local, episodes.contains(episode) else { return }
        selected = episode
        notice = nil
    }

    func confirm() {
        guard canConfirm, let client, let snapshot, let selected, let day else { return }
        notice = nil
        run { request in
            do {
                let current = try await MainSleepReader().episodes(for: day, requestingAccess: false)
                guard self.isCurrent(request) else { return }
                guard current.contains(selected) else {
                    self.selected = nil
                    self.local = .loaded(current)
                    self.notice = "Выбранный сон изменился. Проверьте записи и выберите снова."
                    return
                }
                let interval = FoodDayNightInterval(
                    startsAt: sleepTimestamp(selected.startsAt), wakesAt: sleepTimestamp(selected.wakesAt),
                    timeZone: day.timeZone.identifier
                )
                await self.prepareAndSend(client: client, snapshot: snapshot, interval: interval, request: request)
            } catch {
                guard self.isCurrent(request) else { return }
                self.reportReadError(error)
            }
        }
    }

    func revoke() {
        guard canRevoke, let client, let snapshot else { return }
        notice = nil
        run { request in
            await self.prepareAndSend(client: client, snapshot: snapshot, interval: nil, request: request)
        }
    }

    func retryWrite() {
        guard !isWorking, let client, let retryCommand, let snapshot else { return }
        notice = nil
        run { request in
            await self.send(client: client, command: retryCommand, day: snapshot.date, request: request)
        }
    }

    private func loadDay(client: HistoryClient, day: String, request: Int) async {
        let result = try? await client.loadFoodDayNight(date: day)
        guard isCurrent(request) else { return }
        switch result {
        case let loaded as FoodDayNightReadResult.Loaded:
            night = .loaded(loaded.snapshot)
        case is FoodDayNightReadResult.AuthRequired:
            requireSignIn()
        case is FoodDayNightReadResult.Offline:
            night = .failed("Основная ночь недоступна без связи с сервером.")
        default:
            night = .failed("Не удалось загрузить основную ночь.")
        }
        await loadOverview(client: client, day: day, request: request)
    }

    private func loadOverview(client: HistoryClient, day: String, request: Int) async {
        guard isCurrent(request) else { return }
        let result = try? await client.loadFoodDayOverview(date: day)
        guard isCurrent(request) else { return }
        switch result {
        case let loaded as FoodDayOverviewResult.Loaded:
            overview = .loaded(loaded.overview)
        case is FoodDayOverviewResult.AuthRequired:
            requireSignIn()
        case is FoodDayOverviewResult.Offline:
            overview = .failed("Пищевой день недоступен без связи с сервером.")
        default:
            overview = .failed("Не удалось загрузить пищевой день.")
        }
    }

    private func prepareAndSend(
        client: HistoryClient, snapshot: FoodDayNightSnapshot, interval: FoodDayNightInterval?, request: Int
    ) async {
        let result = try? await client.prepareFoodDayNight(snapshot: snapshot, interval: interval)
        guard isCurrent(request) else { return }
        switch result {
        case let ready as FoodDayNightPreparationResult.Ready:
            await send(client: client, command: ready.command, day: snapshot.date, request: request)
        case is FoodDayNightPreparationResult.AuthRequired:
            requireSignIn()
        case is FoodDayNightPreparationResult.StaleCommand:
            await reloadAfterConflict(client: client, day: snapshot.date, request: request)
        case is FoodDayNightPreparationResult.InvalidRequest:
            notice = "Проверьте время и часовой пояс выбранной ночи."
        default:
            notice = "Не удалось подготовить изменение."
        }
    }

    private func send(client: HistoryClient, command: FoodDayNightCommand, day: String, request: Int) async {
        guard isCurrent(request) else { return }
        overview = .loading
        let result = try? await client.sendFoodDayNight(command: command)
        guard isCurrent(request) else { return }
        switch result {
        case let accepted as FoodDayNightWriteResult.Accepted:
            clearSelection()
            night = .loaded(accepted.snapshot)
            notice = accepted.snapshot.interval == nil ? "Подтверждение отозвано." : "Основная ночь сохранена."
            await loadOverview(client: client, day: day, request: request)
        case is FoodDayNightWriteResult.Conflict, is FoodDayNightWriteResult.StaleCommand:
            await reloadAfterConflict(client: client, day: day, request: request)
        case is FoodDayNightWriteResult.AuthRequired:
            requireSignIn()
        case is FoodDayNightWriteResult.InvalidRequest:
            retryCommand = nil
            notice = "Сервер отклонил изменение. Проверьте время и часовой пояс."
            await loadOverview(client: client, day: day, request: request)
        default:
            retryCommand = command
            notice = "Сервер не подтвердил изменение. Можно повторить запрос или обновить данные."
            overview = .failed("Обновите пищевой день после проверки отправки.")
        }
    }

    private func reloadAfterConflict(client: HistoryClient, day: String, request: Int) async {
        clearSelection()
        notice = "Данные на сервере изменились. Проверьте их и подтвердите снова."
        night = .loading
        overview = .loading
        await loadDay(client: client, day: day, request: request)
    }

    private func reportReadError(_ error: Error) {
        selected = nil
        switch error {
        case MainSleepReadError.unavailable:
            local = .warning("«Здоровье» недоступно на этом устройстве.")
        case MainSleepReadError.incompleteHistory:
            local = .warning("Не удалось подтвердить, что история сна за эту дату полная.")
        default:
            local = .warning("Не удалось прочитать записи сна.")
        }
    }

    private func run(_ action: @escaping @MainActor (Int) async -> Void) {
        let request = generation
        isWorking = true
        task = Task {
            guard isCurrent(request) else { return }
            await action(request)
            guard isCurrent(request) else { return }
            task = nil
            isWorking = false
        }
    }

    private func isCurrent(_ request: Int) -> Bool {
        request == generation && isPresented && !needsSignIn && !Task.isCancelled
    }

    private func clearSelection() {
        retryCommand = nil
        selected = nil
        local = .waiting
    }

    private func clearWork() {
        generation &+= 1
        task?.cancel()
        task = nil
        isWorking = false
        notice = nil
        overview = .loading
        clearSelection()
    }
}

struct MainSleepDemoScreen: View {
    let presenter: HistoryPresenter
    @Environment(\.scenePhase) private var scenePhase

    private var demo: MainSleepDemo { presenter.mainSleep }

    var body: some View {
        NavigationStack {
            Group {
                if demo.needsSignIn {
                    ContentUnavailableView("Войдите снова", systemImage: "lock")
                        .accessibilityIdentifier("mainSleep.authRequired")
                } else if let day = demo.day {
                    Form {
                        Section {
                            DatePicker("Дата подъёма", selection: Binding(get: { demo.date }, set: demo.selectDate),
                                       in: ...Date.now, displayedComponents: .date)
                                .accessibilityIdentifier("mainSleep.date")
                            LabeledContent("Часовой пояс", value: day.timeZone.identifier)
                        }
                        accountNight
                        localSleep(in: day.timeZone)
                        if let notice = demo.notice {
                            Section {
                                Text(notice).accessibilityIdentifier("mainSleep.notice")
                                if demo.hasPendingWrite {
                                    Button("Повторить отправку") { demo.retryWrite() }
                                        .disabled(demo.isWorking)
                                        .accessibilityIdentifier("mainSleep.retry")
                                }
                            }
                        }
                        foodDayOverview(in: day.timeZone)
                    }
                    .environment(\.calendar, day.calendar)
                    .environment(\.timeZone, day.timeZone)
                }
            }
            .navigationTitle("Основная ночь")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Готово") { demo.close() }
                        .accessibilityIdentifier("mainSleep.close")
                }
                ToolbarItemGroup(placement: .topBarTrailing) {
                    Button("Обновить", systemImage: "arrow.clockwise") { demo.refresh() }
                        .disabled(demo.needsSignIn)
                        .accessibilityIdentifier("mainSleep.refresh")
                    Button("Выйти", role: .destructive) { Task { await presenter.signOut() } }
                        .disabled(presenter.isBusy)
                        .accessibilityIdentifier("mainSleep.signOut")
                }
            }
        }
        .onChange(of: scenePhase) { _, phase in
            if phase == .background { demo.pause() }
            if phase == .active { demo.resume() }
        }
    }

    private var accountNight: some View {
        Section("Подтверждено в аккаунте") {
            switch demo.night {
            case .loading:
                ProgressView("Загружаю основную ночь")
                    .accessibilityIdentifier("mainSleep.loading")
            case let .failed(message):
                Text(message).accessibilityIdentifier("mainSleep.error")
            case let .loaded(snapshot):
                if let interval = snapshot.interval {
                    let zone = TimeZone(identifier: interval.timeZone) ?? .gmt
                    LabeledContent("Засыпание", value: sleepLabel(interval.startsAt, in: zone))
                        .accessibilityIdentifier("mainSleep.startsAt")
                    LabeledContent("Подъём", value: sleepLabel(interval.wakesAt, in: zone))
                        .accessibilityIdentifier("mainSleep.wakesAt")
                    Button("Отозвать подтверждение", role: .destructive) { demo.revoke() }
                        .disabled(!demo.canRevoke)
                        .accessibilityIdentifier("mainSleep.revoke")
                } else {
                    Text("Основная ночь ещё не подтверждена.")
                        .accessibilityIdentifier("mainSleep.empty")
                }
            }
        }
    }

    private func foodDayOverview(in zone: TimeZone) -> some View {
        Section("Пищевой день") {
            switch demo.overview {
            case .loading:
                ProgressView("Загружаю список и итоги")
            case let .failed(message):
                Text(message).accessibilityIdentifier("foodDayOverview.error")
            case let .loaded(overview):
                let summary = overview.summary
                LabeledContent("Дата", value: summary.date)
                LabeledContent("Приёмы", value: summary.mealCount.formatted())
                let energy = summary.knownEnergyKcal.map {
                    foodDayCoverage("\($0) ккал", known: summary.mealsWithEnergy, total: summary.mealCount)
                }
                let protein = summary.totalProteinMg.map {
                    foodDayCoverage(foodDayProtein($0.min, $0.max, estimated: summary.estimatedProteinMg != nil),
                                    known: summary.mealsWithProtein + summary.mealsWithEstimatedProtein,
                                    total: summary.mealCount)
                }
                LabeledContent("Калории", value: energy ?? "Нет данных")
                LabeledContent("Белок", value: protein ?? "Нет данных")
                    .accessibilityIdentifier("foodDayOverview.protein")
                if overview.preferences.timeZone == nil && overview.meals.contains(where: {
                    $0.consumedAt != nil && $0.basis == .recordedDate
                }) {
                    Text("Чтобы считать пищевой день по запасной границе, укажи часовой пояс в настройках питания в вебе.")
                        .font(.subheadline)
                        .foregroundStyle(.secondary)
                }
                ForEach(overview.meals, id: \.id) { meal in
                    VStack(alignment: .leading) {
                        Text(meal.name)
                        Text(foodDayContribution(meal))
                            .font(.subheadline)
                            .foregroundStyle(.secondary)
                        let time = meal.consumedAt.map { " · \(sleepLabel($0, in: zone))" } ?? ""
                        let basis = foodDayBasisLabel(meal.basis, bedtime: overview.preferences.bedtime)
                        Text("\(basis) · \(meal.recordedDate)\(time)")
                            .font(.subheadline)
                            .foregroundStyle(.secondary)
                    }
                    .accessibilityIdentifier("foodDayOverview.meal.\(meal.id)")
                }
            }
        }
    }

    private func foodDayBasisLabel(_ basis: FoodDayMealBasis, bedtime: String?) -> String {
        switch basis {
        case .confirmedWake: "По подъёму"
        case .configuredBedtime:
            bedtime.map { "По заданной границе \($0)" } ?? "По заданной границе"
        case .defaultBoundary: "По границе 03:00"
        default: "По дате записи"
        }
    }

    private func localSleep(in zone: TimeZone) -> some View {
        Section("Сон из «Здоровья»") {
            Button("Прочитать сон") { demo.readSleep() }
                .disabled(!demo.canRead)
                .accessibilityIdentifier("mainSleep.read")
            switch demo.local {
            case .waiting:
                EmptyView()
            case .loading:
                ProgressView("Читаю записи сна")
            case let .warning(message):
                Text(message).accessibilityIdentifier("mainSleep.localStatus")
            case let .loaded(episodes):
                if episodes.isEmpty {
                    Text("За эту дату нет доступной основной ночи.")
                        .accessibilityIdentifier("mainSleep.localStatus")
                } else {
                    ForEach(Array(episodes.enumerated()), id: \.element) { index, episode in
                        Button {
                            demo.select(episode)
                        } label: {
                            Label("\(sleepLabel(episode.startsAt, in: zone)) – \(sleepLabel(episode.wakesAt, in: zone))",
                                  systemImage: demo.selected == episode ? "checkmark.circle.fill" : "circle")
                        }
                        .disabled(!demo.canRead)
                        .accessibilityAddTraits(demo.selected == episode ? .isSelected : [])
                        .accessibilityIdentifier("mainSleep.candidate.\(index)")
                    }
                    Button("Подтвердить ночь") { demo.confirm() }
                        .disabled(!demo.canConfirm)
                        .accessibilityIdentifier("mainSleep.confirm")
                }
            }
        }
    }
}

private func foodDayCoverage(_ value: String, known: Int64, total: Int64) -> String {
    known < total ? "\(value) · \(known) из \(total)" : value
}

private func foodDayProtein(_ min: Int64, _ max: Int64, estimated: Bool = false) -> String {
    func grams(_ amount: Int64) -> String {
        (Double(amount) / 1000).formatted(.number.precision(.fractionLength(0...3)))
    }
    let value = min == max ? grams(min) : "\(grams(min))–\(grams(max))"
    return "\(estimated ? "≈ " : "")\(value) г"
}

private func foodDayContribution(_ meal: FoodDayMeal) -> String {
    let energy = meal.energyKcal.map { "\($0) ккал" } ?? "Калории неизвестны"
    let protein: String
    if let exact = meal.proteinMg?.int64Value {
        protein = "Белок \(foodDayProtein(exact, exact))"
    } else if let estimate = meal.estimatedProteinMg {
        protein = "Белок \(foodDayProtein(estimate.min, estimate.max, estimated: true))"
    } else {
        protein = "Белок неизвестен"
    }
    return "\(energy) · \(protein)"
}

private func sleepTimestamp(_ date: Date) -> String {
    let interval = date.timeIntervalSinceReferenceDate
    let seconds = interval.rounded(.down)
    let microseconds = Int(((interval - seconds) * 1_000_000).rounded())
    let whole = Date(timeIntervalSinceReferenceDate: seconds + Double(microseconds / 1_000_000))
    let formatter = ISO8601DateFormatter()
    formatter.timeZone = .gmt
    let fraction = String(format: "%06d", microseconds % 1_000_000)
    return "\(formatter.string(from: whole).dropLast()).\(fraction)Z"
}

private func sleepLabel(_ raw: String, in zone: TimeZone) -> String {
    let formatter = ISO8601DateFormatter()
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
#endif
