import XCTest

final class DemoHistoryTests: XCTestCase {
    @MainActor
    func testOpensDemoHistoryAndCorrectedPortion() throws {
        #if DEBUG
        continueAfterFailure = false
        let demo = try DemoConfiguration()
        #if targetEnvironment(simulator)
        let app = XCUIApplication()
        #else
        let app = XCUIApplication(bundleIdentifier: "personal.lately.ios.demo")
        #endif
        var launchEnvironment = [
            "LATELY_IOS_DEMO_URL": demo.address,
            "LATELY_IOS_DEMO_NAMESPACE": demo.namespace
        ]
        if let anchor = demo.anchor {
            launchEnvironment["LATELY_IOS_DEVICE_DEMO_CERT"] = anchor
        }
        app.launchEnvironment = launchEnvironment
        app.launch()

        let endpoint = app.textFields["login.endpoint"]
        XCTAssertTrue(endpoint.waitForExistence(timeout: 10))
        XCTAssertEqual(endpoint.value as? String, demo.address)
        let credential = app.secureTextFields["login.credential"]
        XCTAssertTrue(credential.exists)
        credential.tap()
        credential.typeText(demo.credential)
        let submit = app.buttons["login.submit"]
        submit.tap()

        let history = app.descendants(matching: .any).matching(identifier: "history.list").firstMatch
        #if targetEnvironment(simulator)
        XCTAssertTrue(history.waitForExistence(timeout: 15))
        #else
        if allowDeviceDemoNetworkIfRequested(in: app), submit.exists, submit.isEnabled {
            // The first request may have already failed while iOS was asking for permission.
            submit.tap()
        }
        guard history.waitForExistence(timeout: 15) else {
            XCTFail("История после входа не открылась. \(loginFailure(in: app))")
            return
        }
        #endif
        dismissSavePasswordPrompt(in: app)
        assertDemoHistory(in: app, mealID: demo.mealID)
        #if !targetEnvironment(simulator)
        let back = app.navigationBars.buttons.firstMatch
        XCTAssertTrue(back.exists)
        back.tap()
        XCTAssertTrue(history.waitForExistence(timeout: 10))
        let actions = app.buttons["Действия"]
        XCTAssertTrue(actions.exists)
        actions.tap()
        let signOut = app.buttons["Выйти"]
        XCTAssertTrue(signOut.waitForExistence(timeout: 5))
        signOut.tap()
        XCTAssertTrue(endpoint.waitForExistence(timeout: 15))
        XCTAssertTrue(credential.exists)
        XCTAssertFalse(history.exists)
        #endif
        #else
        throw XCTSkip("Демостенду нужна сборка Debug")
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

    #if DEBUG && !targetEnvironment(simulator)
    @MainActor
    private func allowDeviceDemoNetworkIfRequested(in app: XCUIApplication) -> Bool {
        let usage = "Lately подключается к демонстрационному серверу на Mac, чтобы показать тестовую историю питания."
        let hasDemoPurpose = NSPredicate(format: "label == %@", usage)
        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let systemAlert = springboard.alerts.containing(hasDemoPurpose).firstMatch
        let appAlert = app.alerts.containing(hasDemoPurpose).firstMatch
        let alert: XCUIElement
        if systemAlert.waitForExistence(timeout: 5) {
            alert = systemAlert
        } else if appAlert.exists {
            alert = appAlert
        } else {
            return false
        }

        let allow = alert.buttons.matching(NSPredicate(format: "label IN %@", ["Разрешить", "Allow"])).firstMatch
        XCTAssertTrue(allow.exists, "В системном окне Lately нет кнопки разрешения локальной сети")
        allow.tap()
        return true
    }

    @MainActor
    private func loginFailure(in app: XCUIApplication) -> String {
        let messages = [
            "Не удалось открыть локальное хранилище.",
            "Проверьте адрес сервера. Подключение по HTTP доступно только к локальному демостенду на симуляторе.",
            "Не удалось выполнить запрос. Попробуйте ещё раз.",
            "Сервер недоступен.",
            "Проверьте ключ входа.",
            "Не удалось выполнить запрос. Проверьте адрес сервера и попробуйте ещё раз."
        ]
        return messages.first(where: { app.staticTexts[$0].exists }) ?? "Сообщение об ошибке входа не видно."
    }
    #endif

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
    let anchor: String?

    init() throws {
        let env = ProcessInfo.processInfo.environment
        let namespace = try Self.readNamespace(in: env)
        let address = env["LATELY_IOS_DEMO_URL"]
        let credential = env["LATELY_IOS_DEMO_KEY"]
        let mealID = env["LATELY_IOS_DEMO_MEAL_ID"]
        #if targetEnvironment(simulator)
        let anchor: String? = nil
        #else
        let anchor = env["LATELY_IOS_DEVICE_DEMO_CERT"]
        #endif
        if address == nil, credential == nil, mealID == nil, anchor == nil {
            throw XCTSkip("Задайте LATELY_IOS_DEMO_URL, LATELY_IOS_DEMO_KEY и LATELY_IOS_DEMO_MEAL_ID")
        }
        guard let address, let url = URLComponents(string: address), let port = url.port,
              (1...65535).contains(port),
              let credential, credential.range(of: #"\A[A-Za-z0-9_-]{24,128}\z"#, options: .regularExpression) != nil else {
            throw ConfigurationError.invalidOnline
        }
        #if targetEnvironment(simulator)
        guard address == "http://127.0.0.1:\(port)" else { throw ConfigurationError.invalidOnline }
        #else
        guard let host = url.host, address == "https://\(host):\(port)",
              let anchor, anchor.utf8.count <= 16_384, let der = Data(base64Encoded: anchor), !der.isEmpty else {
            throw ConfigurationError.invalidOnline
        }
        #endif
        self.address = address
        self.credential = credential
        self.mealID = try Self.readMealID(in: env)
        self.namespace = namespace ?? UUID().uuidString
        self.anchor = anchor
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
