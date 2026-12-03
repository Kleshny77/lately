#if DEBUG
import Foundation
import HistoryCore
import Observation
import SwiftUI

@MainActor
@Observable
final class AccountWeightDemo {
    enum State {
        case loading
        case loaded(AccountWeightMeasurement?)
        case failed(String)
    }

    private let client: HistoryClient?
    @ObservationIgnored private var readTask: Task<Void, Never>?
    @ObservationIgnored private var generation = 0
    private(set) var isPresented = false
    private(set) var needsSignIn = false
    private(set) var state: State = .loading

    init(client: HistoryClient?) {
        self.client = client
    }

    func open() {
        guard !isPresented, !needsSignIn else { return }
        isPresented = true
        load()
    }

    func load() {
        guard isPresented, !needsSignIn, readTask == nil else { return }
        guard let client else {
            state = .failed("Не удалось открыть хранилище.")
            return
        }

        state = .loading
        let requestGeneration = generation
        readTask = Task {
            let result = try? await client.latestAccountWeight()
            guard generation == requestGeneration, isPresented, !Task.isCancelled else { return }

            readTask = nil
            switch result {
            case let result as AccountWeightResult.Loaded:
                state = .loaded(result.latest)
            case is AccountWeightResult.AuthRequired:
                requireSignIn()
            case is AccountWeightResult.Offline:
                state = .failed("Не удалось связаться с сервером.")
            default:
                state = .failed("Не удалось загрузить вес.")
            }
        }
    }

    func close() {
        generation += 1
        readTask?.cancel()
        readTask = nil
        isPresented = false
        state = .loading
    }

    func requireSignIn() {
        let wasPresented = isPresented
        close()
        needsSignIn = true
        isPresented = wasPresented
    }

    func didSignIn() {
        needsSignIn = false
    }
}

struct AccountWeightDemoScreen: View {
    let presenter: HistoryPresenter

    private var demo: AccountWeightDemo { presenter.accountWeight }

    var body: some View {
        NavigationStack {
            Group {
                if demo.needsSignIn {
                    ContentUnavailableView("Войдите снова, чтобы открыть вес", systemImage: "lock")
                        .accessibilityIdentifier("accountWeight.authRequired")
                } else if demo.isPresented {
                    content
                }
            }
            .navigationTitle("Вес аккаунта")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Готово") { demo.close() }
                        .accessibilityIdentifier("accountWeight.close")
                }
                ToolbarItem(placement: .topBarTrailing) {
                    Button("Выйти", role: .destructive) { Task { await presenter.signOut() } }
                        .accessibilityIdentifier("accountWeight.signOut")
                        .disabled(presenter.isBusy)
                }
            }
        }
    }

    @ViewBuilder
    private var content: some View {
        switch demo.state {
        case .loading:
            ProgressView("Загружаю вес")
        case let .loaded(latest):
            if let latest {
                measurement(latest)
            } else {
                ContentUnavailableView {
                    Label("Замеров веса пока нет", systemImage: "scalemass")
                        .accessibilityIdentifier("accountWeight.empty")
                }
            }
        case let .failed(message):
            ContentUnavailableView {
                Label(message, systemImage: "exclamationmark.triangle")
                    .accessibilityIdentifier("accountWeight.error")
            } actions: {
                Button("Повторить") { demo.load() }
                    .accessibilityIdentifier("accountWeight.retry")
            }
        }
    }

    private func measurement(_ latest: AccountWeightMeasurement) -> some View {
        let date = Date(timeIntervalSince1970: Double(latest.measuredAtEpochMilliseconds) / 1_000)
        let kilograms = latest.kilograms.formatted(
            .number.precision(.fractionLength(0...3)).rounded(rule: .toNearestOrAwayFromZero)
        )
        return List {
            Section("Последний замер") {
                VStack(alignment: .leading, spacing: 4) {
                    Text("\(kilograms) кг")
                        .font(.title2)
                        .accessibilityIdentifier("accountWeight.latest")
                    Text(date.formatted(.dateTime.day().month(.wide).year().hour().minute()))
                        .font(.subheadline)
                        .foregroundStyle(.secondary)
                        .accessibilityIdentifier("accountWeight.date")
                }
            }
        }
    }
}
#endif
