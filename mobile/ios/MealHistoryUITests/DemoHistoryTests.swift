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

    #if DEBUG && targetEnvironment(simulator)
    @MainActor
    func testReadsLatestAccountWeightAndClearsOnAccountSwitch() throws {
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        guard env["LATELY_IOS_WEIGHT_EMPTY_URL"] != nil || env["LATELY_IOS_WEIGHT_EMPTY_KEY"] != nil else {
            throw XCTSkip("Задайте два локальных аккаунта для проверки веса")
        }
        let populated = try diaryEndpoint(env, url: "LATELY_IOS_DEMO_URL", key: "LATELY_IOS_DEMO_KEY")
        let empty = try diaryEndpoint(env, url: "LATELY_IOS_WEIGHT_EMPTY_URL", key: "LATELY_IOS_WEIGHT_EMPTY_KEY")
        XCTAssertNotEqual(populated.credential, empty.credential)
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": populated.address,
            "LATELY_IOS_DEMO_NAMESPACE": try DemoConfiguration.readNamespace(in: env) ?? UUID().uuidString
        ]
        app.launch()
        signInToDemo(in: app, endpoint: populated)

        func openAccountWeight() {
            let actions = app.buttons["history.actions"]
            let open = app.buttons.matching(NSPredicate(
                format: "identifier == %@ OR label == %@", "accountWeight.open", "Вес аккаунта"
            )).firstMatch
            let close = app.buttons["accountWeight.close"]
            XCTAssertTrue(actions.waitForExistence(timeout: 5))
            let menuButton = actions.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5))
            menuButton.tap()
            if !open.waitForExistence(timeout: 3) {
                // A password interruption can consume the first tap on the menu.
                dismissSavePasswordPrompt(in: app, installMonitor: false)
                if !open.exists { menuButton.tap() }
            }
            XCTAssertTrue(open.waitForExistence(timeout: 5), "Пункт «Вес аккаунта» не появился")
            open.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
            if !close.waitForExistence(timeout: 3) {
                if !open.exists { menuButton.tap() }
                XCTAssertTrue(open.waitForExistence(timeout: 5), "Пункт «Вес аккаунта» не появился повторно")
                open.coordinate(withNormalizedOffset: CGVector(dx: 0.25, dy: 0.5)).tap()
            }
            XCTAssertTrue(close.waitForExistence(timeout: 5), "Экран «Вес аккаунта» не открылся")
        }

        openAccountWeight()
        let latest = app.staticTexts["accountWeight.latest"]
        XCTAssertTrue(latest.waitForExistence(timeout: 15))
        let kilograms = 73.465.formatted(.number.precision(.fractionLength(0...3)))
        XCTAssertEqual(latest.label, "\(kilograms) кг")
        let measuredAt = try XCTUnwrap(ISO8601DateFormatter().date(from: "2026-02-13T21:26:00Z"))
        let date = app.staticTexts["accountWeight.date"]
        let dateFormat = Date.FormatStyle.dateTime.day().month(.wide).year().hour().minute()
        // The app can fall back to English while the XCTest runner keeps the simulator locale.
        let locales = [Locale.current, Locale(identifier: "en_GB"), Locale(identifier: "en_US")]
        let expectedDates = locales.map { measuredAt.formatted(dateFormat.locale($0)) }
        XCTAssertTrue(expectedDates.contains(date.label), "Время замера «\(date.label)», ожидалось одно из \(expectedDates)")

        let signOut = app.buttons["accountWeight.signOut"]
        XCTAssertTrue(signOut.waitForExistence(timeout: 5))
        signOut.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
        XCTAssertTrue(app.secureTextFields["login.credential"].waitForExistence(timeout: 15))
        XCTAssertFalse(latest.exists)
        XCTAssertFalse(date.exists)

        signInToDemo(in: app, endpoint: empty)
        openAccountWeight()
        let emptyMessage = app.descendants(matching: .any).matching(identifier: "accountWeight.empty").firstMatch
        XCTAssertTrue(emptyMessage.waitForExistence(timeout: 15))
        XCTAssertFalse(latest.exists)
        XCTAssertFalse(date.exists)
    }

    @MainActor
    func testOpensDiaryPagesAndClearsOnAccountSwitch() throws {
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        if env["LATELY_IOS_DIARY_RENAME_FIXTURE"] == "1" {
            throw XCTSkip("Этот обход списка требует отдельного демостенда")
        }
        guard env["LATELY_IOS_DIARY_EMPTY_URL"] != nil || env["LATELY_IOS_DIARY_EMPTY_KEY"] != nil else {
            throw XCTSkip("Задайте LATELY_IOS_DIARY_EMPTY_URL и LATELY_IOS_DIARY_EMPTY_KEY для проверки дневника")
        }
        let populated = try diaryEndpoint(env, url: "LATELY_IOS_DEMO_URL", key: "LATELY_IOS_DEMO_KEY")
        let empty = try diaryEndpoint(env, url: "LATELY_IOS_DIARY_EMPTY_URL", key: "LATELY_IOS_DIARY_EMPTY_KEY")
        XCTAssertNotEqual(populated.address, empty.address, "Для проверки нужны два отдельных демостенда")
        let namespace = try DemoConfiguration.readNamespace(in: env) ?? UUID().uuidString
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": populated.address,
            "LATELY_IOS_DEMO_NAMESPACE": namespace
        ]
        app.launch()

        signInAndOpenDiary(in: app, endpoint: populated)
        let elements = app.descendants(matching: .any)
        let named = elements.matching(identifier: "diary.day.2024-03-04").firstMatch
        let untitled = elements.matching(identifier: "diary.day.2024-03-02").firstMatch
        let older = elements.matching(identifier: "diary.day.2024-02-29").firstMatch
        XCTAssertTrue(named.waitForExistence(timeout: 10))
        XCTAssertTrue(named.label.contains("День в музее"))
        XCTAssertTrue(untitled.exists)
        XCTAssertEqual(untitled.label, "2024-03-02")
        XCTAssertFalse(older.exists)
        saveDiaryScreenshot(app, name: "Дневник – список дней")

        tapDiaryElement(named, in: app)
        let detail = elements.matching(identifier: "diary.detail.2024-03-04").firstMatch
        XCTAssertTrue(detail.waitForExistence(timeout: 10))
        let museumID = "30000000-0000-4000-8000-000000000001"
        let walkID = "30000000-0000-4000-8000-000000000002"
        let museum = app.staticTexts["diary.transcript.\(museumID)"]
        XCTAssertTrue(museum.waitForExistence(timeout: 10))
        XCTAssertEqual(museum.label, "Вымышленная запись о музее")
        XCTAssertEqual(app.staticTexts["diary.transcript.\(walkID)"].label, "Вторая запись о прогулке")
        XCTAssertEqual(app.staticTexts["diary.event.\(museumID).0"].label, "Поездка в музей")
        XCTAssertEqual(app.staticTexts["diary.event.\(museumID).1"].label, "Поездка в музей")
        XCTAssertEqual(app.staticTexts["diary.event.\(walkID).0"].label, "Прогулка у реки")
        saveDiaryScreenshot(app, name: "Дневник – подробности дня")

        let eveningID = "30000000-0000-4000-8000-000000000005"
        let evening = app.staticTexts["diary.transcript.\(eveningID)"]
        XCTAssertFalse(evening.exists)
        let moreEntries = app.buttons["diary.entries.more"]
        XCTAssertTrue(moreEntries.waitForExistence(timeout: 5))
        tapDiaryElement(moreEntries, in: app)
        XCTAssertTrue(evening.waitForExistence(timeout: 10))
        XCTAssertEqual(evening.label, "Вечерняя запись о встрече")
        XCTAssertEqual(app.staticTexts["diary.event.\(eveningID).0"].label, "Встретился с командой")
        XCTAssertFalse(moreEntries.exists)

        let back = app.navigationBars["2024-03-04"].buttons.firstMatch
        tapDiaryElement(back, in: app)
        XCTAssertTrue(detail.waitForNonExistence(timeout: 5))
        let more = app.buttons["diary.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 10))
        tapDiaryElement(more, in: app)
        XCTAssertTrue(older.waitForExistence(timeout: 10))
        XCTAssertTrue(older.label.contains("Ужин с друзьями"))
        for date in ["2024-03-04", "2024-03-02", "2024-02-29"] {
            XCTAssertEqual(elements.matching(identifier: "diary.day.\(date)").count, 1)
        }
        XCTAssertFalse(more.exists)

        let close = app.buttons["diary.close"]
        tapDiaryElement(close, in: app)
        let open = app.buttons["diary.open"]
        XCTAssertTrue(open.waitForExistence(timeout: 5))
        tapDiaryElement(open, in: app)
        XCTAssertTrue(more.waitForExistence(timeout: 10))
        XCTAssertTrue(named.exists)
        XCTAssertFalse(older.exists)
        tapDiaryElement(more, in: app)
        let loading = elements.matching(identifier: "diary.loading").firstMatch
        XCTAssertTrue(loading.waitForExistence(timeout: 3), "Стенд должен задержать второе продолжение")
        tapDiaryElement(close, in: app)
        XCTAssertTrue(named.waitForNonExistence(timeout: 3))
        XCTAssertTrue(open.waitForExistence(timeout: 5))
        tapDiaryElement(open, in: app)
        XCTAssertTrue(more.waitForExistence(timeout: 15))
        XCTAssertTrue(named.exists)
        XCTAssertTrue(untitled.exists)
        XCTAssertFalse(older.exists, "Запоздавшая страница появилась после повторного открытия")
        XCTAssertFalse(loading.exists)

        tapDiaryElement(more, in: app)
        XCTAssertTrue(loading.waitForExistence(timeout: 3), "Стенд должен задержать третье продолжение")
        tapDiaryElement(app.buttons["diary.signOut"], in: app)
        XCTAssertTrue(named.waitForNonExistence(timeout: 3))
        XCTAssertFalse(detail.exists)
        XCTAssertFalse(older.exists)
        XCTAssertTrue(app.textFields["login.endpoint"].waitForExistence(timeout: 15))
        XCTAssertFalse(named.exists)

        signInAndOpenDiary(in: app, endpoint: empty)
        XCTAssertTrue(elements.matching(identifier: "diary.empty").firstMatch.waitForExistence(timeout: 10))
        XCTAssertFalse(named.exists)
        XCTAssertFalse(untitled.exists)
        XCTAssertFalse(older.exists)
        XCTAssertFalse(detail.exists)
        XCTAssertFalse(more.exists)
    }

    @MainActor
    func testRenamesDiaryDayRecoversAndClearsOnAccountSwitch() throws {
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        guard env["LATELY_IOS_DIARY_RENAME_FIXTURE"] == "1" else {
            throw XCTSkip("Задайте LATELY_IOS_DIARY_RENAME_FIXTURE=1 для проверки переименования")
        }
        let populated = try diaryEndpoint(env, url: "LATELY_IOS_DEMO_URL", key: "LATELY_IOS_DEMO_KEY")
        let empty = try diaryEndpoint(env, url: "LATELY_IOS_DIARY_EMPTY_URL", key: "LATELY_IOS_DIARY_EMPTY_KEY")
        XCTAssertNotEqual(populated.address, empty.address, "Для проверки нужны два отдельных демостенда")
        let namespace = try DemoConfiguration.readNamespace(in: env) ?? UUID().uuidString
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": populated.address,
            "LATELY_IOS_DEMO_NAMESPACE": namespace
        ]
        app.launch()
        signInAndOpenDiary(in: app, endpoint: populated)

        let date = "2024-03-04"
        let elements = app.descendants(matching: .any)
        let row = elements.matching(identifier: "diary.day.\(date)").firstMatch
        let detail = elements.matching(identifier: "diary.detail.\(date)").firstMatch
        let title = app.staticTexts["diary.title.current"]
        let edit = app.buttons["diary.title.edit"]
        let field = elements.matching(identifier: "diary.title.field").firstMatch
        let save = app.buttons["diary.title.save"]
        let saved = app.staticTexts["diary.title.saved"]
        let unconfirmed = app.staticTexts["diary.title.unconfirmed"]
        let back = app.navigationBars[date].buttons.firstMatch

        XCTAssertTrue(row.waitForExistence(timeout: 10))
        XCTAssertTrue(row.label.contains("Поездка в музей · Прогулка у реки"))
        tapDiaryElement(row, in: app)
        XCTAssertTrue(title.waitForExistence(timeout: 10))
        XCTAssertEqual(title.label, "Поездка в музей · Прогулка у реки")
        tapDiaryElement(edit, in: app)
        XCTAssertTrue(field.waitForExistence(timeout: 5))
        replaceDiaryText(with: "  ", in: field, app: app)
        XCTAssertFalse(save.isEnabled)
        replaceDiaryText(with: "Museum day", in: field, app: app)
        tapDiaryElement(save, in: app)
        XCTAssertTrue(saved.waitForExistence(timeout: 10))
        XCTAssertEqual(title.label, "Museum day")
        XCTAssertFalse(field.exists)

        tapDiaryElement(back, in: app)
        XCTAssertTrue(detail.waitForNonExistence(timeout: 5))
        XCTAssertTrue(row.waitForExistence(timeout: 5))
        XCTAssertTrue(row.label.contains("Museum day"))
        saveDiaryScreenshot(app, name: "Дневник – новый заголовок")

        tapDiaryElement(row, in: app)
        XCTAssertTrue(title.waitForExistence(timeout: 10))
        tapDiaryElement(edit, in: app)
        XCTAssertTrue(field.waitForExistence(timeout: 5))
        replaceDiaryText(with: "River evening", in: field, app: app)
        tapDiaryElement(save, in: app)
        XCTAssertTrue(unconfirmed.waitForExistence(timeout: 10))
        XCTAssertEqual(title.label, "Museum day")
        XCTAssertFalse(saved.exists)

        replaceDiaryText(with: "Private draft", in: field, app: app)
        tapDiaryElement(app.buttons["diary.title.reload"], in: app)
        XCTAssertTrue(app.staticTexts["diary.title.observed"].waitForExistence(timeout: 10))
        XCTAssertEqual(title.label, "River evening")
        XCTAssertEqual(field.value as? String, "Private draft")
        XCTAssertTrue(unconfirmed.exists)
        XCTAssertFalse(saved.exists)
        saveDiaryScreenshot(app, name: "Дневник – переименование")

        tapDiaryElement(back, in: app)
        XCTAssertTrue(detail.waitForNonExistence(timeout: 5))
        XCTAssertTrue(row.waitForExistence(timeout: 5))
        XCTAssertTrue(row.label.contains("River evening"))
        tapDiaryElement(row, in: app)
        XCTAssertTrue(title.waitForExistence(timeout: 10))
        tapDiaryElement(edit, in: app)
        XCTAssertTrue(field.waitForExistence(timeout: 5))
        replaceDiaryText(with: "Private draft", in: field, app: app)
        tapDiaryElement(save, in: app)
        let saving = elements.matching(identifier: "diary.title.saving").firstMatch
        XCTAssertTrue(saving.waitForExistence(timeout: 3), "Стенд должен задержать третье сохранение")
        tapDiaryElement(app.buttons["diary.signOut"], in: app)
        XCTAssertTrue(field.waitForNonExistence(timeout: 3))
        XCTAssertFalse(title.exists)
        XCTAssertFalse(detail.exists)
        XCTAssertTrue(app.textFields["login.endpoint"].waitForExistence(timeout: 15))

        signInAndOpenDiary(in: app, endpoint: empty)
        XCTAssertTrue(elements.matching(identifier: "diary.empty").firstMatch.waitForExistence(timeout: 10))
        XCTAssertFalse(row.exists)
        XCTAssertFalse(detail.exists)
        XCTAssertFalse(field.exists)
        XCTAssertFalse(app.staticTexts["Private draft"].exists)
    }

    @MainActor
    func testSavesDiaryEntryAndRetriesAfterLostReply() async throws {
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        guard env["LATELY_IOS_DIARY_ENTRY_FIXTURE"] == "1" else {
            throw XCTSkip("Задайте LATELY_IOS_DIARY_ENTRY_FIXTURE=1 для проверки записи")
        }
        let endpoint = try diaryEndpoint(env, url: "LATELY_IOS_DEMO_URL", key: "LATELY_IOS_DEMO_KEY")
        let namespace = try DemoConfiguration.readNamespace(in: env) ?? UUID().uuidString
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": endpoint.address,
            "LATELY_IOS_DEMO_NAMESPACE": namespace
        ]
        app.launch()
        signInAndOpenDiary(in: app, endpoint: endpoint)

        let date = "2024-03-02"
        let elements = app.descendants(matching: .any)
        let row = elements.matching(identifier: "diary.day.\(date)").firstMatch
        let detail = elements.matching(identifier: "diary.detail.\(date)").firstMatch
        let add = app.buttons["diary.entry.add"]
        let field = elements.matching(identifier: "diary.entry.field").firstMatch
        let save = app.buttons["diary.entry.save"]
        let saved = app.staticTexts["diary.entry.saved"]
        let retry = app.buttons["diary.entry.retry"]
        let unconfirmed = app.staticTexts["diary.entry.unconfirmed"]
        func transcripts(_ text: String) -> XCUIElementQuery {
            app.staticTexts.matching(NSPredicate(
                format: "identifier BEGINSWITH %@ AND label == %@", "diary.transcript.", text
            ))
        }

        XCTAssertTrue(row.waitForExistence(timeout: 10))
        tapDiaryElement(row, in: app)
        XCTAssertTrue(detail.waitForExistence(timeout: 10))
        let ready = XCTNSPredicateExpectation(predicate: NSPredicate(format: "enabled == YES"), object: add)
        XCTAssertEqual(XCTWaiter.wait(for: [ready], timeout: 10), .completed)

        tapDiaryElement(add, in: app)
        XCTAssertTrue(field.waitForExistence(timeout: 5))
        XCTAssertFalse(save.isEnabled)
        replaceDiaryText(with: "  ", in: field, app: app)
        XCTAssertFalse(save.isEnabled)
        replaceDiaryText(with: "A demo note", in: field, app: app)
        tapDiaryElement(save, in: app)
        XCTAssertTrue(saved.waitForExistence(timeout: 10))
        XCTAssertFalse(field.exists)
        XCTAssertEqual(transcripts("A demo note").count, 1)

        tapDiaryElement(add, in: app)
        XCTAssertTrue(field.waitForExistence(timeout: 5))
        replaceDiaryText(with: "A note after lost response", in: field, app: app)
        tapDiaryElement(save, in: app)
        XCTAssertTrue(unconfirmed.waitForExistence(timeout: 10))
        XCTAssertFalse(saved.exists)
        XCTAssertFalse(field.isEnabled)
        XCTAssertEqual(field.value as? String, "A note after lost response")
        XCTAssertEqual(transcripts("A note after lost response").count, 0)
        tapDiaryElement(retry, in: app)
        XCTAssertTrue(saved.waitForExistence(timeout: 10))
        XCTAssertFalse(field.exists)
        XCTAssertFalse(retry.exists)
        XCTAssertEqual(transcripts("A note after lost response").count, 1)
        saveDiaryScreenshot(app, name: "Дневник – запись после повтора")

        tapDiaryElement(add, in: app)
        XCTAssertTrue(field.waitForExistence(timeout: 5))
        replaceDiaryText(with: "A note before sign-out", in: field, app: app)
        tapDiaryElement(save, in: app)
        let saving = elements.matching(identifier: "diary.entry.saving").firstMatch
        XCTAssertTrue(saving.waitForExistence(timeout: 3))
        try await waitForEntryRelay(endpoint) { $0.waiting }
        tapDiaryElement(app.buttons["diary.signOut"], in: app)
        XCTAssertTrue(field.waitForNonExistence(timeout: 3))
        XCTAssertFalse(detail.exists)
        XCTAssertFalse(row.exists)
        let held = try await entryRelayStatus(endpoint)
        XCTAssertFalse(held.completed, "Ответ не должен возвращаться до проверки выхода")
        _ = try await entryRelayRequest(endpoint, path: "release", method: "POST", status: 204)
        try await waitForEntryRelay(endpoint) { $0.completed }
        XCTAssertTrue(app.textFields["login.endpoint"].waitForExistence(timeout: 15))
        XCTAssertFalse(field.exists)
        XCTAssertFalse(saving.exists)
        XCTAssertFalse(detail.exists)
        XCTAssertFalse(row.exists)
        XCTAssertEqual(transcripts("A note before sign-out").count, 0)
    }

    @MainActor
    func testClarifiesSelectedDiaryEntryAndRetriesAfterLostReply() async throws {
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        guard env["LATELY_IOS_DIARY_CLARIFICATION_FIXTURE"] == "1" else {
            throw XCTSkip("Задайте LATELY_IOS_DIARY_CLARIFICATION_FIXTURE=1 для проверки уточнения")
        }
        let endpoint = try diaryEndpoint(env, url: "LATELY_IOS_DEMO_URL", key: "LATELY_IOS_DEMO_KEY")
        let namespace = try DemoConfiguration.readNamespace(in: env) ?? UUID().uuidString
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": endpoint.address,
            "LATELY_IOS_DEMO_NAMESPACE": namespace
        ]
        app.launch()
        signInAndOpenDiary(in: app, endpoint: endpoint)

        let entryID = "30000000-0000-4000-8000-000000000005"
        let elements = app.descendants(matching: .any)
        let row = elements["diary.day.2024-03-04"].firstMatch
        let detail = elements["diary.detail.2024-03-04"].firstMatch
        let more = app.buttons["diary.entries.more"]
        let transcript = app.staticTexts["diary.transcript.\(entryID)"]
        let add = app.buttons["diary.clarification.add.\(entryID)"]
        let field = elements["diary.clarification.field"].firstMatch
        let save = app.buttons["diary.clarification.save"]
        let retry = app.buttons["diary.clarification.retry"]
        let unconfirmed = app.staticTexts["diary.clarification.unconfirmed"]
        let refreshFailed = app.staticTexts["diary.clarification.refreshFailed"]
        let first = app.staticTexts["diary.event.\(entryID).0"]
        let appended = app.staticTexts["diary.event.\(entryID).1"]
        let repeated = app.staticTexts["diary.event.\(entryID).2"]
        let returned = app.staticTexts["diary.event.\(entryID).3"]

        func openTarget() throws {
            guard row.waitForExistence(timeout: 10) else { throw EntryRelayError("День не открылся") }
            tapDiaryElement(row, in: app)
            XCTAssertTrue(detail.waitForExistence(timeout: 10))
            try scrollToDiaryRow(more, in: app)
            tapDiaryElement(more, in: app)
            try scrollToDiaryRow(add, in: app)
            XCTAssertEqual(transcript.label, "Вечерняя запись о встрече")
        }

        func openEditor() throws {
            try scrollToDiaryRow(add, in: app)
            tapDiaryElement(add, in: app)
            try scrollToDiaryRow(field, in: app)
        }

        func submit(_ text: String) throws {
            replaceDiaryText(with: text, in: field, app: app)
            try scrollToDiaryRow(save, in: app)
            tapDiaryElement(save, in: app)
        }

        try openTarget()
        try openEditor()
        XCTAssertFalse(save.isEnabled)
        replaceDiaryText(with: "  ", in: field, app: app)
        XCTAssertFalse(save.isEnabled)
        try submit("Clarification after refresh failure")
        try scrollToDiaryRow(refreshFailed, in: app)
        XCTAssertFalse(field.exists)
        let reload = app.buttons["diary.clarification.reload"]
        try scrollToDiaryRow(reload, in: app)
        tapDiaryElement(reload, in: app)
        try scrollToDiaryRow(appended, in: app)
        XCTAssertEqual(first.label, "Встретился с командой")
        XCTAssertEqual(appended.label, "Clarification after refresh failure")

        try openEditor()
        try submit("Clarification after lost response")
        try scrollToDiaryRow(unconfirmed, in: app)
        XCTAssertFalse(field.isEnabled)
        XCTAssertEqual(field.value as? String, "Clarification after lost response")
        XCTAssertFalse(repeated.exists)
        try scrollToDiaryRow(retry, in: app)
        tapDiaryElement(retry, in: app)
        try scrollToDiaryRow(repeated, in: app)
        XCTAssertEqual(repeated.label, "Clarification after lost response")
        XCTAssertFalse(retry.exists)

        try openEditor()
        try submit("Clarification before returning")
        try await waitForEntryRelay(endpoint) { $0.waiting && !$0.completed }
        let back = app.navigationBars["2024-03-04"].buttons["BackButton"]
        guard back.exists else { throw EntryRelayError("Кнопка возврата из дня не найдена") }
        back.tap()
        XCTAssertTrue(detail.waitForNonExistence(timeout: 5))
        XCTAssertFalse(field.exists)
        XCTAssertTrue(row.waitForExistence(timeout: 5))
        tapDiaryElement(row, in: app)
        XCTAssertFalse(field.exists)
        _ = try await entryRelayRequest(endpoint, path: "release", method: "POST", status: 204)
        try await waitForEntryRelay(endpoint) { $0.completed }
        try scrollToDiaryRow(more, in: app)
        tapDiaryElement(more, in: app)
        try scrollToDiaryRow(returned, in: app)
        XCTAssertEqual(returned.label, "Clarification before returning")
        XCTAssertFalse(field.exists)

        try openEditor()
        try submit("Clarification before sign-out")
        let saving = elements["diary.clarification.saving"].firstMatch
        XCTAssertTrue(saving.waitForExistence(timeout: 3))
        try await waitForEntryRelay(endpoint) { $0.waiting && !$0.completed }
        app.navigationBars["2024-03-04"].buttons["diary.signOut"].tap()
        XCTAssertTrue(field.waitForNonExistence(timeout: 3))
        XCTAssertFalse(detail.exists)
        let held = try await entryRelayStatus(endpoint)
        XCTAssertFalse(held.completed)
        _ = try await entryRelayRequest(endpoint, path: "release", method: "POST", status: 204)
        try await waitForEntryRelay(endpoint) { $0.completed }
        XCTAssertTrue(app.textFields["login.endpoint"].waitForExistence(timeout: 15))
        XCTAssertFalse(field.exists)
        XCTAssertFalse(saving.exists)
        XCTAssertFalse(detail.exists)
    }

    @MainActor
    private func scrollToDiaryRow(
        _ element: XCUIElement, in app: XCUIApplication,
        file: StaticString = #filePath, line: UInt = #line
    ) throws {
        let clock = ContinuousClock()
        let deadline = clock.now + .seconds(12)
        repeat {
            let frame = app.frame
            var scrollDown = false
            if element.exists {
                let center = element.frame.midY
                if element.isHittable, center >= frame.minY + 107, center <= frame.maxY - 38 { return }
                scrollDown = center < frame.minY + 107
            }
            let top = app.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.23))
            let bottom = app.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.54))
            if scrollDown {
                top.press(forDuration: 0.05, thenDragTo: bottom)
            } else {
                bottom.press(forDuration: 0.05, thenDragTo: top)
            }
        } while clock.now < deadline
        let message = "Строка дневника не появилась: \(element.identifier)"
        XCTFail(message, file: file, line: line)
        throw EntryRelayError(message)
    }

    @MainActor
    func testReadsHabitWeekAndDiscardsLateHistory() async throws {
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        guard env["LATELY_IOS_HABIT_WEEK_FIXTURE"] == "1" else {
            throw XCTSkip("Задайте LATELY_IOS_HABIT_WEEK_FIXTURE=1 для проверки привычек")
        }
        let endpoint = try diaryEndpoint(env, url: "LATELY_IOS_DEMO_URL", key: "LATELY_IOS_DEMO_KEY")
        let namespace = try DemoConfiguration.readNamespace(in: env) ?? UUID().uuidString
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": endpoint.address,
            "LATELY_IOS_DEMO_NAMESPACE": namespace,
            "LATELY_IOS_HABIT_TODAY": "2025-01-01",
        ]
        app.launch()
        signInToDemo(in: app, endpoint: endpoint)

        let simple = "40000000-0000-4000-8000-000000000001"
        let compound = "40000000-0000-4000-8000-000000000002"
        let dates = ["2024-12-30", "2024-12-31", "2025-01-01", "2025-01-02", "2025-01-03", "2025-01-04", "2025-01-05"]
        let elements = app.descendants(matching: .any)
        let empty = elements["habit.empty"].firstMatch
        let signIn = app.textFields["login.endpoint"]

        func select(_ id: String) throws {
            let row = elements["habit.item.\(id)"].firstMatch
            guard row.waitForExistence(timeout: 10) else { throw EntryRelayError("Привычка не появилась в списке") }
            row.tap()
            let week = elements["habit.week.\(id)"].firstMatch
            guard week.waitForExistence(timeout: 5) else { throw EntryRelayError("Неделя привычки не открылась") }
        }

        func goBack(from name: String) throws {
            let back = app.navigationBars[name].buttons["BackButton"]
            guard back.exists else { throw EntryRelayError("Кнопка возврата из недели не найдена") }
            back.tap()
        }

        func verifyWeek(counts: [String], goal: String?) throws {
            let first = elements["habit.day.\(dates[0])"].firstMatch
            guard first.waitForExistence(timeout: 10) else { throw EntryRelayError("Первая дата недели не появилась") }
            for (date, count) in zip(dates, counts) {
                let day = elements["habit.day.\(date)"].firstMatch
                if !day.exists { try scrollToDiaryRow(day, in: app) }
                XCTAssertTrue(day.exists, "Нет строки \(date)")
                XCTAssertEqual(app.staticTexts["habit.count.\(date)"].label, count)
                let dailyGoal = app.staticTexts["habit.goal.\(date)"]
                if let goal {
                    XCTAssertEqual(dailyGoal.label, goal)
                } else {
                    XCTAssertFalse(dailyGoal.exists)
                }
            }
        }

        try openHabits(in: app)
        guard empty.waitForExistence(timeout: 8) else { throw EntryRelayError("Пустой список привычек не появился") }
        _ = try await habitFixtureRequest(endpoint, action: "seed", method: "POST", status: 204)
        let close = app.buttons["habit.close"]
        close.tap()
        guard close.waitForNonExistence(timeout: 5) else { throw EntryRelayError("Экран привычек не закрылся") }
        try openHabits(in: app)
        let more = app.buttons["habit.list.more"]
        guard more.waitForExistence(timeout: 10) else { throw EntryRelayError("Нет продолжения списка привычек") }
        XCTAssertFalse(elements["habit.item.\(compound)"].firstMatch.exists)
        more.tap()
        guard elements["habit.item.\(compound)"].firstMatch.waitForExistence(timeout: 5) else {
            throw EntryRelayError("Следующая страница привычек не загрузилась")
        }

        try select(simple)
        try verifyWeek(counts: ["0", "2", "0", "0", "1", "0", "0"], goal: nil)
        try goBack(from: "Витамины")

        _ = try await habitFixtureRequest(endpoint, action: "hold/\(simple)", method: "POST", status: 204)
        try select(simple)
        XCTAssertTrue(elements["habit.week.loading"].firstMatch.waitForExistence(timeout: 5))
        try await waitForHabitFixture(endpoint) { $0.waiting }
        try goBack(from: "Витамины")
        try select(compound)
        let loadedCount = app.staticTexts["habit.count.2025-01-01"]
        if loadedCount.exists { XCTAssertEqual(loadedCount.label, "1") }
        let waiting = try await habitFixtureRequest(endpoint, action: "status", status: 200)
        XCTAssertFalse(try JSONDecoder().decode(EntryRelayStatus.self, from: waiting).completed)
        _ = try await habitFixtureRequest(endpoint, action: "release", method: "POST", status: 204)
        try await waitForHabitFixture(endpoint) { $0.completed }
        try verifyWeek(counts: ["0", "0", "1", "0", "0", "2", "0"], goal: "2")
        XCTAssertFalse(elements["habit.week.\(simple)"].firstMatch.exists)
        try goBack(from: "Зубы")

        _ = try await habitFixtureRequest(endpoint, action: "hold/\(compound)", method: "POST", status: 204)
        try select(compound)
        try await waitForHabitFixture(endpoint) { $0.waiting }
        let logout = app.navigationBars["Зубы"].buttons["habit.signOut"]
        guard logout.exists else { throw EntryRelayError("Кнопка выхода из недели не найдена") }
        logout.tap()
        XCTAssertTrue(elements["habit.week.\(compound)"].firstMatch.waitForNonExistence(timeout: 4))
        let held = try await habitFixtureRequest(endpoint, action: "status", status: 200)
        XCTAssertFalse(try JSONDecoder().decode(EntryRelayStatus.self, from: held).completed)
        _ = try await habitFixtureRequest(endpoint, action: "release", method: "POST", status: 204)
        try await waitForHabitFixture(endpoint) { $0.completed }
        XCTAssertTrue(signIn.waitForExistence(timeout: 15))
        XCTAssertFalse(elements["habit.list"].firstMatch.exists)
        XCTAssertFalse(elements["habit.week.\(compound)"].firstMatch.exists)
    }

    @MainActor
    func testReadsHabitMonthAndReturnsToCurrentWeek() async throws {
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        guard env["LATELY_IOS_HABIT_MONTH_FIXTURE"] == "1" else {
            throw XCTSkip("Задайте LATELY_IOS_HABIT_MONTH_FIXTURE=1 для проверки месяца привычки")
        }
        let endpoint = try diaryEndpoint(env, url: "LATELY_IOS_DEMO_URL", key: "LATELY_IOS_DEMO_KEY")
        let namespace = try DemoConfiguration.readNamespace(in: env) ?? UUID().uuidString
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": endpoint.address,
            "LATELY_IOS_DEMO_NAMESPACE": namespace,
            "LATELY_IOS_HABIT_TODAY": "2025-01-15",
        ]
        app.launch()
        signInToDemo(in: app, endpoint: endpoint)
        try openHabits(in: app)

        let habitID = "40000000-0000-4000-8000-000000000002"
        let elements = app.descendants(matching: .any)
        let habit = elements["habit.item.\(habitID)"].firstMatch
        XCTAssertTrue(habit.waitForExistence(timeout: 10))
        habit.tap()

        let month = app.buttons["habit.month.open"]
        let currentFromPast = app.buttons["habit.week.current"]
        let currentFromMonth = app.buttons["habit.month.currentWeek"]
        let parts = app.buttons["habit.parts.open"]
        let monthRange = app.staticTexts["habit.month.range"]
        let weekRange = app.staticTexts["habit.week.range"]
        let first = app.buttons["habit.month.week.2025-01-01"]
        let last = app.buttons["habit.month.week.2025-01-27"]

        func checkCount(_ date: String, _ count: String) throws {
            let day = elements["habit.day.\(date)"].firstMatch
            if !day.exists { try scrollToDiaryRow(day, in: app) }
            XCTAssertEqual(app.staticTexts["habit.count.\(date)"].label, count)
        }

        func checkToday() throws {
            let day = elements["habit.day.2025-01-13"].firstMatch
            XCTAssertTrue(day.waitForExistence(timeout: 10))
            XCTAssertTrue(parts.exists)
            try checkCount("2025-01-15", "1")
            XCTAssertFalse(currentFromPast.exists)
            XCTAssertFalse(currentFromMonth.exists)
            XCTAssertTrue(month.exists)
        }

        func assertRange(_ label: String, _ start: String, _ end: String, line: UInt = #line) {
            XCTAssertTrue(label.hasPrefix(start) && label.hasSuffix(end), label, line: line)
        }

        try checkToday()
        month.tap()
        let failure = elements["habit.month.error"].firstMatch
        XCTAssertTrue(failure.waitForExistence(timeout: 10))
        XCTAssertTrue(currentFromMonth.isHittable)
        XCTAssertFalse(first.exists)
        app.buttons["habit.month.retry"].tap()
        XCTAssertTrue(first.waitForExistence(timeout: 10))
        assertRange(monthRange.label, "2025-01-01", "2025-01-31")
        let expected = [
            ("2025-01-01", "2025-01-05", "Отметки 3, цель 10"),
            ("2025-01-06", "2025-01-12", "Отметки 0, цель 14"),
            ("2025-01-13", "2025-01-19", "Отметки 1, цель 14"),
            ("2025-01-20", "2025-01-26", "Отметки 0, цель 14"),
            ("2025-01-27", "2025-01-31", "Отметки 2, цель 10"),
        ]
        for (start, end, value) in expected {
            let row = app.buttons["habit.month.week.\(start)"]
            if !row.isHittable { try scrollToDiaryRow(row, in: app) }
            assertRange(row.label, start, end)
            XCTAssertEqual(row.value as? String, value)
        }

        if !first.isHittable { try scrollToDiaryRow(first, in: app) }
        first.tap()
        XCTAssertTrue(weekRange.waitForExistence(timeout: 10))
        assertRange(weekRange.label, "2024-12-30", "2025-01-05")
        XCTAssertFalse(parts.exists)
        try checkCount("2024-12-31", "2")
        try checkCount("2025-01-01", "1")
        app.navigationBars["Зубы"].buttons["BackButton"].tap()

        XCTAssertTrue(last.waitForExistence(timeout: 10))
        if !last.isHittable { try scrollToDiaryRow(last, in: app) }
        last.tap()
        XCTAssertTrue(weekRange.waitForExistence(timeout: 10))
        assertRange(weekRange.label, "2025-01-27", "2025-02-02")
        XCTAssertFalse(parts.exists)
        try checkCount("2025-01-31", "2")
        try checkCount("2025-02-01", "1")
        XCTAssertTrue(currentFromPast.isHittable)
        currentFromPast.tap()
        try checkToday()

        _ = try await habitFixtureRequest(endpoint, action: "hold/month", method: "POST", status: 204)
        month.tap()
        try await waitForHabitFixture(endpoint) { $0.waiting }
        let loading = elements["habit.month.loading"].firstMatch
        XCTAssertTrue(loading.waitForExistence(timeout: 5))
        XCTAssertFalse(first.exists)
        XCTAssertTrue(currentFromMonth.isHittable)
        currentFromMonth.tap()
        guard app.navigationBars["Месяц"].waitForNonExistence(timeout: 5) else {
            throw EntryRelayError("Переход к текущей неделе ждёт ответа месяца")
        }
        _ = try await habitFixtureRequest(endpoint, action: "release", method: "POST", status: 204)
        try await waitForHabitFixture(endpoint) { $0.completed }
        try checkToday()
        XCTAssertFalse(monthRange.exists)

        app.navigationBars["Зубы"].buttons["habit.signOut"].tap()
        XCTAssertTrue(app.textFields["login.endpoint"].waitForExistence(timeout: 15))
        XCTAssertFalse(elements["habit.week.\(habitID)"].firstMatch.exists)
    }

    @MainActor
    func testReadsHabitYearAndDrillsDownToWeek() async throws {
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        guard env["LATELY_IOS_HABIT_YEAR_FIXTURE"] == "1" else {
            throw XCTSkip("Задайте LATELY_IOS_HABIT_YEAR_FIXTURE=1 для проверки года привычки")
        }
        let endpoint = try diaryEndpoint(env, url: "LATELY_IOS_HABIT_YEAR_URL", key: "LATELY_IOS_HABIT_YEAR_KEY")
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": endpoint.address,
            "LATELY_IOS_DEMO_NAMESPACE": UUID().uuidString,
            "LATELY_IOS_HABIT_TODAY": "2025-01-01",
        ]
        app.launch()
        signInToDemo(in: app, endpoint: endpoint)
        try openHabits(in: app)

        let habitID = "40000000-0000-4000-8000-000000000002"
        let elements = app.descendants(matching: .any)
        let habit = elements["habit.item.\(habitID)"].firstMatch
        XCTAssertTrue(habit.waitForExistence(timeout: 10))
        habit.tap()

        let month = app.buttons["habit.month.open"]
        let year = app.buttons["habit.year.open"]
        let monthRange = app.staticTexts["habit.month.range"]
        let yearRange = app.staticTexts["habit.year.range"]
        let yearBar = app.navigationBars["Год"]
        let jump = app.buttons["habit.year.currentWeek"]
        let february = app.buttons["habit.year.month.2025-02-01"]
        let februaryEdge = app.buttons["habit.month.week.2025-02-24"]

        func checkCount(_ date: String, _ count: String) throws {
            let day = elements["habit.day.\(date)"].firstMatch
            if !day.exists { try scrollToDiaryRow(day, in: app) }
            XCTAssertEqual(app.staticTexts["habit.count.\(date)"].label, count)
        }

        func checkCurrentWeek() throws {
            XCTAssertTrue(elements["habit.day.2024-12-30"].firstMatch.waitForExistence(timeout: 10))
            try checkCount("2025-01-01", "1")
            XCTAssertTrue(app.buttons["habit.parts.open"].exists)
        }

        func back(from name: String) {
            app.navigationBars[name].firstMatch.buttons["BackButton"].tap()
        }

        try checkCurrentWeek()
        month.tap()
        XCTAssertTrue(app.buttons["habit.month.week.2025-01-01"].waitForExistence(timeout: 10))
        XCTAssertEqual(monthRange.label, "2025-01-01 – 2025-01-31")
        year.tap()
        XCTAssertTrue(elements["habit.year.error"].firstMatch.waitForExistence(timeout: 10))
        XCTAssertTrue(jump.isHittable)
        XCTAssertFalse(february.exists)
        app.buttons["habit.year.retry"].tap()
        XCTAssertTrue(february.waitForExistence(timeout: 10))
        XCTAssertEqual(yearRange.label, "2025-01-01 – 2025-12-31")

        let months = [
            ("Январь", 3, 62), ("Февраль", 5, 56), ("Март", 1, 62),
            ("Апрель", 0, 60), ("Май", 0, 62), ("Июнь", 0, 60),
            ("Июль", 0, 62), ("Август", 0, 62), ("Сентябрь", 0, 60),
            ("Октябрь", 0, 62), ("Ноябрь", 0, 60), ("Декабрь", 2, 62),
        ]
        for (index, expected) in months.enumerated() {
            let firstDay = String(format: "2025-%02d-01", index + 1)
            let cell = app.buttons["habit.year.month.\(firstDay)"]
            if !cell.isHittable { try scrollToDiaryRow(cell, in: app) }
            XCTAssertEqual(cell.label, expected.0)
            XCTAssertEqual(cell.value as? String, "Отметки \(expected.1), цель \(expected.2)")
        }

        if !february.isHittable { try scrollToDiaryRow(february, in: app) }
        february.tap()
        XCTAssertTrue(februaryEdge.waitForExistence(timeout: 10))
        XCTAssertEqual(monthRange.label, "2025-02-01 – 2025-02-28")
        XCTAssertFalse(year.exists)
        XCTAssertEqual(februaryEdge.label, "2025-02-24 – 2025-02-28")
        XCTAssertEqual(februaryEdge.value as? String, "Отметки 2, цель 10")
        if !februaryEdge.isHittable { try scrollToDiaryRow(februaryEdge, in: app) }
        februaryEdge.tap()
        let weekRange = app.staticTexts["habit.week.range"]
        XCTAssertTrue(weekRange.waitForExistence(timeout: 10))
        XCTAssertEqual(weekRange.label, "2025-02-24 – 2025-03-02")
        XCTAssertTrue(elements["habit.day.2025-02-24"].firstMatch.waitForExistence(timeout: 10))
        try checkCount("2025-02-28", "2")
        try checkCount("2025-03-01", "1")
        XCTAssertFalse(app.buttons["habit.parts.open"].exists)

        back(from: "Зубы")
        XCTAssertTrue(februaryEdge.waitForExistence(timeout: 10))
        XCTAssertEqual(monthRange.label, "2025-02-01 – 2025-02-28")
        back(from: "Месяц")
        XCTAssertTrue(february.waitForExistence(timeout: 10))
        back(from: "Год")
        XCTAssertTrue(app.buttons["habit.month.week.2025-01-01"].waitForExistence(timeout: 10))
        XCTAssertEqual(monthRange.label, "2025-01-01 – 2025-01-31")

        _ = try await habitFixtureRequest(endpoint, action: "hold/year", method: "POST", status: 204)
        year.tap()
        try await waitForHabitFixture(endpoint) { $0.waiting }
        XCTAssertTrue(elements["habit.year.loading"].firstMatch.waitForExistence(timeout: 5))
        XCTAssertTrue(yearBar.exists)
        XCTAssertTrue(jump.isHittable)
        jump.tap()
        guard yearBar.waitForNonExistence(timeout: 5), month.waitForExistence(timeout: 5) else {
            throw EntryRelayError("Переход к текущей неделе ждёт ответа года")
        }
        _ = try await habitFixtureRequest(endpoint, action: "release", method: "POST", status: 204)
        try await waitForHabitFixture(endpoint) { $0.completed }
        try checkCurrentWeek()
        XCTAssertFalse(yearRange.exists)
        XCTAssertFalse(monthRange.exists)

        app.navigationBars["Зубы"].buttons["habit.signOut"].tap()
        XCTAssertTrue(app.textFields["login.endpoint"].waitForExistence(timeout: 15))
        XCTAssertFalse(elements["habit.week.\(habitID)"].firstMatch.exists)
    }

    @MainActor
    func testMarksSimpleHabitAndRetriesTheSameCompletion() async throws {
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        guard env["LATELY_IOS_HABIT_MARK_FIXTURE"] == "1" else {
            throw XCTSkip("Задайте LATELY_IOS_HABIT_MARK_FIXTURE=1 для проверки отметок привычки")
        }
        let endpoint = try diaryEndpoint(env, url: "LATELY_IOS_DEMO_URL", key: "LATELY_IOS_DEMO_KEY")
        let namespace = try DemoConfiguration.readNamespace(in: env) ?? UUID().uuidString
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": endpoint.address,
            "LATELY_IOS_DEMO_NAMESPACE": namespace,
            "LATELY_IOS_HABIT_TODAY": "2025-01-01",
        ]
        app.launch()
        signInToDemo(in: app, endpoint: endpoint)
        try openHabits(in: app)

        let simple = "40000000-0000-4000-8000-000000000001"
        let compound = "40000000-0000-4000-8000-000000000002"
        let elements = app.descendants(matching: .any)
        let mark = app.buttons["habit.mark"]
        let saved = app.staticTexts["habit.mark.saved"]
        let refreshFailed = app.staticTexts["habit.mark.refreshFailed"]
        let unconfirmed = app.staticTexts["habit.mark.unconfirmed"]
        let month = app.buttons["habit.month.open"]
        let count = app.staticTexts["habit.count.2025-01-01"]
        let neighbor = app.staticTexts["habit.count.2024-12-31"]

        func select(_ id: String) throws {
            let row = elements["habit.item.\(id)"].firstMatch
            guard row.waitForExistence(timeout: 10) else { throw EntryRelayError("Привычка не появилась") }
            row.tap()
            let week = elements["habit.week.\(id)"].firstMatch
            guard week.waitForExistence(timeout: 5) else { throw EntryRelayError("Неделя привычки не открылась") }
        }

        func verifyCount(_ expected: String) throws {
            guard count.waitForExistence(timeout: 8) else { throw EntryRelayError("Дата отметки не загрузилась") }
            let match = XCTNSPredicateExpectation(predicate: NSPredicate(format: "label == %@", expected), object: count)
            guard XCTWaiter.wait(for: [match], timeout: 8) == .completed else {
                throw EntryRelayError("Число отметок не совпало: ожидалось \(expected), показано \(count.label)")
            }
        }

        func markToday() throws {
            guard mark.waitForExistence(timeout: 5), mark.isEnabled else {
                throw EntryRelayError("Отметить простую привычку сейчас нельзя")
            }
            mark.tap()
        }

        let more = app.buttons["habit.list.more"]
        guard more.waitForExistence(timeout: 8) else { throw EntryRelayError("Нет второй страницы привычек") }
        more.tap()
        try select(compound)
        try verifyCount("1")
        XCTAssertFalse(mark.exists)
        let back = app.navigationBars["Зубы"].buttons["BackButton"]
        guard back.exists else { throw EntryRelayError("Кнопка возврата к привычкам не найдена") }
        back.tap()

        try select(simple)
        try verifyCount("0")
        XCTAssertEqual(neighbor.label, "2")
        XCTAssertTrue(month.isEnabled)

        try markToday()
        guard refreshFailed.waitForExistence(timeout: 8) else { throw EntryRelayError("Сбой чтения не появился") }
        XCTAssertTrue(saved.exists)
        XCTAssertFalse(app.buttons["habit.mark.retry"].exists)
        XCTAssertEqual(count.label, "0")
        XCTAssertTrue(month.exists)
        XCTAssertFalse(month.isEnabled)
        app.buttons["habit.mark.reload"].tap()
        try verifyCount("1")
        XCTAssertEqual(neighbor.label, "2")
        XCTAssertTrue(month.isEnabled)

        try markToday()
        guard unconfirmed.waitForExistence(timeout: 10) else { throw EntryRelayError("Обрыв не оставил точный повтор") }
        XCTAssertEqual(count.label, "1")
        XCTAssertTrue(month.exists)
        XCTAssertFalse(month.isEnabled)
        _ = try await habitFixtureRequest(endpoint, action: "allow_retry", method: "POST", status: 204)
        app.buttons["habit.mark.retry"].tap()
        try verifyCount("2")
        XCTAssertFalse(unconfirmed.exists)
        XCTAssertTrue(month.isEnabled)

        try markToday()
        try await waitForHabitFixture(endpoint) { $0.waiting }
        let logout = app.navigationBars["Витамины"].buttons["habit.signOut"]
        guard logout.exists else { throw EntryRelayError("Кнопка выхода из недели не найдена") }
        logout.tap()
        let week = elements["habit.week.\(simple)"].firstMatch
        XCTAssertTrue(week.waitForNonExistence(timeout: 4))
        let held = try await habitFixtureRequest(endpoint, action: "status", status: 200)
        XCTAssertFalse(try JSONDecoder().decode(EntryRelayStatus.self, from: held).completed)
        _ = try await habitFixtureRequest(endpoint, action: "release", method: "POST", status: 204)
        try await waitForHabitFixture(endpoint) { $0.completed }
        XCTAssertTrue(app.textFields["login.endpoint"].waitForExistence(timeout: 15))
        XCTAssertFalse(week.exists)
        XCTAssertFalse(mark.exists)
    }

    @MainActor
    func testMarksPartOfHabitAndRetriesTheSameDate() async throws {
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        guard let acceptance = env["LATELY_IOS_HABIT_PART_FIXTURE"], ["logout", "close"].contains(acceptance) else {
            throw XCTSkip("Для проверки частей привычки задайте LATELY_IOS_HABIT_PART_FIXTURE: logout или close")
        }
        let endpoint = try diaryEndpoint(env, url: "LATELY_IOS_DEMO_URL", key: "LATELY_IOS_DEMO_KEY")
        let fixture = try await habitFixtureRequest(endpoint, action: "parts", status: 200)
        let parts = try JSONDecoder().decode(HabitPartFixtureIDs.self, from: fixture)
        let namespace = try DemoConfiguration.readNamespace(in: env) ?? UUID().uuidString
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": endpoint.address,
            "LATELY_IOS_DEMO_NAMESPACE": namespace,
            "LATELY_IOS_HABIT_TODAY": "2025-01-01",
        ]
        app.launch()
        signInToDemo(in: app, endpoint: endpoint)
        try openHabits(in: app)

        let simple = "40000000-0000-4000-8000-000000000001"
        let compound = "40000000-0000-4000-8000-000000000002"
        let elements = app.descendants(matching: .any)
        let open = app.buttons["habit.parts.open"]
        let morning = app.buttons["habit.part.mark.\(parts.morning)"]
        let evening = app.buttons["habit.part.mark.\(parts.evening)"]
        let morningDone = app.staticTexts["habit.part.completed.\(parts.morning)"]
        let unconfirmed = app.staticTexts["habit.part.mark.unconfirmed"]
        let retry = app.buttons["habit.part.mark.retry"]
        let reload = app.buttons["habit.part.mark.reload"]
        let count = app.staticTexts["habit.count.2025-01-01"]
        let neighbor = app.staticTexts["habit.count.2024-12-31"]

        func select(_ id: String) throws {
            let row = elements["habit.item.\(id)"].firstMatch
            guard row.waitForExistence(timeout: 10) else { throw EntryRelayError("Привычка не появилась") }
            row.tap()
            let week = elements["habit.week.\(id)"].firstMatch
            guard week.waitForExistence(timeout: 5) else { throw EntryRelayError("Неделя привычки не открылась") }
        }

        func verifyCount(_ expected: String, neighbor expectedNeighbor: String) throws {
            try scrollToDiaryRow(count, in: app)
            let match = XCTNSPredicateExpectation(predicate: NSPredicate(format: "label == %@", expected), object: count)
            guard XCTWaiter.wait(for: [match], timeout: 8) == .completed else {
                throw EntryRelayError("Ожидалось \(expected) отметок, показано \(count.label)")
            }
            XCTAssertEqual(neighbor.label, expectedNeighbor)
        }

        func tap(_ button: XCUIElement) throws {
            try scrollToDiaryRow(button, in: app)
            XCTAssertTrue(button.isEnabled)
            button.tap()
        }

        try select(simple)
        XCTAssertTrue(app.buttons["habit.mark"].waitForExistence(timeout: 8))
        XCTAssertFalse(open.exists)
        app.navigationBars["Витамины"].buttons["BackButton"].tap()
        let more = app.buttons["habit.list.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 8))
        more.tap()

        try select(compound)
        try verifyCount("0", neighbor: "1")
        XCTAssertFalse(app.buttons["habit.mark"].exists)
        try tap(open)
        XCTAssertTrue(morning.waitForExistence(timeout: 8))
        XCTAssertTrue(evening.exists)
        XCTAssertLessThan(morning.frame.minY, evening.frame.minY)
        XCTAssertFalse(morningDone.exists)

        try tap(morning)
        XCTAssertTrue(unconfirmed.waitForExistence(timeout: 12))
        XCTAssertFalse(morningDone.exists)
        XCTAssertFalse(reload.exists)
        _ = try await habitFixtureRequest(endpoint, action: "allow_retry", method: "POST", status: 204)
        try tap(retry)
        XCTAssertTrue(reload.waitForExistence(timeout: 8))
        XCTAssertTrue(app.staticTexts["habit.part.mark.saved"].exists)
        XCTAssertFalse(retry.exists)

        try tap(reload)
        XCTAssertTrue(morningDone.waitForExistence(timeout: 8))
        XCTAssertFalse(morning.exists)
        XCTAssertTrue(evening.isEnabled)
        try verifyCount("1", neighbor: "1")

        try tap(evening)
        try await waitForHabitFixture(endpoint) { $0.waiting }
        let closingParts = acceptance == "close"
        let close = app.buttons["habit.parts.close"]
        let logout = app.navigationBars["Зубы"].buttons["habit.signOut"]
        let week = elements["habit.week.\(compound)"].firstMatch
        if closingParts {
            try tap(close)
            XCTAssertTrue(close.waitForNonExistence(timeout: 4))
        } else {
            XCTAssertTrue(logout.exists)
            logout.tap()
            XCTAssertTrue(week.waitForNonExistence(timeout: 4))
        }
        let held = try await habitFixtureRequest(endpoint, action: "status", status: 200)
        XCTAssertFalse(try JSONDecoder().decode(EntryRelayStatus.self, from: held).completed)
        _ = try await habitFixtureRequest(endpoint, action: "release", method: "POST", status: 204)
        try await waitForHabitFixture(endpoint) { $0.completed }

        if closingParts {
            try verifyCount("2", neighbor: "1")
            XCTAssertTrue(open.exists)
            XCTAssertFalse(close.exists)
        } else {
            XCTAssertTrue(app.textFields["login.endpoint"].waitForExistence(timeout: 15))
            XCTAssertFalse(week.exists)
        }
        XCTAssertFalse(evening.exists)
    }

    private struct HabitPartFixtureIDs: Decodable {
        let morning: String
        let evening: String
    }

    @MainActor
    func testSetsDatedGoalForSimpleHabit() async throws {
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        guard env["LATELY_IOS_HABIT_GOAL_FIXTURE"] == "1" else {
            throw XCTSkip("Задайте LATELY_IOS_HABIT_GOAL_FIXTURE=1 для проверки цели привычки")
        }
        let endpoint = try diaryEndpoint(env, url: "LATELY_IOS_DEMO_URL", key: "LATELY_IOS_DEMO_KEY")
        let habitID = UUID().uuidString.lowercased()
        let name = "Цель \(habitID.prefix(6))"
        try await seedHabitForGoalTest(endpoint, id: habitID, name: name)
        let namespace = try DemoConfiguration.readNamespace(in: env) ?? UUID().uuidString
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": endpoint.address,
            "LATELY_IOS_DEMO_NAMESPACE": namespace,
            "LATELY_IOS_HABIT_TODAY": "2025-01-01",
        ]
        app.launch()
        signInToDemo(in: app, endpoint: endpoint)
        try openHabits(in: app, checkForLatePasswordPrompt: true)

        let row = app.descendants(matching: .any)["habit.item.\(habitID)"].firstMatch
        let more = app.buttons["habit.list.more"]
        let clock = ContinuousClock()
        let listDeadline = clock.now + .seconds(12)
        while !row.waitForExistence(timeout: 3), more.exists, clock.now < listDeadline {
            if !more.isHittable { dismissSavePasswordPrompt(in: app, installMonitor: false) }
            try scrollToDiaryRow(more, in: app)
            more.tap()
        }
        if !row.isHittable { dismissSavePasswordPrompt(in: app, installMonitor: false) }
        try scrollToDiaryRow(row, in: app)
        tapDiaryElement(row, in: app, horizontalFraction: 0.18)
        let open = app.buttons["habit.goal.open"]
        if !open.waitForExistence(timeout: 3), row.exists {
            dismissSavePasswordPrompt(in: app, installMonitor: false)
            try scrollToDiaryRow(row, in: app)
            tapDiaryElement(row, in: app, horizontalFraction: 0.18)
        }
        let nextDay = app.buttons["habit.goal.nextDay"]
        let repetitions = app.textFields["habit.goal.repetitions"]
        let save = app.buttons["habit.goal.save"]
        let saved = app.staticTexts["habit.goal.saved"]
        let count = app.staticTexts["habit.count.2025-01-01"]

        func verifyLabel(_ element: XCUIElement, _ label: String) throws {
            try scrollToDiaryRow(element, in: app)
            let expectation = XCTNSPredicateExpectation(predicate: NSPredicate(format: "label == %@", label), object: element)
            XCTAssertEqual(XCTWaiter.wait(for: [expectation], timeout: 8), .completed)
        }

        func openGoal(daysFromToday: Int) throws {
            try scrollToDiaryRow(open, in: app)
            open.tap()
            if !repetitions.waitForExistence(timeout: 2), open.exists {
                try scrollToDiaryRow(open, in: app)
                // Tap the label if the list did not deliver the synthesized center tap.
                tapDiaryElement(open, in: app, horizontalFraction: 0.18)
            }
            if !repetitions.isHittable { dismissSavePasswordPrompt(in: app, installMonitor: false) }
            try scrollToDiaryRow(repetitions, in: app)
            for _ in 0..<daysFromToday { nextDay.tap() }
        }

        func setGoal(_ value: String, on date: String) throws {
            let current = repetitions.value as? String ?? ""
            let deleteCount = Int64(current) == nil ? 0 : current.count
            if !repetitions.isHittable { dismissSavePasswordPrompt(in: app, installMonitor: false) }
            repetitions.tap()
            repetitions.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: deleteCount) + value)
            XCTAssertEqual(repetitions.value as? String, value)
            try scrollToDiaryRow(save, in: app)
            save.tap()
            try verifyLabel(saved, "Изменение для \(date) сохранено.")
        }

        XCTAssertTrue(open.waitForExistence(timeout: 10))
        let mark = app.buttons["habit.mark"]
        try scrollToDiaryRow(mark, in: app)
        mark.tap()
        try verifyLabel(count, "1")

        try openGoal(daysFromToday: 0)
        XCTAssertFalse(save.isEnabled)
        try setGoal("2", on: "2025-01-01")
        try verifyLabel(app.staticTexts["habit.goal.2025-01-01"], "2")

        try openGoal(daysFromToday: 1)
        try setGoal("3", on: "2025-01-02")
        try verifyLabel(app.staticTexts["habit.goal.2025-01-02"], "3")

        try openGoal(daysFromToday: 2)
        let remove = app.buttons["habit.goal.remove"]
        try scrollToDiaryRow(remove, in: app)
        remove.tap()
        try verifyLabel(saved, "Изменение для 2025-01-03 сохранено.")
        try verifyLabel(app.staticTexts["habit.goal.2025-01-01"], "2")
        try verifyLabel(app.staticTexts["habit.goal.2025-01-02"], "3")
        try verifyLabel(app.staticTexts["habit.day.2025-01-03"], "2025-01-03")
        XCTAssertFalse(app.staticTexts["habit.goal.2025-01-03"].exists)
        try verifyLabel(count, "1")

        try openGoal(daysFromToday: 0)
        try scrollToDiaryRow(save, in: app)
        save.tap()
        XCTAssertTrue(app.staticTexts["habit.goal.error"].waitForExistence(timeout: 8))
        app.navigationBars[name].buttons["habit.signOut"].tap()
        XCTAssertTrue(app.textFields["login.endpoint"].waitForExistence(timeout: 15))
        XCTAssertFalse(open.exists)
    }

    private func seedHabitForGoalTest(_ endpoint: DiaryEndpoint, id: String, name: String) async throws {
        struct SetupSession: Decodable {
            let accessToken: String
            enum CodingKeys: String, CodingKey { case accessToken = "access_token" }
        }

        let data = try await fixtureRequest(endpoint, path: "/v1/auth/sessions", method: "POST", status: 201,
                                            body: ["credential": endpoint.credential])
        let token = try JSONDecoder().decode(SetupSession.self, from: data).accessToken
        func revoke() async throws {
            _ = try await fixtureRequest(endpoint, path: "/v1/auth/session", method: "DELETE", status: 204, token: token)
        }
        do {
            _ = try await fixtureRequest(endpoint, path: "/v1/habits/\(id)", method: "PUT", status: 201,
                                         body: ["name": name], token: token)
        } catch {
            try? await revoke()
            throw error
        }
        try await revoke()
    }

    @MainActor
    func testCreatesSimpleHabitAndKeepsTheSameRequest() async throws {
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        guard env["LATELY_IOS_HABIT_CREATE_FIXTURE"] == "1" else {
            throw XCTSkip("Задайте LATELY_IOS_HABIT_CREATE_FIXTURE=1 для проверки создания привычки")
        }
        let endpoint = try diaryEndpoint(env, url: "LATELY_IOS_DEMO_URL", key: "LATELY_IOS_DEMO_KEY")
        let namespace = try DemoConfiguration.readNamespace(in: env) ?? UUID().uuidString
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": endpoint.address,
            "LATELY_IOS_DEMO_NAMESPACE": namespace,
            "LATELY_IOS_HABIT_TODAY": "2025-01-01",
        ]
        app.launch()
        signInToDemo(in: app, endpoint: endpoint)
        try openHabits(in: app)

        let elements = app.descendants(matching: .any)
        let empty = elements["habit.empty"].firstMatch
        let open = app.buttons["habit.create.open"]
        let nameField = app.textFields["habit.create.name"]
        let save = app.buttons["habit.create.save"]
        let retry = app.buttons["habit.create.retry"]
        let count = app.staticTexts["habit.count.2025-01-01"]
        let first = "Крем для рук"

        func submit(_ name: String) throws {
            XCTAssertTrue(open.waitForExistence(timeout: 8))
            open.tap()
            XCTAssertTrue(nameField.waitForExistence(timeout: 5))
            XCTAssertTrue(save.exists)
            XCTAssertFalse(save.isEnabled)
            nameField.tap()
            nameField.typeText(name)
            XCTAssertEqual(nameField.value as? String, name)
            try scrollToDiaryRow(save, in: app)
            XCTAssertTrue(save.isEnabled)
            save.tap()
        }

        func verifyCount(_ expected: String) throws {
            try scrollToDiaryRow(count, in: app)
            let value = XCTNSPredicateExpectation(predicate: NSPredicate(format: "label == %@", expected), object: count)
            guard XCTWaiter.wait(for: [value], timeout: 8) == .completed else {
                throw EntryRelayError("Ожидалось \(expected) отметок, показано \(count.label)")
            }
        }

        XCTAssertTrue(empty.waitForExistence(timeout: 8))
        try submit(first)
        XCTAssertTrue(app.staticTexts["habit.create.unconfirmed"].waitForExistence(timeout: 12))
        XCTAssertFalse(nameField.exists && nameField.isEnabled)
        let data = try await habitFixtureRequest(endpoint, action: "created", status: 200)
        let receipt = try JSONDecoder().decode(HabitCreationFixtureReceipt.self, from: data)
        let week = elements["habit.week.\(receipt.id)"].firstMatch
        XCTAssertFalse(week.exists)
        _ = try await habitFixtureRequest(endpoint, action: "allow_retry", method: "POST", status: 204)
        XCTAssertTrue(retry.isEnabled)
        retry.tap()

        XCTAssertTrue(week.waitForExistence(timeout: 8))
        try verifyCount("0")
        let mark = app.buttons["habit.mark"]
        try scrollToDiaryRow(mark, in: app)
        mark.tap()
        try verifyCount("1")

        app.navigationBars[first].buttons["BackButton"].tap()
        let row = elements["habit.item.\(receipt.id)"].firstMatch
        XCTAssertTrue(row.waitForExistence(timeout: 8))
        XCTAssertEqual(app.staticTexts.matching(NSPredicate(format: "label == %@", first)).count, 1)
        XCTAssertFalse(empty.exists)

        try submit("Прогулка")
        try await waitForHabitFixture(endpoint) { $0.waiting }
        let logout = app.navigationBars["Привычки"].buttons["habit.signOut"]
        XCTAssertTrue(logout.exists)
        XCTAssertTrue(elements["habit.create.saving"].firstMatch.exists)
        logout.tap()
        XCTAssertTrue(elements["habit.list"].firstMatch.waitForNonExistence(timeout: 4))
        let held = try await habitFixtureRequest(endpoint, action: "status", status: 200)
        XCTAssertFalse(try JSONDecoder().decode(EntryRelayStatus.self, from: held).completed)
        _ = try await habitFixtureRequest(endpoint, action: "release", method: "POST", status: 204)
        try await waitForHabitFixture(endpoint) { $0.completed }
        XCTAssertTrue(app.textFields["login.endpoint"].waitForExistence(timeout: 15))
        XCTAssertFalse(app.navigationBars["Прогулка"].exists)
        XCTAssertFalse(elements["habit.list"].firstMatch.exists)
        XCTAssertFalse(nameField.exists)
    }

    private struct HabitCreationFixtureReceipt: Decodable {
        let id: String
    }

    @MainActor
    func testCreatesCompoundHabitAndMarksOnePart() async throws {
        continueAfterFailure = false
        let env = ProcessInfo.processInfo.environment
        guard env["LATELY_IOS_HABIT_COMPOUND_FIXTURE"] == "1" else {
            throw XCTSkip("Задайте LATELY_IOS_HABIT_COMPOUND_FIXTURE=1 для проверки составной привычки")
        }
        let endpoint = try diaryEndpoint(env, url: "LATELY_IOS_DEMO_URL", key: "LATELY_IOS_DEMO_KEY")
        let namespace = try DemoConfiguration.readNamespace(in: env) ?? UUID().uuidString
        let app = XCUIApplication()
        let today = "2025-01-01"
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": endpoint.address,
            "LATELY_IOS_DEMO_NAMESPACE": namespace,
            "LATELY_IOS_HABIT_TODAY": today,
        ]
        app.launch()
        signInToDemo(in: app, endpoint: endpoint)
        try openHabits(in: app)

        let elements = app.descendants(matching: .any)
        let empty = elements["habit.empty"].firstMatch
        let open = app.buttons["habit.create.compound.open"]
        let name = app.textFields["habit.create.compound.name"]
        let addPart = app.buttons["habit.create.compound.addPart"]
        let save = app.buttons["habit.create.save"]
        let retry = app.buttons["habit.create.retry"]
        let parts = (0..<3).map { app.textFields["habit.create.compound.part.\($0)"] }
        let count = app.staticTexts["habit.count.\(today)"]

        func tap(_ element: XCUIElement) throws {
            try scrollToDiaryRow(element, in: app)
            element.tap()
        }

        func enter(_ value: String, in field: XCUIElement, replacing: Bool = false) throws {
            try scrollToDiaryRow(field, in: app)
            field.coordinate(withNormalizedOffset: CGVector(dx: replacing ? 0.9 : 0.12, dy: 0.5)).tap()
            if replacing, let previous = field.value as? String {
                field.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: previous.count))
            }
            field.typeText(value)
            XCTAssertEqual(field.value as? String, value)
        }

        func verifyCount(_ expected: String) throws {
            try scrollToDiaryRow(count, in: app)
            let value = XCTNSPredicateExpectation(predicate: NSPredicate(format: "label == %@", expected), object: count)
            guard XCTWaiter.wait(for: [value], timeout: 8) == .completed else {
                throw EntryRelayError("Ожидалось \(expected) отметок, показано \(count.label)")
            }
        }

        XCTAssertTrue(empty.waitForExistence(timeout: 8))
        try tap(open)
        try enter("Зубы", in: name)
        try enter("Утро", in: parts[0])
        try enter(" Утро ", in: parts[1])
        try tap(addPart)
        try scrollToDiaryRow(save, in: app)
        XCTAssertFalse(save.isEnabled)
        try enter("После обеда", in: parts[2])
        try tap(save)

        XCTAssertTrue(app.staticTexts["habit.create.invalid"].waitForExistence(timeout: 8))
        XCTAssertEqual(parts[2].value as? String, "После обеда")
        try enter("Вечер", in: parts[1], replacing: true)
        try tap(save)
        XCTAssertTrue(app.staticTexts["habit.create.unconfirmed"].waitForExistence(timeout: 12))
        XCTAssertFalse(name.isEnabled)
        XCTAssertFalse(parts[1].isEnabled)
        XCTAssertFalse(addPart.isEnabled)
        let data = try await habitFixtureRequest(endpoint, action: "created", status: 200)
        let receipt = try JSONDecoder().decode(CompoundCreationFixtureReceipt.self, from: data)
        XCTAssertEqual(receipt.parts.map(\.name), ["Утро", "Вечер", "После обеда"])
        let week = elements["habit.week.\(receipt.id)"].firstMatch
        XCTAssertFalse(week.exists)
        _ = try await habitFixtureRequest(endpoint, action: "allow_retry", method: "POST", status: 204)
        try tap(retry)

        XCTAssertTrue(week.waitForExistence(timeout: 8))
        try verifyCount("0")
        XCTAssertEqual(app.staticTexts["habit.goal.\(today)"].label, "3")
        XCTAssertFalse(app.staticTexts["habit.goal.2024-12-31"].exists)
        try tap(app.buttons["habit.parts.open"])
        let labels = receipt.parts.map { app.staticTexts["habit.part.\($0.id)"] }
        let order = try labels.map { label in
            try scrollToDiaryRow(label, in: app)
            return label.label
        }
        XCTAssertEqual(order, receipt.parts.map(\.name))
        XCTAssertLessThan(labels[0].frame.minY, labels[1].frame.minY)
        XCTAssertLessThan(labels[1].frame.minY, labels[2].frame.minY)

        let morning = receipt.parts[0].id
        try tap(app.buttons["habit.part.mark.\(morning)"])
        let done = app.staticTexts["habit.part.completed.\(morning)"]
        XCTAssertTrue(done.waitForExistence(timeout: 8))
        for part in receipt.parts.dropFirst() {
            XCTAssertTrue(app.buttons["habit.part.mark.\(part.id)"].isEnabled)
        }
        try verifyCount("1")
        XCTAssertEqual(app.staticTexts["habit.goal.\(today)"].label, "3")
        app.navigationBars["Зубы"].buttons["BackButton"].tap()
        XCTAssertTrue(elements["habit.item.\(receipt.id)"].firstMatch.waitForExistence(timeout: 8))
        XCTAssertEqual(app.staticTexts.matching(NSPredicate(format: "label == %@", "Зубы")).count, 1)
    }

    @MainActor
    func testRecordsWellbeingAndReplaysAfterLostReply() async throws {
        let env = ProcessInfo.processInfo.environment
        guard env["LATELY_IOS_WELLBEING_FIXTURE"] == "1" else {
            throw XCTSkip("Нужен локальный стенд самочувствия")
        }
        continueAfterFailure = false
        let endpoint = try diaryEndpoint(env, url: "LATELY_IOS_WELLBEING_URL", key: "LATELY_IOS_WELLBEING_KEY")
        let app = XCUIApplication()
        app.launchEnvironment = [
            "LATELY_IOS_DEMO_URL": endpoint.address,
            "LATELY_IOS_DEMO_NAMESPACE": UUID().uuidString,
            "LATELY_IOS_WELLBEING_DATE": "2024-02-29",
        ]
        app.launch()
        signInToDemo(in: app, endpoint: endpoint)

        let actions = app.buttons["history.actions"]
        let open = app.buttons["wellbeing.open"]
        let close = app.buttons["wellbeing.close"]
        let save = app.buttons["wellbeing.save"]
        let elements = app.descendants(matching: .any)
        let empty = elements["wellbeing.empty"].firstMatch
        let energy = app.buttons["wellbeing.energy"]
        let mood = app.buttons["wellbeing.mood"]

        func showDay() throws {
            guard actions.waitForExistence(timeout: 8) else { throw EntryRelayError("Меню истории не открылось") }
            actions.tap()
            if !open.waitForExistence(timeout: 3) {
                dismissSavePasswordPrompt(in: app, installMonitor: false)
                if !open.exists { actions.tap() }
            }
            guard open.waitForExistence(timeout: 5) else { throw EntryRelayError("Самочувствие не появилось в меню") }
            open.tap()
            if !close.waitForExistence(timeout: 3), open.exists {
                tapDiaryElement(open, in: app)
            }
            guard close.waitForExistence(timeout: 10) else {
                saveDiaryScreenshot(app, name: "WellbeingDidNotOpen")
                throw EntryRelayError("Экран самочувствия не открылся")
            }
        }

        func choose(_ picker: XCUIElement, _ item: String) {
            XCTAssertTrue(picker.waitForExistence(timeout: 5))
            picker.tap()
            let value = app.buttons[item]
            XCTAssertTrue(value.waitForExistence(timeout: 5))
            value.tap()
        }

        func stand(_ action: String, method: String = "GET", status: Int) async throws -> Data {
            try await fixtureRequest(endpoint, path: "/__wellbeing_smoke/\(action)", method: method, status: status)
        }

        func waitForSavedRequest() async throws {
            let clock = ContinuousClock()
            let deadline = clock.now + .seconds(8)
            repeat {
                let state = try await stand("status", status: 200)
                if try JSONDecoder().decode(EntryRelayStatus.self, from: state).waiting { return }
                try await Task.sleep(for: .milliseconds(100))
            } while clock.now < deadline
            throw EntryRelayError("Стенд не получил сохранённую отметку")
        }

        try showDay()
        XCTAssertTrue(empty.waitForExistence(timeout: 8))
        XCTAssertFalse(save.isEnabled)
        choose(energy, "wellbeing.energy.4")
        XCTAssertTrue(save.isEnabled)
        save.tap()
        XCTAssertTrue(elements["wellbeing.saving"].firstMatch.waitForExistence(timeout: 8))
        try await waitForSavedRequest()
        XCTAssertFalse(save.isEnabled)
        _ = try await stand("release", method: "POST", status: 204)

        XCTAssertTrue(elements["wellbeing.unconfirmed"].firstMatch.waitForExistence(timeout: 12))
        let retry = app.buttons["wellbeing.retry"]
        XCTAssertTrue(retry.isEnabled)
        XCTAssertFalse(energy.isEnabled)
        retry.tap()
        let first = try await stand("marks/1", status: 200)
        let morning = try XCTUnwrap(JSONDecoder().decode([WellbeingFixtureEntry].self, from: first).first)
        let morningRow = elements["wellbeing.entry.\(morning.id)"].firstMatch
        XCTAssertTrue(morningRow.waitForExistence(timeout: 8))
        XCTAssertTrue(morningRow.label.contains("Энергия"))
        XCTAssertTrue(morningRow.label.contains("4"))
        XCTAssertFalse(morningRow.label.contains("Настроение"))

        try scrollToDiaryRow(mood, in: app)
        choose(mood, "wellbeing.mood.8")
        choose(energy, "wellbeing.energy.7")
        save.tap()
        let both = try await stand("marks/2", status: 200)
        let entries = try JSONDecoder().decode([WellbeingFixtureEntry].self, from: both)
        XCTAssertEqual(entries.map(\.id).first, morning.id)
        let evening = try XCTUnwrap(entries.last)
        let eveningRow = elements["wellbeing.entry.\(evening.id)"].firstMatch
        XCTAssertTrue(eveningRow.waitForExistence(timeout: 8))
        XCTAssertTrue(eveningRow.label.contains("Настроение"))
        XCTAssertTrue(eveningRow.label.contains("8"))
        XCTAssertTrue(eveningRow.label.contains("Энергия"))
        XCTAssertTrue(eveningRow.label.contains("7"))

        close.tap()
        try showDay()
        XCTAssertTrue(morningRow.waitForExistence(timeout: 8))
        XCTAssertTrue(eveningRow.waitForExistence(timeout: 8))
        XCTAssertLessThan(morningRow.frame.minY, eveningRow.frame.minY)

        let next = app.buttons["wellbeing.nextDay"]
        try scrollToDiaryRow(next, in: app)
        next.tap()
        XCTAssertTrue(empty.waitForExistence(timeout: 8))
        XCTAssertFalse(morningRow.exists)
        XCTAssertFalse(eveningRow.exists)
        close.tap()

        XCTAssertTrue(actions.waitForExistence(timeout: 8))
        actions.tap()
        app.buttons["Выйти"].tap()
        XCTAssertTrue(app.textFields["login.endpoint"].waitForExistence(timeout: 10))
    }

    private struct WellbeingFixtureEntry: Decodable {
        let id: String
    }

    private struct CompoundCreationFixtureReceipt: Decodable {
        let id: String
        let parts: [Part]

        struct Part: Decodable {
            let id: String
            let name: String
        }
    }

    @MainActor
    private func openHabits(in app: XCUIApplication, checkForLatePasswordPrompt: Bool = false) throws {
        let actions = app.buttons["history.actions"]
        let open = app.buttons["habit.open"]
        let close = app.buttons["habit.close"]
        guard actions.waitForExistence(timeout: 5) else { throw EntryRelayError("Меню «Действия» не найдено") }
        actions.tap()
        let menuOpened = open.waitForExistence(timeout: 3)
        let passwordSheet = app.sheets.matching(NSPredicate(
            format: "label ==[c] %@ OR label ==[c] %@", "Сохранить пароль?", "Save Password?"
        )).firstMatch
        if !menuOpened || (checkForLatePasswordPrompt && passwordSheet.exists) {
            dismissSavePasswordPrompt(in: app, installMonitor: false)
            // The password interruption can consume the first tap on the menu.
            if !open.exists {
                actions.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
            }
        }
        guard open.waitForExistence(timeout: 4) else { throw EntryRelayError("Пункт «Привычки» не появился") }
        // The menu's top overlay can cover the first item's center on iOS 26.
        open.coordinate(withNormalizedOffset: CGVector(dx: 0.6, dy: 0.9)).tap()
        if !close.waitForExistence(timeout: 3) {
            if checkForLatePasswordPrompt {
                dismissSavePasswordPrompt(in: app, installMonitor: false)
                if !open.exists, !close.exists {
                    actions.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
                }
            }
            if !close.exists, open.waitForExistence(timeout: 3) {
                tapDiaryElement(open, in: app, horizontalFraction: 0.6, verticalFraction: 0.9)
            }
        }
        guard close.waitForExistence(timeout: 5) else { throw EntryRelayError("Экран привычек не открылся") }
    }

    private func habitFixtureRequest(
        _ endpoint: DiaryEndpoint, action: String, method: String = "GET", status: Int
    ) async throws -> Data {
        try await fixtureRequest(endpoint, path: "/__habit_smoke/\(action)", method: method, status: status)
    }

    private func waitForHabitFixture(
        _ endpoint: DiaryEndpoint, until ready: (EntryRelayStatus) -> Bool
    ) async throws {
        let clock = ContinuousClock()
        let deadline = clock.now + .seconds(8)
        repeat {
            let data = try await habitFixtureRequest(endpoint, action: "status", status: 200)
            if ready(try JSONDecoder().decode(EntryRelayStatus.self, from: data)) { return }
            try await Task.sleep(for: .milliseconds(100))
        } while clock.now < deadline
        throw EntryRelayError("Стенд не подтвердил состояние отложенного чтения")
    }

    private struct EntryRelayStatus: Decodable {
        let waiting: Bool
        let completed: Bool
    }

    private func waitForEntryRelay(
        _ endpoint: DiaryEndpoint, until ready: (EntryRelayStatus) -> Bool
    ) async throws {
        let clock = ContinuousClock()
        let deadline = clock.now + .seconds(8)
        repeat {
            if ready(try await entryRelayStatus(endpoint)) { return }
            try await Task.sleep(for: .milliseconds(100))
        } while clock.now < deadline
        throw EntryRelayError("Статус стенда не изменился")
    }

    private func entryRelayStatus(_ endpoint: DiaryEndpoint) async throws -> EntryRelayStatus {
        let data = try await entryRelayRequest(endpoint, path: "status", method: "GET", status: 200)
        return try JSONDecoder().decode(EntryRelayStatus.self, from: data)
    }

    private func entryRelayRequest(
        _ endpoint: DiaryEndpoint, path: String, method: String, status: Int
    ) async throws -> Data {
        try await fixtureRequest(endpoint, path: "/__entry_smoke/\(path)", method: method, status: status)
    }

    private func fixtureRequest(
        _ endpoint: DiaryEndpoint, path: String, method: String, status: Int,
        body: [String: String]? = nil, token: String? = nil
    ) async throws -> Data {
        guard let url = URL(string: "\(endpoint.address)\(path)") else {
            throw EntryRelayError("Некорректный адрес стенда")
        }
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 3)
        request.httpMethod = method
        if let body {
            request.httpBody = try JSONEncoder().encode(body)
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        if let token { request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization") }
        let (data, response) = try await URLSession.shared.data(for: request)
        guard (response as? HTTPURLResponse)?.statusCode == status else {
            throw EntryRelayError("Неожиданный ответ стенда")
        }
        return data
    }

    private struct EntryRelayError: LocalizedError {
        let message: String
        init(_ message: String) { self.message = message }
        var errorDescription: String? { message }
    }

    @MainActor
    private func replaceDiaryText(with value: String, in field: XCUIElement, app: XCUIApplication) {
        tapDiaryElement(field, in: app, horizontalFraction: 0.9)
        let previous = field.value as? String ?? ""
        if !previous.isEmpty {
            field.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: previous.count))
        }
        field.typeText(value)
        XCTAssertEqual(field.value as? String, value)
    }

    private struct DiaryEndpoint {
        let address: String
        let credential: String
    }

    private func diaryEndpoint(_ env: [String: String], url: String, key: String) throws -> DiaryEndpoint {
        guard let address = env[url], let port = URLComponents(string: address)?.port,
              (1...65535).contains(port), address == "http://127.0.0.1:\(port)",
              let credential = env[key],
              credential.range(of: #"\A[A-Za-z0-9_-]{24,128}\z"#, options: .regularExpression) != nil else {
            throw DiaryConfigurationError()
        }
        return DiaryEndpoint(address: address, credential: credential)
    }

    private struct DiaryConfigurationError: LocalizedError {
        var errorDescription: String? { "Передайте два локальных адреса и два временных ключа демостенда" }
    }

    @MainActor
    private func signInToDemo(in app: XCUIApplication, endpoint: DiaryEndpoint) {
        let address = app.textFields["login.endpoint"]
        XCTAssertTrue(address.waitForExistence(timeout: 10))
        if let previous = address.value as? String, previous != endpoint.address {
            address.coordinate(withNormalizedOffset: CGVector(dx: 0.9, dy: 0.5)).tap()
            address.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: previous.count))
            address.typeText(endpoint.address)
        }
        XCTAssertEqual(address.value as? String, endpoint.address)
        let credential = app.secureTextFields["login.credential"]
        credential.tap()
        let focused = NSPredicate(format: "hasKeyboardFocus == YES")
        if !focused.evaluate(with: credential) {
            tapDiaryElement(credential, in: app, horizontalFraction: 0.12)
        }
        let focus = XCTNSPredicateExpectation(predicate: focused, object: credential)
        XCTAssertEqual(XCTWaiter.wait(for: [focus], timeout: 5), .completed, "Поле ключа входа не получило фокус")
        credential.typeText(endpoint.credential)
        app.buttons["login.submit"].tap()

        XCTAssertTrue(app.buttons["history.actions"].waitForExistence(timeout: 15))
        dismissSavePasswordPrompt(in: app)
    }

    @MainActor
    private func signInAndOpenDiary(in app: XCUIApplication, endpoint: DiaryEndpoint) {
        signInToDemo(in: app, endpoint: endpoint)
        let open = app.buttons["diary.open"]
        XCTAssertTrue(open.waitForExistence(timeout: 5))
        tapDiaryElement(open, in: app)

        let diary = app.buttons["diary.close"]
        if !diary.waitForExistence(timeout: 2) {
            dismissSavePasswordPrompt(in: app, installMonitor: false)
            if !diary.exists && open.exists { open.tap() }
        }
        XCTAssertTrue(diary.waitForExistence(timeout: 5))
    }

    @MainActor
    private func tapDiaryElement(
        _ element: XCUIElement, in app: XCUIApplication,
        horizontalFraction: CGFloat = 0.5,
        verticalFraction: CGFloat = 0.5,
        file: StaticString = #filePath, line: UInt = #line
    ) {
        guard element.exists else {
            XCTFail("Элемент дневника не найден", file: file, line: line)
            return
        }
        let frame = element.frame
        let appFrame = app.frame
        let point = CGPoint(x: frame.minX + frame.width * horizontalFraction, y: frame.minY + frame.height * verticalFraction)
        guard !frame.isEmpty, appFrame.contains(point) else {
            XCTFail("Точка нажатия элемента дневника вне видимой области", file: file, line: line)
            return
        }
        // XCUITest can report an invalid hit point for visible SwiftUI elements.
        app.coordinate(withNormalizedOffset: .zero).withOffset(CGVector(
            dx: point.x - appFrame.minX, dy: point.y - appFrame.minY
        )).tap()
    }

    @MainActor
    private func saveDiaryScreenshot(_ app: XCUIApplication, name: String) {
        let attachment = XCTAttachment(screenshot: app.screenshot())
        attachment.name = name
        attachment.lifetime = .keepAlways
        add(attachment)
    }
    #endif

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
    @discardableResult
    private func dismissSavePasswordPrompt(in app: XCUIApplication, installMonitor: Bool = true) -> Bool {
        let promptTitle = NSPredicate(
            format: "label ==[c] %@ OR label ==[c] %@", "Сохранить пароль?", "Save Password?"
        )
        let declineLabel = NSPredicate(
            format: "label ==[c] %@ OR label ==[c] %@", "Не сейчас", "Not Now"
        )
        func hasPasswordPrompt(in element: XCUIElement) -> Bool {
            promptTitle.evaluate(with: element)
                || element.descendants(matching: .any).matching(promptTitle).firstMatch.exists
        }

        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        for surface in [app, springboard] {
            let decline = surface.buttons.matching(declineLabel).firstMatch
            if decline.waitForExistence(timeout: 3), hasPasswordPrompt(in: surface) {
                decline.tap()
                let dismissed = decline.waitForNonExistence(timeout: 3)
                XCTAssertTrue(dismissed)
                return dismissed
            }
        }

        // A remote system dialog can be reported only as an interruption on the next tap.
        guard installMonitor else { return false }
        addUIInterruptionMonitor(withDescription: "Подсказка о сохранении тестового ключа") { prompt in
            guard hasPasswordPrompt(in: prompt) else { return false }
            let decline = prompt.buttons.matching(declineLabel).firstMatch
            guard decline.exists else { return false }
            decline.tap()
            return true
        }
        return false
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
