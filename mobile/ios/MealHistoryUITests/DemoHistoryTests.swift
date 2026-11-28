import XCTest

final class DemoHistoryTests: XCTestCase {
    @MainActor
    func testOpensDemoHistoryAndCorrectedPortion() throws {
        #if DEBUG && targetEnvironment(simulator)
        continueAfterFailure = false
        let demo = try DemoConfiguration()
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": demo.address,
            "LATELY_IOS_DEMO_NAMESPACE": demo.namespace
        ]
        app.launch()

        let endpoint = app.textFields["login.endpoint"]
        XCTAssertTrue(endpoint.waitForExistence(timeout: 10))
        XCTAssertEqual(endpoint.value as? String, demo.address)
        let credential = app.secureTextFields["login.credential"]
        XCTAssertTrue(credential.exists)
        credential.tap()
        credential.typeText(demo.credential)
        app.buttons["login.submit"].tap()

        let history = app.descendants(matching: .any).matching(identifier: "history.list").firstMatch
        XCTAssertTrue(history.waitForExistence(timeout: 15))
        dismissSavePasswordPrompt(in: app)
        assertDemoHistory(in: app, mealID: demo.mealID)
        #else
        throw XCTSkip("Демостенду нужен Debug на iOS Simulator")
        #endif
    }

    @MainActor
    func testOpensCachedDemoHistoryWithServerStopped() throws {
        #if DEBUG && targetEnvironment(simulator)
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        guard let namespace = try DemoConfiguration.readNamespace(in: env) else {
            throw XCTSkip("Задайте LATELY_IOS_DEMO_NAMESPACE из первого этапа проверки")
        }
        let mealID = try DemoConfiguration.readMealID(in: env)
        let app = XCUIApplication()
        app.launchEnvironment = ["LATELY_IOS_DEMO_NAMESPACE": namespace]
        if app.state != .notRunning {
            app.terminate()
        }
        XCTAssertTrue(app.wait(for: .notRunning, timeout: 10))
        app.launch()

        let status = app.staticTexts["history.status"]
        XCTAssertTrue(status.waitForExistence(timeout: 20))
        XCTAssertEqual(status.label, "Офлайн · показана сохранённая история")
        XCTAssertFalse(app.textFields["login.endpoint"].exists)
        XCTAssertFalse(app.secureTextFields["login.credential"].exists)
        XCTAssertFalse(app.buttons["login.submit"].exists)
        assertDemoHistory(in: app, mealID: mealID)
        #else
        throw XCTSkip("Демостенду нужен Debug на iOS Simulator")
        #endif
    }

    @MainActor
    private func dismissSavePasswordPrompt(in app: XCUIApplication) {
        let prompt = app.sheets.matching(NSPredicate(
            format: "label ==[c] %@ OR label ==[c] %@", "Сохранить пароль?", "Save Password?"
        )).firstMatch
        guard prompt.waitForExistence(timeout: 3) else { return }

        let decline = prompt.buttons.matching(NSPredicate(
            format: "label ==[c] %@ OR label ==[c] %@", "Не сейчас", "Not Now"
        )).firstMatch
        XCTAssertTrue(decline.waitForExistence(timeout: 3))
        decline.tap()
        XCTAssertTrue(prompt.waitForNonExistence(timeout: 3))
    }

    @MainActor
    private func assertDemoHistory(in app: XCUIApplication, mealID: String) {
        for name in ["Демо: йогурт", "Демо: яблоко", "Демо: творог"] {
            let meal = app.descendants(matching: .any)
                .matching(NSPredicate(format: "label BEGINSWITH %@", name)).firstMatch
            XCTAssertTrue(meal.waitForExistence(timeout: 15), "Нет записи «\(name)»")
        }
        let meals = app.descendants(matching: .any)
        let yogurt = meals.matching(identifier: "meal.\(mealID)").firstMatch
        XCTAssertTrue(yogurt.exists)
        yogurt.tap()

        let mass = meals.matching(identifier: "meal.detail.\(mealID).revision.2").firstMatch
        XCTAssertTrue(mass.waitForExistence(timeout: 10))
        XCTAssertEqual(mass.value as? String, "125 г")
    }
}

private struct DemoConfiguration {
    let address: String
    let credential: String
    let mealID: String
    let namespace: String

    init() throws {
        let env = ProcessInfo.processInfo.environment
        let namespace = try Self.readNamespace(in: env)
        let address = env["LATELY_IOS_DEMO_URL"]
        let credential = env["LATELY_IOS_DEMO_KEY"]
        let mealID = env["LATELY_IOS_DEMO_MEAL_ID"]
        if address == nil, credential == nil, mealID == nil {
            throw XCTSkip("Задайте LATELY_IOS_DEMO_URL, LATELY_IOS_DEMO_KEY и LATELY_IOS_DEMO_MEAL_ID")
        }
        guard let address, let url = URLComponents(string: address), let port = url.port,
              (1...65535).contains(port), address == "http://127.0.0.1:\(port)",
              let credential, credential.range(of: #"\A[A-Za-z0-9_-]{24,128}\z"#, options: .regularExpression) != nil else {
            throw ConfigurationError.invalidOnline
        }
        self.address = address
        self.credential = credential
        self.mealID = try Self.readMealID(in: env)
        self.namespace = namespace ?? UUID().uuidString
    }

    static func readNamespace(in env: [String: String]) throws -> String? {
        guard let raw = env["LATELY_IOS_DEMO_NAMESPACE"] else { return nil }
        guard let namespace = UUID(uuidString: raw) else {
            throw ConfigurationError.invalidNamespace
        }
        return namespace.uuidString
    }

    static func readMealID(in env: [String: String]) throws -> String {
        guard let raw = env["LATELY_IOS_DEMO_MEAL_ID"], let mealID = UUID(uuidString: raw) else {
            throw ConfigurationError.invalidMealID
        }
        return mealID.uuidString.lowercased()
    }

    private enum ConfigurationError: LocalizedError {
        case invalidOnline
        case invalidNamespace
        case invalidMealID

        var errorDescription: String? {
            switch self {
            case .invalidOnline:
                "Передайте локальный URL демостенда и временный ключ входа"
            case .invalidNamespace:
                "LATELY_IOS_DEMO_NAMESPACE должен содержать UUID тестовой области хранения"
            case .invalidMealID:
                "LATELY_IOS_DEMO_MEAL_ID должен содержать UUID йогурта"
            }
        }
    }
}
