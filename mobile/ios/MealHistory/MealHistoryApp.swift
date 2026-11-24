import SwiftUI

@main
@MainActor
struct MealHistoryApp: App {
    @State private var presenter = HistoryPresenter()

    var body: some Scene {
        WindowGroup {
            HistoryScreen(presenter: presenter)
                .task { await presenter.load() }
        }
    }
}
