import XCTest

final class OfflineHistoryTests: XCTestCase {
    @MainActor
    func testSavedMealOpensAfterRestartWithServerOffline() async throws {
        continueAfterFailure = false
        let address = ProcessInfo.processInfo.environment["MOBILE_SMOKE_URL"] ?? "http://127.0.0.1:8765"
        let fixture = try XCTUnwrap(URL(string: address))
        try await setFixture(fixture, online: true)
        addTeardownBlock {
            try await setFixture(fixture, online: true)
        }

        let app = XCUIApplication()
        app.launchEnvironment["MOBILE_SMOKE_URL"] = address
        app.launchEnvironment["MOBILE_SMOKE_NAMESPACE"] = UUID().uuidString
        app.launch()
        let credential = app.secureTextFields["login.credential"]
        XCTAssertTrue(credential.waitForExistence(timeout: 10))
        credential.tap()
        credential.typeText("MobileSmoke7")
        app.buttons["login.submit"].tap()

        assertMeal(app)
        app.terminate()
        try await setFixture(fixture, online: false)

        app.launch()
        XCTAssertTrue(app.staticTexts["history.status"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["history.status"].label.hasPrefix("Офлайн"))
        assertMeal(app)
    }

    @MainActor
    private func assertMeal(_ app: XCUIApplication, file: StaticString = #filePath, line: UInt = #line) {
        let mealID = "635112af-c648-447b-8898-1a54b317eca9"
        let elements = app.descendants(matching: .any)
        let meal = elements.matching(identifier: "meal.\(mealID)").firstMatch
        XCTAssertTrue(meal.waitForExistence(timeout: 10), file: file, line: line)
        meal.tap()
        XCTAssertTrue(
            app.navigationBars["Проверка истории"].waitForExistence(timeout: 5),
            file: file,
            line: line
        )
        XCTAssertTrue(elements.matching(identifier: "meal.detail.\(mealID).revision.2").firstMatch.exists,
                      file: file, line: line)
    }
}

private func setFixture(_ baseURL: URL, online: Bool) async throws {
    let state = online ? "online" : "offline"
    let endpoint = baseURL.appendingPathComponent("test").appendingPathComponent(state)
    var request = URLRequest(url: endpoint, timeoutInterval: 5)
    request.httpMethod = "POST"
    let (_, response) = try await URLSession.shared.data(for: request)
    let status = (response as? HTTPURLResponse)?.statusCode
    let code = try XCTUnwrap(status)
    XCTAssertTrue((200..<300).contains(code))
}
