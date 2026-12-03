import SwiftUI

@main
@MainActor
struct MealHistoryApp: App {
    @State private var presenter = HistoryPresenter()
    #if DEBUG
    @UIApplicationDelegateAdaptor(WeightSyncAppDelegate.self) private var weightSyncDelegate
    @Environment(\.scenePhase) private var scenePhase
    #endif

    var body: some Scene {
        WindowGroup {
            HistoryScreen(presenter: presenter)
                .task { await presenter.load() }
                #if DEBUG
                .onChange(of: scenePhase, initial: true) { _, phase in
                    if phase == .active { WeightBackgroundSync.shared.foreground() }
                }
                #endif
        }
    }
}

#if DEBUG
private final class WeightSyncAppDelegate: NSObject, UIApplicationDelegate {
    func application(
        _ application: UIApplication,
        didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]? = nil
    ) -> Bool {
        WeightBackgroundSync.shared.launch(client: PlatformStorage.historyClient)
        return true
    }
}
#endif
