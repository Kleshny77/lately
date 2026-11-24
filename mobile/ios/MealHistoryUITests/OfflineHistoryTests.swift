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
    let configuration = URLSessionConfiguration.ephemeral
    configuration.timeoutIntervalForResource = 12
    let session = URLSession(configuration: configuration)
    defer { session.finishTasksAndInvalidate() }

    var request = URLRequest(url: endpoint, timeoutInterval: 10)
    request.httpMethod = "POST"
    let attempts = 3
    let retryableCodes: Set<URLError.Code> = [
        .timedOut, .cannotConnectToHost, .networkConnectionLost, .notConnectedToInternet
    ]
    for attempt in 1...attempts {
        do {
            let (_, response) = try await session.data(for: request)
            let status = try XCTUnwrap((response as? HTTPURLResponse)?.statusCode)
            XCTAssertEqual(status, 204, "Unexpected response from \(endpoint.path)")
            return
        } catch let error as URLError where attempt < attempts && retryableCodes.contains(error.code) {
            try await Task.sleep(for: .seconds(attempt))
        }
    }
}
