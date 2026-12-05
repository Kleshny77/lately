import Foundation
import HistoryCore
import Observation

@MainActor
@Observable
final class HistoryPresenter {
    private let client: HistoryClient?
    #if DEBUG
    let diary: DiaryDemo
    let habitWeek: HabitWeekDemo
    let wellbeing: WellbeingDemo
    let weight = WeightDemo()
    let accountWeight: AccountWeightDemo
    let mainSleep: MainSleepDemo
    #endif
    private var state: HistoryState?
    private var requestFailed = false
    private var endpointRejected = false
    private(set) var hasLoaded = false
    private(set) var isBusy = false

    init() {
        let client = try? PlatformStorage.makeClient()
        self.client = client
        #if DEBUG
        diary = DiaryDemo(client: client)
        habitWeek = HabitWeekDemo(client: client)
        wellbeing = WellbeingDemo(client: client)
        accountWeight = AccountWeightDemo(client: client)
        mainSleep = MainSleepDemo(client: client)
        #endif
    }

    var isSignedIn: Bool { state?.signedIn ?? false }
    var needsSignIn: Bool { state?.status == .authRequired }
    var meals: [MealEntry] { state?.meals ?? [] }

    var message: String? {
        if client == nil {
            return "Не удалось открыть локальное хранилище."
        }
        if endpointRejected {
            return "Проверьте адрес сервера. Подключение по HTTP доступно только к локальному демостенду на симуляторе."
        }
        if requestFailed {
            return "Не удалось выполнить запрос. Попробуйте ещё раз."
        }
        switch state?.status {
        case .offline:
            return isSignedIn ? "Офлайн · показана сохранённая история" : "Сервер недоступен."
        case .authRequired:
            return isSignedIn ? "Нужно снова войти, чтобы обновить историю." : "Проверьте ключ входа."
        case .error:
            return "Не удалось выполнить запрос. Проверьте адрес сервера и попробуйте ещё раз."
        default:
            return nil
        }
    }

    func load() async {
        guard !hasLoaded else { return }
        guard let client else {
            hasLoaded = true
            return
        }
        await perform {
            let cached = try await client.cached()
            try Task.checkCancellation()
            state = cached
            hasLoaded = true
            return cached.signedIn ? try await client.refresh() : cached
        }
        if !Task.isCancelled {
            hasLoaded = true
        }
    }

    func refresh() async {
        guard let client else { return }
        await perform { try await client.refresh() }
    }

    @discardableResult
    func signIn(endpoint: String, credential: String) async -> Bool {
        guard !isBusy, let client else { return false }
        guard PlatformStorage.allowsEndpoint(endpoint) else {
            endpointRejected = true
            return false
        }
        let isRenewing = isSignedIn
        #if DEBUG
        diary.close()
        habitWeek.close()
        wellbeing.resetSession()
        weight.close()
        accountWeight.close()
        mainSleep.close()
        #endif
        let result = await perform {
            try await client.signIn(baseUrl: endpoint, credential: credential)
        }
        guard let result, result.signedIn else { return false }
        #if DEBUG
        if result.status == .ready {
            diary.didSignIn()
            habitWeek.didSignIn()
            wellbeing.didSignIn()
            accountWeight.didSignIn()
            mainSleep.didSignIn()
        }
        #endif
        if isRenewing {
            return result.status == .ready
        }
        return result.status != .authRequired
    }

    func signOut() async {
        guard !isBusy, let client else { return }
        #if DEBUG
        diary.close()
        habitWeek.close()
        wellbeing.resetSession()
        weight.close()
        accountWeight.close()
        mainSleep.close()
        #endif
        await perform { try await client.signOut() }
    }

    @discardableResult
    private func perform(_ operation: () async throws -> HistoryState) async -> HistoryState? {
        guard !isBusy else { return nil }
        isBusy = true
        requestFailed = false
        endpointRejected = false
        defer { isBusy = false }
        do {
            let result = try await operation()
            try Task.checkCancellation()
            state = result
            #if DEBUG
            if result.status == .authRequired {
                diary.requireSignIn()
                habitWeek.requireSignIn()
                wellbeing.requireSignIn()
                accountWeight.requireSignIn()
                mainSleep.requireSignIn()
            }
            if result.status == .authRequired || !result.signedIn {
                weight.close()
            }
            if !result.signedIn {
                accountWeight.close()
                mainSleep.close()
            }
            #endif
            return result
        } catch {
            if !Task.isCancelled {
                requestFailed = true
            }
            return nil
        }
    }
}
