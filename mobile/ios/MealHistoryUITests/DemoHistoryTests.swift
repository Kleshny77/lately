import XCTest

final class DemoHistoryTests: XCTestCase {
    @MainActor
    func testOpensDemoHistoryAndCorrectedPortion() throws {
        #if DEBUG && targetEnvironment(simulator)
        continueAfterFailure = false
        let demo = try DemoConfiguration()
        let app = XCUIApplication()
        app.launchEnvironment["LATELY_IOS_DEMO_URL"] = demo.address
        app.launchEnvironment["LATELY_IOS_DEMO_NAMESPACE"] = UUID().uuidString
        app.launch()

        let endpoint = app.textFields["login.endpoint"]
        XCTAssertTrue(endpoint.waitForExistence(timeout: 10))
        XCTAssertEqual(endpoint.value as? String, demo.address)
        let credential = app.secureTextFields["login.credential"]
        XCTAssertTrue(credential.exists)
        credential.tap()
        credential.typeText(demo.credential)
        app.buttons["login.submit"].tap()

        for name in ["Демо: йогурт", "Демо: яблоко", "Демо: творог"] {
            let meal = app.descendants(matching: .any)
                .matching(NSPredicate(format: "label BEGINSWITH %@", name)).firstMatch
            XCTAssertTrue(meal.waitForExistence(timeout: 15), "Нет записи «\(name)»")
        }
        let meals = app.descendants(matching: .any)
        let yogurt = meals.matching(identifier: "meal.\(demo.mealID)").firstMatch
        XCTAssertTrue(yogurt.exists)
        yogurt.tap()

        let mass = meals.matching(identifier: "meal.detail.\(demo.mealID).revision.2").firstMatch
        XCTAssertTrue(mass.waitForExistence(timeout: 10))
        XCTAssertEqual(mass.value as? String, "125 г")
        #else
        throw XCTSkip("Демостенду нужен Debug на iOS Simulator")
        #endif
    }
}

private struct DemoConfiguration {
    let address: String
    let credential: String
    let mealID: String

    init() throws {
        let env = ProcessInfo.processInfo.environment
        let address = env["LATELY_IOS_DEMO_URL"]
        let credential = env["LATELY_IOS_DEMO_KEY"]
        let mealID = env["LATELY_IOS_DEMO_MEAL_ID"]
        if address == nil, credential == nil, mealID == nil {
            throw XCTSkip("Задайте LATELY_IOS_DEMO_URL, LATELY_IOS_DEMO_KEY и LATELY_IOS_DEMO_MEAL_ID")
        }
        guard let address, let url = URLComponents(string: address), let port = url.port,
              (1...65535).contains(port), address == "http://127.0.0.1:\(port)",
              let credential, credential.range(of: #"\A[A-Za-z0-9_-]{24,128}\z"#, options: .regularExpression) != nil,
              let mealID, let id = UUID(uuidString: mealID) else {
            throw ConfigurationError.invalid
        }
        self.address = address
        self.credential = credential
        self.mealID = id.uuidString.lowercased()
    }

    private enum ConfigurationError: LocalizedError {
        case invalid

        var errorDescription: String? {
            "Передайте локальный URL демостенда, временный ключ входа и UUID йогурта"
        }
    }
}
