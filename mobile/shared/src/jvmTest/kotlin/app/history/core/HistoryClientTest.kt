package app.history.core

import androidx.sqlite.driver.bundled.BundledSQLiteDriver
import io.ktor.client.HttpClient
import io.ktor.client.engine.mock.MockEngine
import io.ktor.client.engine.mock.respond
import io.ktor.client.engine.mock.toByteArray
import io.ktor.http.ContentType
import io.ktor.http.HttpHeaders
import io.ktor.http.HttpMethod
import io.ktor.http.HttpStatusCode
import io.ktor.http.content.OutgoingContent
import io.ktor.http.content.TextContent
import io.ktor.http.encodedPath
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.launch
import kotlinx.coroutines.test.runTest
import kotlinx.io.IOException
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import java.nio.file.Files
import java.nio.file.Path
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFails
import kotlin.test.assertFalse
import kotlin.test.assertIs
import kotlin.test.assertNotEquals
import kotlin.test.assertNotNull
import kotlin.test.assertNull
import kotlin.test.assertTrue

class HistoryClientTest {
    @Test
    fun readsFoodDayOverviewAfterCreatingCorrectingAndDeletingAMeal() = runTest {
        withDatabase { path ->
            val control = original.copy(
                id = "46e01181-382a-429c-8e2b-08b752ba0d85", grams = 100, proteinMgPer100g = 10_000, proteinMg = 10_000,
            )
            val created = control.copy(
                id = correctionMealId, recordedAt = "2026-11-24T12:00:00Z", grams = 50, proteinMg = 5_000,
            )
            val corrected = created.copy(grams = 75, proteinMg = 7_500, revision = 2)
            val date = control.date
            val emptyDate = "2026-11-23"
            val estimateDate = "2026-11-25"
            val knownZeroDate = "2026-11-26"
            val estimate = AmountRange(1_500, 2_000)
            fun contribution(meal: MealEntry) = FoodDayMeal(
                meal.id, meal.name, null, meal.proteinMg?.toLong(), null, meal.date, null, FoodDayMealBasis.RECORDED_DATE,
            )
            fun overviewPayload(
                date: String, meals: List<FoodDayMeal>, knownProtein: Long?, estimatedProtein: AmountRange? = null,
            ): String = historyJson.encodeToString(FoodDayOverview(
                summary = FoodDayOverviewSummary(
                    date = date, mealCount = meals.size.toLong(), mealsWithEnergy = 0, knownEnergyKcal = null,
                    mealsWithProtein = meals.count { it.proteinMg != null }.toLong(),
                    mealsWithEstimatedProtein = meals.count { it.estimatedProteinMg != null }.toLong(),
                    knownProteinMg = knownProtein, estimatedProteinMg = estimatedProtein,
                    totalProteinMg = knownProtein?.let { AmountRange(it, it) } ?: estimatedProtein,
                ),
                meals = meals,
            ))
            var serverCursor = "1"
            withHttp(MockEngine { request ->
                val route = request.url.encodedPath
                if (route != "/v1/auth/sessions") {
                    assertEquals(HttpMethod.Get, request.method)
                    assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                }
                when (route) {
                    "/v1/auth/sessions" -> respond(sessionJSON, HttpStatusCode.Created)
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("1", listOf(control))))
                    "/v1/sync/changes" -> {
                        assertEquals(serverCursor, request.url.parameters["after"])
                        val page = when (serverCursor) {
                            "1" -> ChangePage("2", listOf(Change("2", "upsert", created.id, created)), false)
                            "2" -> ChangePage("3", listOf(Change("3", "upsert", corrected.id, corrected)), false)
                            "3" -> ChangePage("4", listOf(Change("4", "delete", corrected.id)), false)
                            "4" -> ChangePage("4", emptyList(), false)
                            else -> error("Unexpected cursor: $serverCursor")
                        }
                        serverCursor = page.cursor
                        respond(historyJson.encodeToString(page))
                    }
                    "/v1/nutrition/food-days/$date/overview" -> {
                        assertEquals("no-cache, no-store", request.headers[HttpHeaders.CacheControl])
                        val (meals, protein) = when (serverCursor) {
                            "1", "4" -> listOf(control) to 10_000L
                            "2" -> listOf(control, created) to 15_000L
                            "3" -> listOf(control, corrected) to 17_500L
                            else -> error("Unexpected cursor: $serverCursor")
                        }
                        respond(overviewPayload(date, meals.map(::contribution), protein))
                    }
                    "/v1/nutrition/food-days/$emptyDate/overview" -> respond(overviewPayload(emptyDate, emptyList(), null))
                    "/v1/nutrition/food-days/$estimateDate/overview" -> respond(
                        overviewPayload(estimateDate, listOf(contribution(control).copy(
                            recordedDate = estimateDate, proteinMg = null, estimatedProteinMg = estimate,
                        )), null, estimate),
                    )
                    "/v1/nutrition/food-days/$knownZeroDate/overview" -> respond(
                        overviewPayload(knownZeroDate, listOf(contribution(control).copy(recordedDate = knownZeroDate, proteinMg = 0)), 0),
                    )
                    else -> error("Unexpected request: $route")
                }
            }) { http ->
                val client = historyClient(http, path, TestVault(), allowLocalHttp = true)
                val controlState = HistoryState(true, listOf(control), HistoryStatus.READY)
                suspend fun readOverview(requestedDate: String): FoodDayOverview =
                    assertIs<FoodDayOverviewResult.Loaded>(client.loadFoodDayOverview(requestedDate)).overview
                suspend fun assertOverview(protein: Long, vararg meals: MealEntry) {
                    val overview = readOverview(date)
                    assertEquals(date, overview.summary.date)
                    assertEquals(meals.size.toLong(), overview.summary.mealCount)
                    assertEquals(meals.size.toLong(), overview.summary.mealsWithProtein)
                    assertEquals(protein, overview.summary.knownProteinMg)
                    assertEquals(AmountRange(protein, protein), overview.summary.totalProteinMg)
                    assertEquals(meals.map(::contribution), overview.meals)
                }
                assertEquals(controlState, client.signIn(origin, "fixture"))
                assertOverview(10_000, control)
                assertEquals(HistoryState(true, listOf(created, control), HistoryStatus.READY), client.refresh())
                assertOverview(15_000, control, created)
                assertEquals(HistoryState(true, listOf(corrected, control), HistoryStatus.READY), client.refresh())
                assertOverview(17_500, control, corrected)
                assertEquals(controlState, client.refresh())
                assertOverview(10_000, control)
                assertEquals(controlState, client.refresh())
                assertOverview(10_000, control)
                val empty = readOverview(emptyDate)
                assertTrue(empty.meals.isEmpty())
                assertEquals(0L, empty.summary.mealCount)
                assertNull(empty.summary.knownProteinMg)
                assertNull(empty.summary.totalProteinMg)
                val estimation = readOverview(estimateDate)
                assertEquals(0L, estimation.summary.mealsWithProtein)
                assertEquals(1L, estimation.summary.mealsWithEstimatedProtein)
                assertNull(estimation.summary.knownProteinMg)
                assertEquals(estimate, estimation.summary.estimatedProteinMg)
                assertEquals(estimate, estimation.summary.totalProteinMg)
                assertEquals(estimate, estimation.meals.single().estimatedProteinMg)
                val zero = readOverview(knownZeroDate)
                assertEquals(1L, zero.summary.mealsWithProtein)
                assertEquals(0L, zero.summary.knownProteinMg)
                assertEquals(AmountRange(0, 0), zero.summary.totalProteinMg)
                assertEquals(0L, zero.meals.single().proteinMg)
            }
        }
    }

    @Test
    fun replacesCachedProteinEstimateWhenCompositionIsConfirmed() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val productId = "9faa81b5-8808-4650-8a74-da9bdfdfb019"
            val versionId = "2bdc1dea-98e0-4cb3-b48e-9ecd943ac263"
            val estimate = original.copy(
                id = "2ebb8b3a-38a8-4227-8c9e-14bc1ff6481a",
                name = "Йогурт",
                grams = 100,
                proteinMgPer100g = null,
                proteinMg = null,
                productId = productId,
                proteinEstimate = ProteinEstimate(4800, "https://example.test/reference"),
                estimatedProteinMg = AmountRange(4800, 4800),
            )
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(estimate)))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val changes = """
                {
                    "cursor":"26","has_more":false,"changes":[{
                        "cursor":"26","kind":"upsert","meal_id":"${estimate.id}","meal":{
                            "id":"${estimate.id}","name":"${estimate.name}","date":"${estimate.date}",
                            "recorded_at":"${estimate.recordedAt}","grams":100,"revision":${estimate.revision + 1},
                            "product_id":"$productId","composition_version_id":"$versionId",
                            "protein_mg_per_100g":5200,"protein_mg":5200
                        }
                    }]
                }
            """.trimIndent()
            val confirmed = estimate.copy(
                revision = estimate.revision + 1,
                proteinMgPer100g = 5200,
                proteinMg = 5200,
                compositionVersionId = versionId,
                proteinEstimate = null,
                estimatedProteinMg = null,
            )
            withHttp(MockEngine { request ->
                assertEquals("/v1/sync/changes", request.url.encodedPath)
                assertEquals("25", request.url.parameters["after"])
                respond(changes)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(listOf(estimate), client.cached().meals)
                assertEquals(listOf(confirmed), client.refresh().meals)
            }
            withHttp(MockEngine { error("Opening the cache should not use the network") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(listOf(confirmed), client.cached().meals)
                assertEquals("26", cache.cursor(scope))
            }
        }
    }

    @Test
    fun keepsHouseholdMeasureAndEvidenceAfterOpeningCacheAgain() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(original)))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val mealId = "41012899-1082-4af2-a513-729f564bfb8f"
            val household = MealEntry(
                id = mealId,
                name = "Йогурт",
                date = original.date,
                recordedAt = "2026-11-24T12:00:00Z",
                proteinMgPer100g = 10000,
                proteinMg = null,
                revision = 1,
                householdPortion = HouseholdPortion(
                    unit = "tablespoon",
                    quantityMinMilli = 2000,
                    quantityMaxMilli = 2000,
                    sourceText = "Две ложки йогурта",
                    massStatus = "estimated",
                    evidence = HouseholdMeasureEvidence("personal_measure", "Моя ложка", AmountRange(12000, 16000)),
                    massMilliGrams = AmountRange(24000, 32000),
                    estimatedProteinMg = AmountRange(2400, 3200),
                ),
            )
            val changes = """
                {
                    "cursor":"26","has_more":false,"changes":[{
                        "cursor":"26","kind":"upsert","meal_id":"$mealId","meal":{
                            "id":"$mealId","name":"Йогурт","date":"2026-11-24","recorded_at":"2026-11-24T12:00:00Z",
                            "protein_mg_per_100g":10000,"protein_mg":null,"revision":1,
                            "household_portion":{
                                "unit":"tablespoon","quantity_min_milli":2000,"quantity_max_milli":2000,
                                "source_text":"Две ложки йогурта","mass_status":"estimated",
                                "evidence":{"kind":"personal_measure","description":"Моя ложка",
                                            "mass_per_unit_milli_grams":{"min":12000,"max":16000}},
                                "mass_milli_grams":{"min":24000,"max":32000},
                                "estimated_protein_mg":{"min":2400,"max":3200}
                            }
                        }
                    }]
                }
            """.trimIndent()
            withHttp(MockEngine { request ->
                assertEquals("/v1/sync/changes", request.url.encodedPath)
                assertEquals("25", request.url.parameters["after"])
                respond(changes)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(HistoryState(true, listOf(household, original), HistoryStatus.READY), client.refresh())
            }
            withHttp(MockEngine { error("Opening the cache should not use the network") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(HistoryState(true, listOf(household, original), HistoryStatus.CACHED), client.cached())
                assertEquals("26", cache.cursor(scope))
            }
        }
    }

    @Test
    fun keepsPreparedFractionWithoutGramsAfterSyncAndCacheReopen() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val mealId = "41012899-1082-4af2-a513-729f564bfb8f"
            val batchId = "00000000-0000-0000-0000-000000000001"
            val prepared = MealEntry(
                id = mealId,
                name = "Рагу",
                date = "2026-11-24",
                recordedAt = "2026-11-24T12:00:00Z",
                proteinMgPer100g = null,
                proteinMg = 5000,
                revision = 1,
                preparedPortion = PreparedPortion(batchId, BatchFraction(2, 5)),
            )
            val changes = """
                {
                    "cursor":"26","has_more":false,"changes":[{
                        "cursor":"26","kind":"upsert","meal_id":"$mealId","meal":{
                            "id":"$mealId","name":"Рагу","date":"2026-11-24","recorded_at":"2026-11-24T12:00:00Z",
                            "protein_mg_per_100g":null,"protein_mg":5000,"revision":1,
                            "prepared_portion":{"batch_id":"$batchId","fraction":{"numerator":2,"denominator":5}}
                        }
                    }]
                }
            """.trimIndent()
            withHttp(MockEngine { request ->
                assertEquals("/v1/sync/changes", request.url.encodedPath)
                assertEquals("25", request.url.parameters["after"])
                respond(changes)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(
                    HistoryState(true, listOf(prepared, mealBeforeCorrection), HistoryStatus.READY), client.refresh(),
                )
            }
            withHttp(MockEngine { request ->
                assertEquals("/v1/meals/$mealId/portion", request.url.encodedPath)
                respond("""{"code":"prepared_portion_requires_fraction"}""", HttpStatusCode.Conflict)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(
                    HistoryState(true, listOf(prepared, mealBeforeCorrection), HistoryStatus.CACHED), client.cached(),
                )
                assertEquals(
                    PortionCorrectionResult.Rejected(PortionCorrectionRejection.PREPARED_PORTION_REQUIRES_FRACTION),
                    client.correctPortion(correction.copy(mealId = mealId)),
                )
                assertEquals("26", cache.cursor(scope))
            }
        }
    }

    @Test
    fun restoresOfflineCorrectionWithoutChangingConfirmedHistory() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            BundledSQLiteDriver().open(path).use { db ->
                db.prepare("DROP TABLE pending_portion_correction").use { it.step() }
            }
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))

            withHttp(MockEngine { throw AssertionError("Saving a draft should not use the network") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueuePortionCorrection(correction))
            }
            withHttp(MockEngine { throw AssertionError("Restoring a draft should not use the network") }) { http ->
                val reopened = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(
                    HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.CACHED, listOf(correction)),
                    reopened.cached(),
                )
                assertEquals("25", cache.cursor(scope))
            }
        }
    }

    @Test
    fun keepsTheFirstDraftForAnOperationKeyAndReturnsDraftsInInsertionOrder() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            withHttp(MockEngine { throw AssertionError("Saving a draft should not use the network") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val first = correction.copy(idempotencyKey = "Z-first")
                val second = correction.copy(idempotencyKey = "A-second", grams = 20)
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueuePortionCorrection(first))
                assertEquals(
                    PortionCorrectionEnqueueResult.SAVED,
                    client.enqueuePortionCorrection(first.copy(mealId = first.mealId.uppercase())),
                )
                assertEquals(
                    PortionCorrectionEnqueueResult.OPERATION_KEY_REUSED,
                    client.enqueuePortionCorrection(first.copy(expectedRevision = 2)),
                )
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueuePortionCorrection(second))
                for (invalid in listOf(
                    correction.copy(grams = 0), correction.copy(grams = 100_001),
                    correction.copy(expectedRevision = 0), correction.copy(mealId = "unknown"),
                    correction.copy(idempotencyKey = "invalid key"),
                )) {
                    assertEquals(PortionCorrectionEnqueueResult.INVALID_REQUEST, client.enqueuePortionCorrection(invalid))
                }
                assertEquals(listOf(first, second), client.cached().pendingPortionCorrections)
            }
        }
    }

    @Test
    fun recoversDraftsOnlyForTheirAccountAndOriginAfterSignOutAndRefresh() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            HistoryCache(path).replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            val engine = MockEngine { request ->
                when (request.url.encodedPath) {
                    "/v1/auth/sessions" -> respond(sessionJSON, HttpStatusCode.Created)
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("26", listOf(mealAfterCorrection))))
                    "/v1/sync/changes" -> throw IOException("offline")
                    "/v1/auth/session" -> respond("", HttpStatusCode.NoContent)
                    else -> error("Unexpected request")
                }
            }
            withHttp(engine) { http ->
                val vault = TestVault()
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueuePortionCorrection(correction))
                assertEquals(
                    HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.OFFLINE, listOf(correction)),
                    client.refresh(),
                )
                assertEquals(HistoryState(false, emptyList(), HistoryStatus.SIGNED_OUT), client.signOut())
                assertEquals(PortionCorrectionEnqueueResult.AUTH_REQUIRED, client.enqueuePortionCorrection(correction))

                val anotherAccount = StoredSession(origin, "another-account", token)
                val anotherOrigin = StoredSession("https://example.org", accountID, token)
                for (session in listOf(anotherAccount, anotherOrigin)) {
                    vault.write(historyJson.encodeToString(session))
                    assertTrue(client.cached().pendingPortionCorrections.isEmpty())
                    val sameKeyInAnotherScope = correction.copy(grams = 10)
                    assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueuePortionCorrection(sameKeyInAnotherScope))
                    assertEquals(listOf(sameKeyInAnotherScope), client.cached().pendingPortionCorrections)
                }

                assertEquals(
                    HistoryState(true, listOf(mealAfterCorrection), HistoryStatus.READY, listOf(correction)),
                    client.signIn(origin, "fixture"),
                )
            }
        }
    }

    @Test
    fun rejectsInvalidVoiceCorrectionsBeforeTheyEnterTheQueue() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            withHttp(MockEngine { throw AssertionError("Saving a correction must not send HTTP") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val boundary = "\uFEFF" + "🫐".repeat(1999)
                for (invalid in listOf("", " \t\n\u0085\u00A0\u2028\u3000", "текст\u0000", boundary + "🫐", "\uD800", "\uDC00")) {
                    assertEquals(
                        PortionCorrectionEnqueueResult.INVALID_REQUEST,
                        client.enqueueVoicePortionCorrection(correction, invalid),
                    )
                }
                assertTrue(client.cached().pendingPortionCorrections.isEmpty())
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueueVoicePortionCorrection(correction, boundary))
                assertEquals(boundary, cache.nextPortionCorrection(scope)?.transcript)

                val controlText = correction.copy(idempotencyKey = "voice-control-text")
                // Go does not trim the separator control characters Kotlin may treat as whitespace.
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueueVoicePortionCorrection(controlText, "\u001C\u001F"))
                val ordinary = correction.copy(idempotencyKey = "ordinary-after-voice")
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueuePortionCorrection(ordinary))
                assertEquals(listOf(correction, controlText, ordinary), client.cached().pendingPortionCorrections)
            }
        }
    }

    @Test
    fun upgradesLegacyCorrectionQueueAndReplaysVoiceTranscriptExactlyAfterReopen() = runTest {
        withDatabase { path ->
            BundledSQLiteDriver().open(path).use { db ->
                db.prepare(
                    """
                    CREATE TABLE pending_portion_correction (
                        id INTEGER PRIMARY KEY,
                        origin TEXT NOT NULL,
                        account_id TEXT NOT NULL,
                        operation_key TEXT NOT NULL,
                        meal_id TEXT NOT NULL,
                        grams INTEGER NOT NULL,
                        expected_revision INTEGER NOT NULL,
                        UNIQUE (origin, account_id, operation_key)
                    )
                    """.trimIndent(),
                ).use { it.step() }
                db.prepare("INSERT INTO pending_portion_correction VALUES (23, ?, ?, ?, ?, ?, ?)").use {
                    it.bindText(1, origin)
                    it.bindText(2, accountID)
                    it.bindText(3, correction.idempotencyKey)
                    it.bindText(4, correction.mealId)
                    it.bindLong(5, correction.grams.toLong())
                    it.bindLong(6, correction.expectedRevision)
                    it.step()
                }
            }

            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val voice = correction.copy(grams = 31, expectedRevision = 2, idempotencyKey = "voice-portion-2")
            val transcript = "\uFEFF  На самом деле тридцать один грамм.\nС черникой 🫐.\t "
            val corrected = mealAfterCorrection.copy(grams = voice.grams, revision = 3)
            val requests = mutableListOf<Pair<String, String>>()
            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    correctionPath -> {
                        requests += assertNotNull(request.headers["Idempotency-Key"]) to (request.body as TextContent).text
                        if (requests.size == 2) throw IOException("voice correction response lost")
                        respond(historyJson.encodeToString(mealAfterCorrection))
                    }
                    "/v1/sync/snapshot" ->
                        respond(historyJson.encodeToString(Snapshot("26", listOf(mealAfterCorrection))))
                    else -> throw AssertionError("Unexpected legacy or voice correction request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(23L, cache.nextPortionCorrection(scope)?.rowId)
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueuePortionCorrection(correction))
                assertEquals(
                    PortionCorrectionEnqueueResult.OPERATION_KEY_REUSED,
                    client.enqueueVoicePortionCorrection(correction, transcript),
                )
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueueVoicePortionCorrection(voice, transcript))
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueueVoicePortionCorrection(voice, transcript))
                assertEquals(PortionCorrectionEnqueueResult.OPERATION_KEY_REUSED, client.enqueuePortionCorrection(voice))
                assertEquals(
                    PortionCorrectionEnqueueResult.OPERATION_KEY_REUSED,
                    client.enqueueVoicePortionCorrection(voice, transcript.drop(1)),
                )
                assertEquals(listOf(correction, voice), client.cached().pendingPortionCorrections)
                val ordinary = assertIs<PendingPortionCorrectionResult.Attempted>(client.sendNextPendingPortionCorrection())
                assertEquals(correction, ordinary.command)
                assertIs<PortionCorrectionResult.Accepted>(ordinary.result)
                assertTrue(ordinary.removedFromQueue)
                assertEquals(
                    correction.idempotencyKey to """{"grams":28,"revision":1}""",
                    requests.single(),
                )
                assertEquals(
                    PendingPortionCorrectionResult.Attempted(voice, PortionCorrectionResult.Unconfirmed, false),
                    client.sendNextPendingPortionCorrection(),
                )
            }
            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    correctionPath -> {
                        requests += assertNotNull(request.headers["Idempotency-Key"]) to (request.body as TextContent).text
                        respond(historyJson.encodeToString(corrected))
                    }
                    "/v1/sync/changes" -> {
                        assertEquals("26", request.url.parameters["after"])
                        val page = ChangePage("27", listOf(Change("27", "upsert", corrected.id, corrected)), false)
                        respond(historyJson.encodeToString(page))
                    }
                    else -> throw AssertionError("Unexpected voice correction replay request")
                }
            }) { http ->
                val reopened = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(listOf(voice), reopened.cached().pendingPortionCorrections)
                assertEquals(transcript, cache.nextPortionCorrection(scope)?.transcript)
                val ready = HistoryState(true, listOf(corrected), HistoryStatus.READY)
                assertEquals(
                    PendingPortionCorrectionResult.Attempted(
                        voice, PortionCorrectionResult.Accepted(corrected, ready), true,
                    ),
                    reopened.sendNextPendingPortionCorrection(),
                )
                assertEquals(3, requests.size)
                assertEquals(voice.idempotencyKey, requests[1].first)
                assertEquals(requests[1], requests[2])
                val body = historyJson.decodeFromString<JsonObject>(requests.last().second)
                assertEquals(JsonPrimitive(transcript), body["voice_transcript"])
                assertEquals(PendingPortionCorrectionResult.NoPending, reopened.sendNextPendingPortionCorrection())
            }
        }
    }

    @Test
    fun keepsTheVoiceTranscriptWhenRebasingAndReplayingAfterALostResponse() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val transcript = "\uFEFF Уточнил вес.\nНа самом деле 28 граммов. "
            val requests = mutableListOf<Pair<String, String>>()
            val corrected = mealAfterCorrection.copy(revision = 3)
            val replacement = withVoiceConflictAndLostReply(path, vault, transcript, requests)
            assertEquals(transcript, cache.nextPortionCorrection(scope)?.transcript)

            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    correctionPath -> {
                        requests += assertNotNull(request.headers["Idempotency-Key"]) to (request.body as TextContent).text
                        respond(historyJson.encodeToString(corrected))
                    }
                    "/v1/sync/snapshot" ->
                        respond(historyJson.encodeToString(Snapshot("27", listOf(corrected))))
                    else -> throw AssertionError("Unexpected rebased voice correction request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val expected = HistoryState(true, listOf(corrected), HistoryStatus.READY)
                assertEquals(
                    PendingPortionCorrectionResult.Attempted(
                        replacement, PortionCorrectionResult.Accepted(corrected, expected), true,
                    ),
                    client.sendNextPendingPortionCorrection(),
                )
                assertTrue(client.cached().pendingPortionCorrections.isEmpty())
            }
            assertEquals(3, requests.size)
            assertEquals(correction.idempotencyKey, requests[0].first)
            assertEquals(replacement.idempotencyKey, requests[1].first)
            assertEquals(requests[1], requests[2])
            val originalBody = historyJson.decodeFromString<JsonObject>(requests[0].second)
            val rebasedBody = historyJson.decodeFromString<JsonObject>(requests[1].second)
            assertEquals(JsonPrimitive(1), originalBody["revision"])
            assertEquals(JsonPrimitive(2), rebasedBody["revision"])
            assertEquals(JsonPrimitive(transcript), originalBody["voice_transcript"])
            assertEquals(JsonPrimitive(transcript), rebasedBody["voice_transcript"])
        }
    }

    @Test
    fun preventsBothStaleConflictDecisionsFromChangingAVoiceReplacement() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            var patches = 0
            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    correctionPath -> {
                        patches++
                        respond(conflictBody(serverPortion), HttpStatusCode.Conflict)
                    }
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("26", listOf(serverPortion))))
                    else -> throw AssertionError("Unexpected stale voice correction request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueueVoicePortionCorrection(correction, "Старый текст"))
                val attempt = assertIs<PendingPortionCorrectionResult.Attempted>(client.sendNextPendingPortionCorrection())
                val stale = assertNotNull(attempt.conflict)
                assertTrue(cache.removePortionCorrection(scope, stale.queued))
                assertTrue(cache.enqueuePortionCorrection(scope, correction, "Новый текст"))
                assertEquals(stale.queued.rowId, cache.nextPortionCorrection(scope)?.rowId)
                for (choice in PendingPortionConflictChoice.entries) {
                    assertEquals(
                        PendingPortionConflictResolution.StaleConflict,
                        client.resolvePendingPortionConflict(stale, choice),
                    )
                    assertEquals("Новый текст", cache.nextPortionCorrection(scope)?.transcript)
                }
                assertEquals(1, patches)
                val current = assertIs<PendingPortionCorrectionResult.Attempted>(client.sendNextPendingPortionCorrection())
                assertEquals(
                    PendingPortionConflictResolution.KeptServer(
                        HistoryState(true, listOf(serverPortion), HistoryStatus.READY),
                    ),
                    client.resolvePendingPortionConflict(assertNotNull(current.conflict), PendingPortionConflictChoice.KEEP_SERVER),
                )
                assertEquals(2, patches)
                assertEquals(PendingPortionCorrectionResult.NoPending, client.sendNextPendingPortionCorrection())
            }
        }
    }

    private suspend fun withVoiceConflictAndLostReply(
        path: String,
        vault: TestVault,
        transcript: String,
        requests: MutableList<Pair<String, String>>,
    ): PortionCorrectionCommand {
        var replacement: PortionCorrectionCommand? = null
        withHttp(MockEngine { request ->
            assertEquals(correctionPath, request.url.encodedPath)
            requests += assertNotNull(request.headers["Idempotency-Key"]) to (request.body as TextContent).text
            if (requests.size != 1) throw IOException("rebased voice correction response lost")
            respond(conflictBody(serverPortion), HttpStatusCode.Conflict)
        }) { http ->
            val client = historyClient(http, path, vault, allowLocalHttp = true)
            assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueueVoicePortionCorrection(correction, transcript))
            val attempted = assertIs<PendingPortionCorrectionResult.Attempted>(client.sendNextPendingPortionCorrection())
            val conflict = assertNotNull(attempted.conflict)
            val resolution = client.resolvePendingPortionConflict(conflict, PendingPortionConflictChoice.KEEP_DRAFT)
            val rebased = assertIs<PendingPortionConflictResolution.Retried>(resolution).attempt
            assertNotEquals(correction.idempotencyKey, rebased.command.idempotencyKey)
            assertEquals(correction.copy(expectedRevision = 2, idempotencyKey = rebased.command.idempotencyKey), rebased.command)
            assertEquals(PortionCorrectionResult.Unconfirmed, rebased.result)
            assertFalse(rebased.removedFromQueue)
            replacement = rebased.command
        }
        return assertNotNull(replacement)
    }

    @Test
    fun replaysTheOldestDraftAfterReopenAndRemovesItOnlyWhenAcknowledged() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            val anotherScope = CacheScope(origin, "other-account")
            assertTrue(cache.enqueuePortionCorrection(anotherScope, correction.copy(grams = 12)))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val second = correction.copy(idempotencyKey = "a-second", grams = 16)
            val requests = mutableListOf<Pair<String, String>>()
            val newer = mealAfterCorrection.copy(grams = 20, proteinMg = 2520, revision = 3)

            withHttp(MockEngine { request ->
                assertEquals(correctionPath, request.url.encodedPath)
                assertEquals(HttpMethod.Patch, request.method)
                val key = assertNotNull(request.headers["Idempotency-Key"])
                requests += key to (request.body as TextContent).text
                throw IOException("correction response lost")
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueuePortionCorrection(correction))
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueuePortionCorrection(second))
                assertEquals(
                    PendingPortionCorrectionResult.Attempted(correction, PortionCorrectionResult.Unconfirmed, false),
                    client.sendNextPendingPortionCorrection(),
                )
            }

            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    correctionPath -> {
                        assertEquals(HttpMethod.Patch, request.method)
                        assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                        val key = assertNotNull(request.headers["Idempotency-Key"])
                        requests += key to (request.body as TextContent).text
                        respond(historyJson.encodeToString(mealAfterCorrection))
                    }
                    "/v1/sync/changes" -> {
                        assertEquals("25", request.url.parameters["after"])
                        val page = ChangePage(
                            "27",
                            listOf(
                                Change("26", "upsert", correction.mealId, mealAfterCorrection),
                                Change("27", "upsert", correction.mealId, newer),
                            ),
                            false,
                        )
                        respond(historyJson.encodeToString(page))
                    }
                    else -> error("Unexpected request")
                }
            }) { http ->
                val reopened = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(
                    HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.CACHED, listOf(correction, second)),
                    reopened.cached(),
                )
                val synchronized = HistoryState(true, listOf(newer), HistoryStatus.READY, listOf(second))
                assertEquals(
                    PendingPortionCorrectionResult.Attempted(
                        correction, PortionCorrectionResult.Accepted(mealAfterCorrection, synchronized), true,
                    ),
                    reopened.sendNextPendingPortionCorrection(),
                )
                assertEquals(synchronized.copy(status = HistoryStatus.CACHED), reopened.cached())
            }
            assertEquals(List(2) { correction.idempotencyKey to """{"grams":28,"revision":1}""" }, requests)
            assertEquals("27", cache.cursor(scope))
            assertEquals(listOf(correction.copy(grams = 12)), cache.history(anotherScope).pendingPortionCorrections)
        }
    }

    @Test
    fun sendsNothingWithoutAnActiveDraftAndRetainsAnUnacceptedDraft() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            assertTrue(cache.enqueuePortionCorrection(CacheScope("https://example.org", accountID), correction))
            var patchCount = 0
            withHttp(MockEngine { request ->
                assertEquals(correctionPath, request.url.encodedPath)
                assertEquals(HttpMethod.Patch, request.method)
                when (++patchCount) {
                    1 -> respond(
                        """{"code":"revision_conflict","current":${historyJson.encodeToString(mealAfterCorrection)}}""",
                        HttpStatusCode.Conflict,
                    )
                    2 -> respond("", HttpStatusCode.Unauthorized)
                    else -> error("Unexpected request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(PendingPortionCorrectionResult.AuthRequired, client.sendNextPendingPortionCorrection())
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                assertEquals(PendingPortionCorrectionResult.NoPending, client.sendNextPendingPortionCorrection())
                assertEquals(0, patchCount)

                assertTrue(cache.enqueuePortionCorrection(scope, correction))
                val attempted = assertIs<PendingPortionCorrectionResult.Attempted>(client.sendNextPendingPortionCorrection())
                assertEquals(correction, attempted.command)
                assertEquals(PortionCorrectionResult.RevisionConflict(mealAfterCorrection), attempted.result)
                assertFalse(attempted.removedFromQueue)
                val conflict = assertNotNull(attempted.conflict)
                assertEquals(correction, conflict.command)
                assertEquals(mealAfterCorrection, conflict.current)
                assertEquals(
                    PendingPortionCorrectionResult.Attempted(
                        correction, PortionCorrectionResult.Rejected(PortionCorrectionRejection.AUTH_REQUIRED), false,
                    ),
                    client.sendNextPendingPortionCorrection(),
                )
                assertEquals(2, patchCount)
                assertEquals(listOf(correction), client.cached().pendingPortionCorrections)
            }
        }
    }

    @Test
    fun takesTheServerPortionAndDiscardsOnlyTheConflictedDraftInTheActiveScope() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val otherAccount = CacheScope(origin, "other-account")
            val otherServer = CacheScope("https://example.org", accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            val later = correction.copy(idempotencyKey = "later-draft", grams = 16)
            assertTrue(cache.enqueuePortionCorrection(scope, correction))
            assertTrue(cache.enqueuePortionCorrection(scope, later))
            assertTrue(cache.enqueuePortionCorrection(otherAccount, correction))
            assertTrue(cache.enqueuePortionCorrection(otherServer, correction))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val requests = mutableListOf<HttpMethod>()

            withHttp(MockEngine { request ->
                requests += request.method
                when (request.url.encodedPath) {
                    correctionPath -> respond(conflictBody(serverPortion), HttpStatusCode.Conflict)
                    "/v1/sync/changes" -> {
                        assertEquals("25", request.url.parameters["after"])
                        val page = ChangePage("26", listOf(Change("26", "upsert", correction.mealId, serverPortion)), false)
                        respond(historyJson.encodeToString(page))
                    }
                    else -> error("Unexpected request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val attempt = assertIs<PendingPortionCorrectionResult.Attempted>(client.sendNextPendingPortionCorrection())
                val conflict = assertNotNull(attempt.conflict)
                assertEquals(serverPortion, conflict.current)
                assertEquals(correction, conflict.command)
                assertEquals(
                    HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.CACHED, listOf(correction, later)),
                    client.cached(),
                )

                vault.remove()
                assertEquals(
                    PendingPortionConflictResolution.AuthRequired,
                    client.resolvePendingPortionConflict(conflict, PendingPortionConflictChoice.KEEP_SERVER),
                )
                for (otherScope in listOf(otherAccount, otherServer)) {
                    vault.write(historyJson.encodeToString(StoredSession(otherScope.origin, otherScope.accountID, token)))
                    assertEquals(
                        PendingPortionConflictResolution.StaleConflict,
                        client.resolvePendingPortionConflict(conflict, PendingPortionConflictChoice.KEEP_DRAFT),
                    )
                    assertEquals(listOf(correction), client.cached().pendingPortionCorrections)
                }
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                val kept = client.resolvePendingPortionConflict(conflict, PendingPortionConflictChoice.KEEP_SERVER)
                assertEquals(
                    HistoryState(true, listOf(serverPortion), HistoryStatus.READY, listOf(later)),
                    assertIs<PendingPortionConflictResolution.KeptServer>(kept).history,
                )
                assertEquals(
                    PendingPortionConflictResolution.StaleConflict,
                    client.resolvePendingPortionConflict(conflict, PendingPortionConflictChoice.KEEP_SERVER),
                )
                assertEquals(listOf(HttpMethod.Patch, HttpMethod.Get), requests)
            }
        }
    }

    @Test
    fun discardsTheDraftWhenKeepingServerEvenIfTheJournalIsOffline() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            HistoryCache(path).replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    correctionPath -> respond(conflictBody(serverPortion), HttpStatusCode.Conflict)
                    "/v1/sync/changes" -> throw IOException("journal is offline")
                    else -> error("Unexpected request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueuePortionCorrection(correction))
                val attempt = assertIs<PendingPortionCorrectionResult.Attempted>(client.sendNextPendingPortionCorrection())
                val conflict = assertNotNull(attempt.conflict)
                val kept = client.resolvePendingPortionConflict(conflict, PendingPortionConflictChoice.KEEP_SERVER)
                assertEquals(
                    HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.OFFLINE),
                    assertIs<PendingPortionConflictResolution.KeptServer>(kept).history,
                )
                assertEquals(serverPortion, conflict.current)
                assertEquals(PendingPortionCorrectionResult.NoPending, client.sendNextPendingPortionCorrection())
            }
        }
    }

    @Test
    fun storesARebasedDraftInPlaceBeforeSendingAndReplaysItAfterReopen() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            val later = correction.copy(idempotencyKey = "later-draft", grams = 16)
            assertTrue(cache.enqueuePortionCorrection(scope, correction))
            assertTrue(cache.enqueuePortionCorrection(scope, later))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val patched = mutableListOf<Pair<String, String>>()
            val accepted = mealAfterCorrection.copy(revision = 3)

            withHttp(MockEngine { request ->
                assertEquals(correctionPath, request.url.encodedPath)
                patched += assertNotNull(request.headers["Idempotency-Key"]) to (request.body as TextContent).text
                if (patched.size == 1) {
                    respond(conflictBody(serverPortion), HttpStatusCode.Conflict)
                } else {
                    val (key, _) = patched.last()
                    val replacement = correction.copy(expectedRevision = 2, idempotencyKey = key)
                    assertEquals(listOf(replacement, later), cache.history(scope).pendingPortionCorrections)
                    throw IOException("rebased correction response lost")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val first = assertIs<PendingPortionCorrectionResult.Attempted>(client.sendNextPendingPortionCorrection())
                val conflict = assertNotNull(first.conflict)
                val rebased = client.resolvePendingPortionConflict(conflict, PendingPortionConflictChoice.KEEP_DRAFT)
                val attempt = assertIs<PendingPortionConflictResolution.Retried>(rebased).attempt
                val replacement = attempt.command
                assertNotEquals(correction.idempotencyKey, replacement.idempotencyKey)
                assertEquals(correction.copy(expectedRevision = 2, idempotencyKey = replacement.idempotencyKey), replacement)
                assertEquals(
                    PendingPortionCorrectionResult.Attempted(replacement, PortionCorrectionResult.Unconfirmed, false),
                    attempt,
                )
            }

            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    correctionPath -> {
                        patched += assertNotNull(request.headers["Idempotency-Key"]) to (request.body as TextContent).text
                        respond(historyJson.encodeToString(accepted))
                    }
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("27", listOf(accepted))))
                    else -> error("Unexpected request")
                }
            }) { http ->
                val reopened = historyClient(http, path, vault, allowLocalHttp = true)
                val replacement = reopened.cached().pendingPortionCorrections.first()
                val expected = HistoryState(true, listOf(accepted), HistoryStatus.READY, listOf(later))
                assertEquals(
                    PendingPortionCorrectionResult.Attempted(
                        replacement, PortionCorrectionResult.Accepted(accepted, expected), true,
                    ),
                    reopened.sendNextPendingPortionCorrection(),
                )
                assertEquals(
                    listOf(
                        correction.idempotencyKey to """{"grams":28,"revision":1}""",
                        replacement.idempotencyKey to """{"grams":28,"revision":2}""",
                        replacement.idempotencyKey to """{"grams":28,"revision":2}""",
                    ),
                    patched,
                )
            }
        }
    }

    @Test
    fun returnsANewConflictWhenTheServerChangesAgainAndRejectsThePreviousDecision() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val latest = serverPortion.copy(grams = 48, proteinMg = 6048, revision = 3)
            val responses = ArrayDeque(listOf(serverPortion, latest))
            withHttp(MockEngine { request ->
                assertEquals(correctionPath, request.url.encodedPath)
                respond(conflictBody(responses.removeFirst()), HttpStatusCode.Conflict)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueuePortionCorrection(correction))
                val first = assertIs<PendingPortionCorrectionResult.Attempted>(client.sendNextPendingPortionCorrection())
                val old = assertNotNull(first.conflict)
                val secondClient = historyClient(http, path, vault, allowLocalHttp = true)
                val retried = secondClient.resolvePendingPortionConflict(old, PendingPortionConflictChoice.KEEP_DRAFT)
                val attempt = assertIs<PendingPortionConflictResolution.Retried>(retried).attempt
                val conflict = assertNotNull(attempt.conflict)
                assertEquals(latest, conflict.current)
                assertEquals(2L, conflict.command.expectedRevision)
                assertEquals(correction.grams, conflict.command.grams)
                assertEquals(PortionCorrectionResult.RevisionConflict(latest), attempt.result)
                assertFalse(attempt.removedFromQueue)

                for (choice in PendingPortionConflictChoice.entries) {
                    assertEquals(
                        PendingPortionConflictResolution.StaleConflict,
                        client.resolvePendingPortionConflict(old, choice),
                    )
                }
                assertEquals(listOf(conflict.command), client.cached().pendingPortionCorrections)
                assertTrue(responses.isEmpty())
            }
        }
    }

    @Test
    fun keepsTheQueuedDraftWhenASuccessResponseDoesNotMatchTheCommand() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val wrongReceipts = listOf(
                mealAfterCorrection.copy(grams = 16),
                mealAfterCorrection.copy(revision = 1),
            )
            var next = 0
            withHttp(MockEngine { request ->
                assertEquals(correctionPath, request.url.encodedPath)
                assertEquals(HttpMethod.Patch, request.method)
                respond(historyJson.encodeToString(wrongReceipts[next++]))
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueuePortionCorrection(correction))
                repeat(wrongReceipts.size) {
                    assertEquals(
                        PendingPortionCorrectionResult.Attempted(correction, PortionCorrectionResult.Unconfirmed, false),
                        client.sendNextPendingPortionCorrection(),
                    )
                    assertEquals(listOf(correction), client.cached().pendingPortionCorrections)
                }
            }
            assertEquals(wrongReceipts.size, next)
        }
    }

    @Test
    fun retainsTheDraftWhenCancelledBeforeReceivingAReceipt() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val sending = CompletableDeferred<Unit>()
            withHttp(MockEngine { request ->
                assertEquals(correctionPath, request.url.encodedPath)
                sending.complete(Unit)
                awaitCancellation()
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(PortionCorrectionEnqueueResult.SAVED, client.enqueuePortionCorrection(correction))
                val job = launch { client.sendNextPendingPortionCorrection() }
                sending.await()
                job.cancelAndJoin()
                assertEquals(listOf(correction), client.cached().pendingPortionCorrections)
            }
        }
    }

    @Test
    fun reportsAReceiptEvenWhenRemovingTheDraftAndRefreshingHistoryFail() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            assertTrue(cache.enqueuePortionCorrection(scope, correction))
            BundledSQLiteDriver().open(path).use { db ->
                db.prepare(
                    """
                    CREATE TRIGGER block_draft_delete BEFORE DELETE ON pending_portion_correction
                    BEGIN SELECT RAISE(ABORT, 'test: cannot remove draft'); END
                    """.trimIndent(),
                ).use { it.step() }
            }
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    correctionPath -> respond(historyJson.encodeToString(mealAfterCorrection))
                    "/v1/sync/changes" -> throw IOException("history unavailable")
                    else -> error("Unexpected request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val stale = HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.OFFLINE, listOf(correction))
                assertEquals(
                    PendingPortionCorrectionResult.Attempted(
                        correction, PortionCorrectionResult.Accepted(mealAfterCorrection, stale), false,
                    ),
                    client.sendNextPendingPortionCorrection(),
                )
                assertEquals(listOf(correction), client.cached().pendingPortionCorrections)
                assertEquals("25", cache.cursor(scope))
            }
        }
    }

    @Test
    fun successfulReceiptDoesNotDeleteAReplacedDraft() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            assertTrue(cache.enqueuePortionCorrection(scope, correction))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val replacement = correction.copy(grams = 32, expectedRevision = 2)
            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    correctionPath -> {
                        cache.removePortionCorrection(scope, checkNotNull(cache.nextPortionCorrection(scope)))
                        assertTrue(cache.enqueuePortionCorrection(scope, replacement))
                        respond(historyJson.encodeToString(mealAfterCorrection))
                    }
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("26", listOf(mealAfterCorrection))))
                    else -> error("Unexpected request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val synchronized = HistoryState(true, listOf(mealAfterCorrection), HistoryStatus.READY, listOf(replacement))
                assertEquals(
                    PendingPortionCorrectionResult.Attempted(
                        correction, PortionCorrectionResult.Accepted(mealAfterCorrection, synchronized), true,
                    ),
                    client.sendNextPendingPortionCorrection(),
                )
                assertEquals(listOf(replacement), client.cached().pendingPortionCorrections)
            }
        }
    }

    @Test
    fun repeatsTheSameCorrectionAndKeepsNewerSynchronizedHistory() = runTest {
        withDatabase { path ->
            val requests = mutableListOf<Pair<String, String>>()
            val newer = mealAfterCorrection.copy(grams = 20, proteinMg = 2520, revision = 3)
            var newerAvailable = false
            val engine = MockEngine { request ->
                when (request.url.encodedPath) {
                    "/v1/auth/sessions" -> respond(sessionJSON, HttpStatusCode.Created)
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("25", listOf(mealBeforeCorrection))))
                    correctionPath -> {
                        assertEquals(HttpMethod.Patch, request.method)
                        assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                        val key = assertNotNull(request.headers["Idempotency-Key"])
                        requests += key to (request.body as TextContent).text
                        respond(historyJson.encodeToString(mealAfterCorrection))
                    }
                    "/v1/sync/changes" -> {
                        val page = when (request.url.parameters["after"]) {
                            "25" -> ChangePage("26", listOf(Change("26", "upsert", correction.mealId, mealAfterCorrection)), false)
                            "26" -> if (newerAvailable) {
                                ChangePage("27", listOf(Change("27", "upsert", correction.mealId, newer)), false)
                            } else {
                                ChangePage("26", emptyList(), false)
                            }
                            "27" -> ChangePage("27", emptyList(), false)
                            else -> error("Unexpected cursor")
                        }
                        respond(historyJson.encodeToString(page))
                    }
                    else -> error("Unexpected request")
                }
            }
            withHttp(engine) { http ->
                val client = historyClient(http, path, TestVault(), allowLocalHttp = true)
                client.signIn(origin, "fixture")
                val accepted = PortionCorrectionResult.Accepted(
                    mealAfterCorrection, HistoryState(true, listOf(mealAfterCorrection), HistoryStatus.READY),
                )
                assertEquals(accepted, client.correctPortion(correction))
                assertEquals(accepted, client.correctPortion(correction))
                assertEquals(listOf(mealAfterCorrection), client.cached().meals)

                newerAvailable = true
                assertEquals(listOf(newer), client.refresh().meals)
                assertEquals(
                    PortionCorrectionResult.Accepted(mealAfterCorrection, HistoryState(true, listOf(newer), HistoryStatus.READY)),
                    client.correctPortion(correction),
                )
                assertEquals(listOf(newer), client.cached().meals)
                assertEquals(List(3) { "correct-portion-1" to """{"grams":28,"revision":1}""" }, requests)
            }
        }
    }

    @Test
    fun validatesNewVoiceDraftsAndSendsTheLeapDayDraftAtTheExactByteLimit() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val name = "🥝".repeat(160)
            val transcript = "\uFEFF" + "🫐".repeat(1999)
            val leapDay = voiceMealCreation.copy(name = "\u0085$name\u3000\t", date = "2000-02-29", transcript = transcript)
            val byteLimit = 32 * 1024
            val padding = byteLimit - encodeVoiceMealRequest(leapDay).encodeToByteArray().size
            val boundary = leapDay.copy(name = "\u3000".repeat(padding / 3) + " ".repeat(padding % 3) + leapDay.name)
            val oversized = boundary.copy(name = " " + boundary.name)
            assertEquals(byteLimit, encodeVoiceMealRequest(boundary).encodeToByteArray().size)
            assertEquals(byteLimit + 1, encodeVoiceMealRequest(oversized).encodeToByteArray().size)
            assertTrue(oversized.name.length < byteLimit)

            withHttp(MockEngine { throw AssertionError("Validating a draft must not send HTTP") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val invalidDates = listOf(
                    "0000-02-29", "1900-02-29", "2025-02-29", "2000-2-29",
                    "2026-04-31", "2026-00-01", "2026-01-00", "٢٠٠٠-02-29", "2000-02-29 ",
                ).map { leapDay.copy(date = it) }
                val invalidNames = listOf("", " \t\u0085\u00A0\u3000", "Йогурт\u0000", "🥝".repeat(161), "\uD800")
                    .map { leapDay.copy(name = it) }
                val invalidTranscripts = listOf("", " \u0085\u3000\n", "Фраза\u0000", transcript + "🫐", "\uDC00")
                    .map { leapDay.copy(transcript = it) }
                for (invalid in invalidDates + invalidNames + invalidTranscripts + oversized) {
                    assertEquals(VoiceMealDraftSaveResult.INVALID_REQUEST, client.saveVoiceMealDraft(invalid))
                }
                assertEquals(VoiceMealDraftsResult.Loaded(emptyList()), client.voiceMealDrafts())
                assertEquals(VoiceMealDraftSaveResult.SAVED, client.saveVoiceMealDraft(boundary))
            }

            val receipt = voiceMealReceipt.copy(name = name, date = boundary.date)
            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    "/v1/meals" -> {
                        assertEquals(boundary.idempotencyKey, request.headers["Idempotency-Key"])
                        val requestText = (request.body as TextContent).text
                        assertEquals(byteLimit, requestText.encodeToByteArray().size)
                        val body = historyJson.decodeFromString<JsonObject>(requestText)
                        assertEquals(JsonPrimitive(boundary.name), body["name"])
                        assertEquals(JsonPrimitive(boundary.date), body["date"])
                        assertEquals(JsonPrimitive(boundary.grams), body["grams"])
                        assertEquals(JsonPrimitive(boundary.transcript), body["voice_transcript"])
                        respond(historyJson.encodeToString(receipt), HttpStatusCode.Created)
                    }
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("26", listOf(receipt))))
                    else -> throw AssertionError("Unexpected voice draft request")
                }
            }) { http ->
                val reopened = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(VoiceMealDraftsResult.Loaded(listOf(boundary)), reopened.voiceMealDrafts())
                val ready = HistoryState(true, listOf(receipt), HistoryStatus.READY)
                assertEquals(
                    PendingVoiceMealResult.Attempted(boundary, MealCreationResult.Accepted(receipt, ready), true),
                    reopened.sendNextPendingVoiceMeal(),
                )
                assertEquals(PendingVoiceMealResult.NoPending, reopened.sendNextPendingVoiceMeal())
            }
        }
    }

    @Test
    fun keepsPreviouslySavedInvalidVoiceDraftReadableSendableAndDiscardable() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val legacy = voiceMealCreation.copy(transcript = voiceMealCreation.transcript + "\u0000хвост")
            assertTrue(HistoryCache(path).saveVoiceMealDraft(scope, legacy))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            var posts = 0
            withHttp(MockEngine { request ->
                assertEquals("/v1/meals", request.url.encodedPath)
                assertEquals(HttpMethod.Post, request.method)
                val body = historyJson.decodeFromString<JsonObject>((request.body as TextContent).text)
                assertEquals(JsonPrimitive(legacy.transcript), body["voice_transcript"])
                posts++
                respond("""{"code":"invalid_request","field":"voice_transcript"}""", HttpStatusCode.BadRequest)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(VoiceMealDraftsResult.Loaded(listOf(legacy)), client.voiceMealDrafts())
                assertEquals(VoiceMealDraftSaveResult.INVALID_REQUEST, client.saveVoiceMealDraft(legacy))
                assertEquals(0, posts)
                val rejection = MealCreationResult.Rejected(MealCreationRejection.INVALID_REQUEST)
                assertEquals(PendingVoiceMealResult.Attempted(legacy, rejection, false), client.sendNextPendingVoiceMeal())
                assertEquals(1, posts)
                assertEquals(VoiceMealDraftsResult.Loaded(listOf(legacy)), client.voiceMealDrafts())
                assertEquals(VoiceMealDraftDiscardResult.DISCARDED, client.discardVoiceMealDraft(legacy))
                assertEquals(VoiceMealDraftsResult.Loaded(emptyList()), client.voiceMealDrafts())
            }
        }
    }

    @Test
    fun restoresVoiceDraftsInFifoOrderWithoutChangingExistingHistoryOrCorrections() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            assertTrue(cache.enqueuePortionCorrection(scope, correction))
            BundledSQLiteDriver().open(path).use { db ->
                db.prepare("DROP TABLE voice_meal_draft").use { it.step() }
            }

            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val first = voiceMealCreation.copy(transcript = "\uFEFF" + voiceMealCreation.transcript)
            val second = voiceMealCreation.copy(
                name = "\uFEFF" + voiceMealCreation.name,
                date = "2026-11-22",
                transcript = voiceMealCreation.transcript + "\nУточнение.\t ",
                idempotencyKey = "voice-meal-2",
            )
            withHttp(MockEngine { throw AssertionError("Voice drafts must not send HTTP") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(VoiceMealDraftsResult.Loaded(emptyList()), client.voiceMealDrafts())
                assertEquals(VoiceMealDraftSaveResult.SAVED, client.saveVoiceMealDraft(first))
                assertEquals(VoiceMealDraftSaveResult.SAVED, client.saveVoiceMealDraft(second))
                assertEquals(VoiceMealDraftSaveResult.SAVED, client.saveVoiceMealDraft(first))
                assertEquals(VoiceMealDraftSaveResult.OPERATION_KEY_REUSED, client.saveVoiceMealDraft(voiceMealCreation))
                assertEquals(VoiceMealDraftDiscardResult.NOT_FOUND, client.discardVoiceMealDraft(voiceMealCreation))
            }
            withHttp(MockEngine { throw AssertionError("Reading drafts must not send HTTP") }) { http ->
                val reopened = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(VoiceMealDraftsResult.Loaded(listOf(first, second)), reopened.voiceMealDrafts())
                assertEquals(
                    HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.CACHED, listOf(correction)),
                    reopened.cached(),
                )
                assertEquals("25", cache.cursor(scope))
            }
        }
    }

    @Test
    fun retainsTheVoiceDraftOnConflictingSaveOrStaleDiscard() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            withHttp(MockEngine { throw AssertionError("Voice drafts must not send HTTP") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val original = voiceMealCreation
                for (invalid in listOf(original.copy(idempotencyKey = "bad key"), original.copy(grams = 0))) {
                    assertEquals(VoiceMealDraftSaveResult.INVALID_REQUEST, client.saveVoiceMealDraft(invalid))
                }
                assertEquals(VoiceMealDraftSaveResult.SAVED, client.saveVoiceMealDraft(original))
                val replacement = original.copy(transcript = original.transcript + " ")
                for (changed in listOf(
                    original.copy(name = "Йогурт"), original.copy(date = "2026-11-22"),
                    original.copy(grams = 150), replacement,
                )) {
                    assertEquals(VoiceMealDraftSaveResult.OPERATION_KEY_REUSED, client.saveVoiceMealDraft(changed))
                    assertEquals(VoiceMealDraftDiscardResult.NOT_FOUND, client.discardVoiceMealDraft(changed))
                }
                assertEquals(VoiceMealDraftsResult.Loaded(listOf(original)), client.voiceMealDrafts())
                assertEquals(VoiceMealDraftDiscardResult.DISCARDED, client.discardVoiceMealDraft(original))
                assertEquals(VoiceMealDraftSaveResult.SAVED, client.saveVoiceMealDraft(replacement))
                assertEquals(VoiceMealDraftDiscardResult.NOT_FOUND, client.discardVoiceMealDraft(original))
                assertEquals(VoiceMealDraftsResult.Loaded(listOf(replacement)), client.voiceMealDrafts())
                assertEquals(VoiceMealDraftDiscardResult.DISCARDED, client.discardVoiceMealDraft(replacement))
                assertEquals(VoiceMealDraftsResult.Loaded(emptyList()), client.voiceMealDrafts())
            }
        }
    }

    @Test
    fun restoresVoiceDraftsOnlyForTheSameAccountAndOriginAfterSignOut() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val owner = StoredSession(origin, accountID, token)
            vault.write(historyJson.encodeToString(owner))
            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    "/v1/auth/session" -> respond("", HttpStatusCode.NoContent)
                    "/v1/auth/sessions" -> respond(sessionJSON, HttpStatusCode.Created)
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("0", emptyList())))
                    else -> throw AssertionError("Unexpected request in the sign-out and sign-in flow")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(VoiceMealDraftSaveResult.SAVED, client.saveVoiceMealDraft(voiceMealCreation))
                assertEquals(HistoryStatus.SIGNED_OUT, client.signOut().status)
                assertEquals(VoiceMealDraftsResult.AuthRequired, client.voiceMealDrafts())
                assertEquals(VoiceMealDraftSaveResult.AUTH_REQUIRED, client.saveVoiceMealDraft(voiceMealCreation))
                assertEquals(VoiceMealDraftDiscardResult.AUTH_REQUIRED, client.discardVoiceMealDraft(voiceMealCreation))

                for (other in listOf(owner.copy(accountID = "another-account"), owner.copy(origin = "https://example.org"))) {
                    vault.write(historyJson.encodeToString(other))
                    assertEquals(VoiceMealDraftsResult.Loaded(emptyList()), client.voiceMealDrafts())
                    val sameKey = voiceMealCreation.copy(grams = 60)
                    assertEquals(VoiceMealDraftSaveResult.SAVED, client.saveVoiceMealDraft(sameKey))
                    assertEquals(VoiceMealDraftDiscardResult.NOT_FOUND, client.discardVoiceMealDraft(voiceMealCreation))
                    assertEquals(VoiceMealDraftsResult.Loaded(listOf(sameKey)), client.voiceMealDrafts())
                }

                assertEquals(HistoryStatus.READY, client.signIn(origin, "fixture").status)
                assertEquals(VoiceMealDraftsResult.Loaded(listOf(voiceMealCreation)), client.voiceMealDrafts())
            }
        }
    }

    @Test
    fun reportsUnavailableSqliteSeparatelyFromOtherVoiceDraftResults() = runTest {
        withDatabase { path ->
            Files.createDirectory(java.nio.file.Path.of(path))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            withHttp(MockEngine { throw AssertionError("Voice drafts must not send HTTP") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(VoiceMealDraftsResult.StorageError, client.voiceMealDrafts())
                assertEquals(VoiceMealDraftSaveResult.STORAGE_ERROR, client.saveVoiceMealDraft(voiceMealCreation))
                assertEquals(VoiceMealDraftDiscardResult.STORAGE_ERROR, client.discardVoiceMealDraft(voiceMealCreation))
            }
        }
    }

    @Test
    fun retriesTheOldestScopedVoiceDraftAfterReopenAndRemovesItBeforeOfflineSync() = runTest {
        withDatabase { path ->
            val cache = HistoryCache(path)
            val scope = CacheScope(origin, accountID)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            val otherScopes = listOf(CacheScope(origin, "another-account"), CacheScope("https://example.org", accountID))
            val other = voiceMealCreation.copy(grams = 200)
            for (otherScope in otherScopes) assertTrue(cache.saveVoiceMealDraft(otherScope, other))

            val vault = TestVault()
            val later = voiceMealCreation.copy(date = "2026-11-22", idempotencyKey = "voice-meal-2")
            val requests = mutableListOf<Pair<String, String>>()
            withHttp(MockEngine { request ->
                assertEquals("/v1/meals", request.url.encodedPath)
                assertEquals(HttpMethod.Post, request.method)
                assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                requests += assertNotNull(request.headers["Idempotency-Key"]) to (request.body as TextContent).text
                throw IOException("voice meal response lost")
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(PendingVoiceMealResult.AuthRequired, client.sendNextPendingVoiceMeal())
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                assertEquals(PendingVoiceMealResult.NoPending, client.sendNextPendingVoiceMeal())
                assertTrue(requests.isEmpty())
                assertEquals(VoiceMealDraftSaveResult.SAVED, client.saveVoiceMealDraft(voiceMealCreation))
                assertEquals(VoiceMealDraftSaveResult.SAVED, client.saveVoiceMealDraft(later))
                assertEquals(
                    PendingVoiceMealResult.Attempted(voiceMealCreation, MealCreationResult.Unconfirmed, false),
                    client.sendNextPendingVoiceMeal(),
                )
                assertEquals(1, requests.size)
                assertEquals(listOf(voiceMealCreation, later), cache.voiceMealDrafts(scope))
            }

            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    "/v1/meals" -> {
                        requests += assertNotNull(request.headers["Idempotency-Key"]) to (request.body as TextContent).text
                        respond(historyJson.encodeToString(voiceMealReceipt), HttpStatusCode.Created)
                    }
                    "/v1/sync/changes" -> {
                        assertEquals("25", request.url.parameters["after"])
                        assertEquals(listOf(later), cache.voiceMealDrafts(scope))
                        throw IOException("history unavailable")
                    }
                    else -> throw AssertionError("Unexpected voice draft request")
                }
            }) { http ->
                val reopened = historyClient(http, path, vault, allowLocalHttp = true)
                val stale = HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.OFFLINE)
                assertEquals(
                    PendingVoiceMealResult.Attempted(
                        voiceMealCreation, MealCreationResult.Accepted(voiceMealReceipt, stale), true,
                    ),
                    reopened.sendNextPendingVoiceMeal(),
                )
                assertEquals(voiceMealCreation.idempotencyKey, requests.first().first)
                assertEquals(listOf(requests.first(), requests.first()), requests)
                assertEquals(VoiceMealDraftsResult.Loaded(listOf(later)), reopened.voiceMealDrafts())
            }
            for (otherScope in otherScopes) assertEquals(listOf(other), cache.voiceMealDrafts(otherScope))
        }
    }

    @Test
    fun keepsVoiceDraftWhenTheServerRejectsItOrReturnsAnInvalidReceipt() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            assertTrue(cache.saveVoiceMealDraft(scope, voiceMealCreation))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val responses = ArrayDeque(listOf(
                HttpStatusCode.BadRequest to """{"code":"invalid_request","field":"voice_transcript"}""",
                HttpStatusCode.Conflict to """{"code":"operation_id_reused"}""",
                HttpStatusCode.Created to historyJson.encodeToString(voiceMealReceipt.copy(grams = 150)),
            ))
            withHttp(MockEngine { request ->
                assertEquals("/v1/meals", request.url.encodedPath)
                assertEquals(voiceMealCreation.idempotencyKey, request.headers["Idempotency-Key"])
                val (status, body) = responses.removeFirst()
                respond(body, status)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                for (outcome in listOf(
                    MealCreationResult.Rejected(MealCreationRejection.INVALID_REQUEST),
                    MealCreationResult.Rejected(MealCreationRejection.OPERATION_KEY_REUSED),
                    MealCreationResult.Unconfirmed,
                )) {
                    assertEquals(
                        PendingVoiceMealResult.Attempted(voiceMealCreation, outcome, false), client.sendNextPendingVoiceMeal(),
                    )
                    assertEquals(listOf(voiceMealCreation), cache.voiceMealDrafts(scope))
                }
                assertTrue(responses.isEmpty())
            }
        }
    }

    @Test
    fun keepsVoiceDraftWhenCancelledBeforeReceivingAReceipt() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val started = CompletableDeferred<Unit>()
            withHttp(MockEngine { request ->
                assertEquals("/v1/meals", request.url.encodedPath)
                started.complete(Unit)
                awaitCancellation()
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(VoiceMealDraftSaveResult.SAVED, client.saveVoiceMealDraft(voiceMealCreation))
                val job = launch { client.sendNextPendingVoiceMeal() }
                started.await()
                job.cancelAndJoin()
                assertEquals(VoiceMealDraftsResult.Loaded(listOf(voiceMealCreation)), client.voiceMealDrafts())
            }
        }
    }

    @Test
    fun acceptsVoiceMealReceiptWithoutDeletingAReplacement() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val replacement = voiceMealCreation.copy(transcript = "Уточнил описание.")
            assertTrue(cache.saveVoiceMealDraft(scope, voiceMealCreation))
            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    "/v1/meals" -> {
                        assertTrue(cache.discardVoiceMealDraft(scope, voiceMealCreation))
                        assertTrue(cache.saveVoiceMealDraft(scope, replacement))
                        respond(historyJson.encodeToString(voiceMealReceipt), HttpStatusCode.Created)
                    }
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("26", listOf(voiceMealReceipt))))
                    else -> throw AssertionError("Unexpected voice draft request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val synced = HistoryState(true, listOf(voiceMealReceipt), HistoryStatus.READY)
                assertEquals(
                    PendingVoiceMealResult.Attempted(
                        voiceMealCreation, MealCreationResult.Accepted(voiceMealReceipt, synced), true,
                    ),
                    client.sendNextPendingVoiceMeal(),
                )
                assertEquals(VoiceMealDraftsResult.Loaded(listOf(replacement)), client.voiceMealDrafts())
            }
        }
    }

    @Test
    fun returnsAcceptedReceiptWhenVoiceDraftCleanupFailsAndAllowsReplay() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            assertTrue(cache.saveVoiceMealDraft(scope, voiceMealCreation))
            BundledSQLiteDriver().open(path).use { db ->
                db.prepare(
                    """
                    CREATE TRIGGER block_voice_draft_delete BEFORE DELETE ON voice_meal_draft
                    BEGIN SELECT RAISE(ABORT, 'test: cannot remove voice draft'); END
                    """.trimIndent(),
                ).use { it.step() }
            }
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    "/v1/meals" -> respond(historyJson.encodeToString(voiceMealReceipt), HttpStatusCode.Created)
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("26", listOf(voiceMealReceipt))))
                    "/v1/sync/changes" -> respond(historyJson.encodeToString(ChangePage("26", emptyList(), false)))
                    else -> throw AssertionError("Unexpected voice draft request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val synced = HistoryState(true, listOf(voiceMealReceipt), HistoryStatus.READY)
                val accepted = MealCreationResult.Accepted(voiceMealReceipt, synced)
                assertEquals(
                    PendingVoiceMealResult.Attempted(voiceMealCreation, accepted, false), client.sendNextPendingVoiceMeal(),
                )
                assertEquals(VoiceMealDraftsResult.Loaded(listOf(voiceMealCreation)), client.voiceMealDrafts())
                BundledSQLiteDriver().open(path).use { db ->
                    db.prepare("DROP TRIGGER block_voice_draft_delete").use { it.step() }
                }
                assertEquals(
                    PendingVoiceMealResult.Attempted(voiceMealCreation, accepted, true), client.sendNextPendingVoiceMeal(),
                )
                assertEquals(PendingVoiceMealResult.NoPending, client.sendNextPendingVoiceMeal())
            }
        }
    }

    @Test
    fun createsAVoiceMealFromConfirmedFieldsAndSynchronizesHistory() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", emptyList()))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val change = Change("26", "upsert", voiceMealReceipt.id, voiceMealReceipt)
            withHttp(MockEngine { request ->
                assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                when (request.url.encodedPath) {
                    "/v1/meals" -> {
                        assertEquals(HttpMethod.Post, request.method)
                        assertEquals(ContentType.Application.Json, request.body.contentType)
                        assertEquals(voiceMealCreation.idempotencyKey, request.headers["Idempotency-Key"])
                        val body = historyJson.decodeFromString<JsonObject>((request.body as TextContent).text)
                        assertEquals(
                            JsonObject(
                                mapOf(
                                    "name" to JsonPrimitive(voiceMealCreation.name),
                                    "date" to JsonPrimitive(voiceMealCreation.date),
                                    "grams" to JsonPrimitive(voiceMealCreation.grams),
                                    "voice_transcript" to JsonPrimitive(voiceMealCreation.transcript),
                                ),
                            ),
                            body,
                        )
                        respond(historyJson.encodeToString(voiceMealReceipt), HttpStatusCode.Created)
                    }
                    "/v1/sync/changes" -> {
                        assertEquals("25", request.url.parameters["after"])
                        respond(historyJson.encodeToString(ChangePage("26", listOf(change), false)))
                    }
                    else -> error("Unexpected request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val synchronized = HistoryState(true, listOf(voiceMealReceipt), HistoryStatus.READY)
                assertEquals(
                    MealCreationResult.Accepted(voiceMealReceipt, synchronized),
                    client.createMealFromVoice(voiceMealCreation),
                )
                assertEquals(synchronized.copy(status = HistoryStatus.CACHED), client.cached())
                assertEquals("26", cache.cursor(scope))
            }
        }
    }

    @Test
    fun retriesAnUnconfirmedVoiceMealWithTheSameBodyAndKey() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val requests = mutableListOf<Pair<String, String>>()
            var syncRequests = 0
            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    "/v1/meals" -> {
                        val key = assertNotNull(request.headers["Idempotency-Key"])
                        requests += key to (request.body as TextContent).text
                        if (requests.size == 1) throw IOException("voice meal response lost")
                        respond(historyJson.encodeToString(voiceMealReceipt), HttpStatusCode.Created)
                    }
                    "/v1/sync/snapshot" -> {
                        syncRequests++
                        throw IOException("history unavailable")
                    }
                    else -> error("Unexpected request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(MealCreationResult.Unconfirmed, client.createMealFromVoice(voiceMealCreation))
                assertEquals(1, requests.size)
                assertEquals(0, syncRequests)
                assertEquals(HistoryState(true, emptyList(), HistoryStatus.CACHED), client.cached())
                assertEquals(
                    MealCreationResult.Accepted(
                        voiceMealReceipt, HistoryState(true, emptyList(), HistoryStatus.OFFLINE),
                    ),
                    client.createMealFromVoice(voiceMealCreation),
                )
                assertEquals(voiceMealCreation.idempotencyKey, requests.first().first)
                assertEquals(listOf(requests.first(), requests.first()), requests)
                assertEquals(1, syncRequests)
            }
        }
    }

    @Test
    fun distinguishesVoiceMealRejectionsAndSkipsRequestsForMissingSessionOrInvalidKey() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val responses = ArrayDeque(
                listOf(
                    HttpStatusCode.BadRequest to """{"code":"invalid_request","field":"voice_transcript"}""",
                    HttpStatusCode.Unauthorized to """{"code":"authentication_required"}""",
                    HttpStatusCode.Conflict to """{"code":"operation_id_reused"}""",
                    HttpStatusCode.Conflict to """{"code":"insufficient_stock"}""",
                ),
            )
            withHttp(MockEngine { request ->
                assertEquals("/v1/meals", request.url.encodedPath)
                val (status, body) = responses.removeFirst()
                respond(body, status)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(
                    MealCreationResult.Rejected(MealCreationRejection.AUTH_REQUIRED),
                    client.createMealFromVoice(voiceMealCreation),
                )
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                assertEquals(
                    MealCreationResult.Rejected(MealCreationRejection.INVALID_REQUEST),
                    client.createMealFromVoice(voiceMealCreation.copy(idempotencyKey = "bad key")),
                )
                assertEquals(4, responses.size)
                for (rejection in listOf(
                    MealCreationRejection.INVALID_REQUEST,
                    MealCreationRejection.AUTH_REQUIRED,
                    MealCreationRejection.OPERATION_KEY_REUSED,
                )) {
                    assertEquals(MealCreationResult.Rejected(rejection), client.createMealFromVoice(voiceMealCreation))
                }
                assertEquals(MealCreationResult.Unconfirmed, client.createMealFromVoice(voiceMealCreation))
                assertTrue(responses.isEmpty())
            }
        }
    }

    @Test
    fun keepsVoiceMealUnconfirmedWhenTheReceiptDoesNotMatchTheCommand() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val receipts = ArrayDeque(
                listOf(
                    voiceMealReceipt.copy(id = "not-a-uuid"),
                    voiceMealReceipt.copy(date = "2026-11-24"),
                    voiceMealReceipt.copy(grams = 150),
                    voiceMealReceipt.copy(revision = 2),
                ),
            )
            withHttp(MockEngine { request ->
                assertEquals("/v1/meals", request.url.encodedPath)
                respond(historyJson.encodeToString(receipts.removeFirst()), HttpStatusCode.Created)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                repeat(4) {
                    assertEquals(MealCreationResult.Unconfirmed, client.createMealFromVoice(voiceMealCreation))
                }
                assertTrue(receipts.isEmpty())
            }
        }
    }

    @Test
    fun sendsTheOriginalTranscriptOfAConfirmedVoiceCorrectionAndUpdatesHistory() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val transcript = "  На самом деле одну порцию.\nС черникой 🫐.\t "
            val page = ChangePage("26", listOf(Change("26", "upsert", correction.mealId, mealAfterCorrection)), false)
            var submitted = false

            withHttp(MockEngine { request ->
                assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                when (request.url.encodedPath) {
                    correctionPath -> {
                        assertFalse(submitted)
                        submitted = true
                        assertEquals(HttpMethod.Patch, request.method)
                        assertEquals(correction.idempotencyKey, request.headers["Idempotency-Key"])
                        val body = historyJson.decodeFromString<JsonObject>((request.body as TextContent).text)
                        assertEquals(
                            JsonObject(
                                mapOf(
                                    "grams" to JsonPrimitive(correction.grams),
                                    "revision" to JsonPrimitive(correction.expectedRevision),
                                    "voice_transcript" to JsonPrimitive(transcript),
                                ),
                            ),
                            body,
                        )
                        respond(historyJson.encodeToString(mealAfterCorrection))
                    }
                    "/v1/sync/changes" -> {
                        assertEquals("25", request.url.parameters["after"])
                        respond(historyJson.encodeToString(page))
                    }
                    else -> error("Unexpected request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val synced = HistoryState(true, listOf(mealAfterCorrection), HistoryStatus.READY)
                assertEquals(
                    PortionCorrectionResult.Accepted(mealAfterCorrection, synced),
                    client.correctPortionFromVoice(correction, transcript),
                )
                assertEquals(synced.copy(status = HistoryStatus.CACHED), client.cached())
                assertEquals("26", cache.cursor(scope))
                assertTrue(submitted)
            }
        }
    }

    @Test
    fun retriesAnUnconfirmedVoiceCorrectionWithTheSameBodyAndKey() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val transcript = "  Я имел в виду двадцать восемь граммов.\n "
            val requests = mutableListOf<Pair<String, String>>()
            withHttp(MockEngine { request ->
                when (request.url.encodedPath) {
                    correctionPath -> {
                        val body = (request.body as TextContent).text
                        val key = assertNotNull(request.headers["Idempotency-Key"])
                        requests += key to body
                        if (requests.size == 1) throw IOException("voice correction response lost")
                        respond(historyJson.encodeToString(mealAfterCorrection))
                    }
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("26", listOf(mealAfterCorrection))))
                    else -> error("Unexpected request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(PortionCorrectionResult.Unconfirmed, client.correctPortionFromVoice(correction, transcript))
                assertEquals(1, requests.size)
                assertEquals(HistoryState(true, emptyList(), HistoryStatus.CACHED), client.cached())
                assertEquals(
                    PortionCorrectionResult.Accepted(
                        mealAfterCorrection, HistoryState(true, listOf(mealAfterCorrection), HistoryStatus.READY),
                    ),
                    client.correctPortionFromVoice(correction, transcript),
                )
                val expected = correction.idempotencyKey to
                    """{"grams":28,"revision":1,"voice_transcript":"  Я имел в виду двадцать восемь граммов.\n "}"""
                assertEquals(listOf(expected, expected), requests)
            }
        }
    }

    @Test
    fun separatesAnUnconfirmedWriteFromAnAcceptedWriteWithAnOutdatedCache() = runTest {
        withDatabase { path ->
            val requests = mutableListOf<String>()
            var changeRequests = 0
            val engine = MockEngine { request ->
                when (request.url.encodedPath) {
                    "/v1/auth/sessions" -> respond(sessionJSON, HttpStatusCode.Created)
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("25", listOf(mealBeforeCorrection))))
                    correctionPath -> {
                        requests += assertNotNull(request.headers["Idempotency-Key"])
                        if (requests.size == 1) throw IOException("correction response lost")
                        respond(historyJson.encodeToString(mealAfterCorrection))
                    }
                    "/v1/sync/changes" -> {
                        changeRequests++
                        throw IOException("history unavailable")
                    }
                    else -> error("Unexpected request")
                }
            }
            withHttp(engine) { http ->
                val client = historyClient(http, path, TestVault(), allowLocalHttp = true)
                client.signIn(origin, "fixture")
                assertEquals(PortionCorrectionResult.Unconfirmed, client.correctPortion(correction))
                assertEquals(0, changeRequests)
                assertEquals(
                    PortionCorrectionResult.Accepted(
                        mealAfterCorrection, HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.OFFLINE),
                    ),
                    client.correctPortion(correction),
                )
                assertEquals(1, changeRequests)
                assertEquals(listOf("correct-portion-1", "correct-portion-1"), requests)
                assertEquals(listOf(mealBeforeCorrection), client.cached().meals)
                assertEquals("25", HistoryCache(path).cursor(CacheScope(origin, accountID)))
            }
        }
    }

    @Test
    fun distinguishesARevisionConflictFromAReusedOperationKey() = runTest {
        withDatabase { path ->
            val engine = MockEngine { request ->
                when (request.url.encodedPath) {
                    "/v1/auth/sessions" -> respond(sessionJSON, HttpStatusCode.Created)
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("25", listOf(mealBeforeCorrection))))
                    correctionPath -> when (request.headers["Idempotency-Key"]) {
                        "correct-portion-1" -> respond(
                            """{"code":"revision_conflict","current":${historyJson.encodeToString(mealAfterCorrection)}}""",
                            HttpStatusCode.Conflict,
                        )
                        "reused-key" -> respond("""{"code":"operation_id_reused"}""", HttpStatusCode.Conflict)
                        else -> error("Unexpected key")
                    }
                    else -> error("Unexpected request")
                }
            }
            withHttp(engine) { http ->
                val client = historyClient(http, path, TestVault(), allowLocalHttp = true)
                client.signIn(origin, "fixture")
                assertEquals(PortionCorrectionResult.RevisionConflict(mealAfterCorrection), client.correctPortion(correction))
                assertEquals(
                    PortionCorrectionResult.Rejected(PortionCorrectionRejection.OPERATION_KEY_REUSED),
                    client.correctPortion(correction.copy(idempotencyKey = "reused-key")),
                )
                assertEquals(listOf(mealBeforeCorrection), client.cached().meals)
            }
        }
    }

    @Test
    fun loadsOfflineAfterReopenAndContinuesAtLastCommittedPage() = runTest {
        withDatabase { path ->
            val requestedCursors = mutableListOf<String>()
            var dropSecondPage = true
            val engine = MockEngine { request ->
                val route = request.url.encodedPath
                if (route != "/v1/auth/sessions") {
                    assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                }
                when (route) {
                    "/v1/auth/sessions" -> respond(sessionJSON, HttpStatusCode.Created)
                    "/v1/sync/snapshot" -> respond(historyJson.encodeToString(Snapshot("25", listOf(original))))
                    "/v1/sync/changes" -> {
                        val cursor = request.url.parameters["after"]!!
                        requestedCursors += cursor
                        when (cursor) {
                            "25" -> respond(historyJson.encodeToString(
                                ChangePage("26", listOf(Change("26", "upsert", updated.id, updated)), true),
                            ))
                            "26" -> {
                                if (dropSecondPage) throw IOException("connection interrupted")
                                respond(historyJson.encodeToString(
                                    ChangePage("27", listOf(Change("27", "delete", updated.id)), false),
                                ))
                            }
                            "27" -> respond(historyJson.encodeToString(ChangePage("27", emptyList(), false)))
                            else -> error("Unexpected cursor")
                        }
                    }
                    else -> error("Unexpected request")
                }
            }
            withHttp(engine) { http ->
                val vault = TestVault()
                val first = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(HistoryState(true, listOf(original), HistoryStatus.READY), first.signIn(origin, "fixture"))
                assertEquals(HistoryState(true, listOf(updated), HistoryStatus.OFFLINE), first.refresh())
                assertEquals(listOf("25", "26"), requestedCursors)

                val reopened = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(HistoryState(true, listOf(updated), HistoryStatus.CACHED), reopened.cached())
                assertEquals(listOf("25", "26"), requestedCursors)
                dropSecondPage = false
                assertEquals(HistoryState(true, emptyList(), HistoryStatus.READY), reopened.refresh())
                assertEquals(HistoryState(true, emptyList(), HistoryStatus.READY), reopened.refresh())
                assertEquals(listOf("25", "26", "26", "27"), requestedCursors)
            }
        }
    }

    @Test
    fun refreshReplacesDivergentHistoryAtSameCursorWithoutLosingPendingEdits() = runTest {
        withDatabase { path ->
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("3", listOf(mealBeforeCorrection)))
            assertTrue(cache.enqueuePortionCorrection(scope, correction))
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val restored = mealBeforeCorrection.copy(id = "restored", name = "Чай")
            val requests = mutableListOf<String>()
            withHttp(MockEngine { request ->
                assertEquals(HttpMethod.Get, request.method)
                requests += request.url.encodedPath
                when (request.url.encodedPath) {
                    "/v1/sync/changes" -> {
                        assertEquals("3", request.url.parameters["after"])
                        respond("""{"code":"snapshot_required"}""", HttpStatusCode.Gone)
                    }
                    "/v1/sync/snapshot" -> {
                        if (requests.size == 2) throw IOException("snapshot unavailable")
                        respond(historyJson.encodeToString(Snapshot("3", listOf(restored))))
                    }
                    else -> error("Unexpected request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertFalse(client.refresh().status == HistoryStatus.READY)
                assertEquals(listOf(mealBeforeCorrection), client.cached().meals)
                assertEquals(listOf(correction), client.cached().pendingPortionCorrections)
                repeat(2) {
                    val reopened = historyClient(http, path, vault, allowLocalHttp = true)
                    val state = reopened.refresh()
                    assertEquals(HistoryStatus.READY, state.status)
                    assertEquals(listOf(restored), state.meals)
                    assertEquals(listOf(correction), state.pendingPortionCorrections)
                    assertEquals("3", cache.cursor(scope))
                }
            }
            assertEquals(List(3) { listOf("/v1/sync/changes", "/v1/sync/snapshot") }.flatten(), requests)
        }
    }

    @Test
    fun refreshReplacesExpiredSnapshotAndLocalLogoutWorksOffline() = runTest {
        withDatabase { path ->
            var snapshotCount = 0
            var logoutCount = 0
            val newer = original.copy(id = "other", name = "Чай")
            val engine = MockEngine { request ->
                when (request.url.encodedPath) {
                    "/v1/auth/sessions" -> respond(sessionJSON, HttpStatusCode.Created)
                    "/v1/auth/session" -> {
                        assertEquals(HttpMethod.Delete, request.method)
                        logoutCount++
                        throw IOException("offline")
                    }
                    "/v1/sync/snapshot" -> {
                        snapshotCount++
                        val snapshot = if (snapshotCount == 1) Snapshot("25", listOf(original))
                        else Snapshot("9000", listOf(newer))
                        respond(historyJson.encodeToString(snapshot))
                    }
                    "/v1/sync/changes" -> {
                        assertEquals("25", request.url.parameters["after"])
                        respond("", HttpStatusCode.Gone)
                    }
                    else -> error("Unexpected request")
                }
            }
            withHttp(engine) { http ->
                val vault = TestVault()
                val first = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(listOf(original), first.signIn(origin, "fixture").meals)
                assertEquals(HistoryState(true, listOf(newer), HistoryStatus.READY), first.refresh())
                assertEquals("9000", HistoryCache(path).cursor(CacheScope(origin, accountID)))

                assertEquals(HistoryStatus.SIGNED_OUT, first.signOut().status)
                assertEquals(1, logoutCount)
                assertEquals(null, vault.read())
                assertEquals(null, HistoryCache(path).cursor(CacheScope(origin, accountID)))
                assertEquals(emptyList(), HistoryCache(path).history(CacheScope(origin, accountID)).meals)
                val reopened = historyClient(http, path, vault, allowLocalHttp = true).cached()
                assertFalse(reopened.signedIn)
                assertEquals(emptyList(), reopened.meals)
            }
        }
    }

    @Test
    fun rollsBackTheEntirePageAndCursorWhenAWriteFails() {
        withDatabase { path ->
            val cache = HistoryCache(path)
            val scope = CacheScope(origin, accountID)
            cache.replace(scope, null, Snapshot("25", listOf(original)))
            BundledSQLiteDriver().open(path).use { db ->
                db.prepare(
                    """
                    CREATE TRIGGER reject_fixture
                    BEFORE INSERT ON synced_meal WHEN NEW.meal_id = 'rejected'
                    BEGIN SELECT RAISE(ABORT, 'regression fixture'); END
                    """.trimIndent(),
                ).use { it.step() }
            }
            val rejected = original.copy(id = "rejected")
            assertFails {
                cache.apply(scope, "25", ChangePage("27", listOf(
                    Change("26", "upsert", updated.id, updated),
                    Change("27", "upsert", rejected.id, rejected),
                ), false))
            }
            assertEquals("25", cache.cursor(scope))
            assertEquals(listOf(original), cache.history(scope).meals)
        }
    }

    @Test
    fun opensOnlyHistoryForTheActiveAccountAndApiOrigin() = runTest {
        withDatabase { path ->
            val cache = HistoryCache(path)
            val scope = CacheScope(origin, accountID)
            val anotherAccount = CacheScope(origin, "another-account")
            val anotherOrigin = CacheScope("https://example.org", accountID)
            cache.replace(scope, null, Snapshot("25", listOf(original)))
            cache.replace(anotherAccount, null, Snapshot("29", listOf(updated)))
            cache.replace(anotherOrigin, null, Snapshot("31", listOf(updated.copy(name = "Другая запись"))))
            withHttp(MockEngine { error("Cached data should never use the network") }) { http ->
                val vault = TestVault()
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(listOf(original), client.cached().meals)
                vault.write(historyJson.encodeToString(StoredSession(origin, anotherAccount.accountID, token)))
                assertEquals(listOf(updated), client.cached().meals)
                vault.write(historyJson.encodeToString(StoredSession(anotherOrigin.origin, accountID, token)))
                assertEquals("Другая запись", client.cached().meals.single().name)
                assertTrue(client.cached().signedIn)
            }
        }
    }

    @Test
    fun developmentHttpIsBoundToTheListedHosts() {
        assertEquals(origin, originFor("$origin/", allowLocalHttp = true))
        assertEquals("https://example.org", originFor("https://EXAMPLE.ORG:443/", allowLocalHttp = false))
        assertFails { originFor(origin, allowLocalHttp = false) }
        for (invalid in listOf(
            "file:///tmp/data", "http://localhost.example.org", "https://user@example.org",
            "https://example.org/private", "https://example.org?", "https://example.org/#",
        )) {
            assertFails { originFor(invalid, allowLocalHttp = true) }
        }
    }
}

class DiaryDaysClientTest {
    private val newest = "2024-03-01"
    private val cursor = "2024-02-29"
    private val oldest = "2024-02-25"
    private val title = "  Встреча 📚\r\nЗаметки\t "
    private val wireTitle = """  Встреча 📚\r\nЗаметки\t """

    @Test
    fun loadsTwoPagesAndOpensTheSelectedDay() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val requested = mutableListOf<String>()
            val entryId = "a1000000-1234-4abc-8def-1234567890ab"
            withHttp(MockEngine { request ->
                assertEquals(HttpMethod.Get, request.method)
                assertEquals("127.0.0.1", request.url.host)
                assertEquals(8080, request.url.port)
                assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                assertIs<OutgoingContent.NoContent>(request.body)
                val route = request.url.encodedPath
                requested += route
                val before = request.url.parameters.getAll("before")?.single()
                assertEquals(
                    if (before == null) setOf("limit") else setOf("limit", "before"),
                    request.url.parameters.names(),
                )
                val limit = request.url.parameters.getAll("limit")?.single()
                when (route) {
                    "/v1/diary/days" -> when (before) {
                        null -> {
                            assertEquals("2", limit)
                            respond("""{"days":[{"date":"$newest","title":"$wireTitle"},{"date":"$cursor"}],"next_before":"$cursor"}""")
                        }
                        cursor -> {
                            assertEquals("2", limit)
                            respond("""{"days":[{"date":"2024-02-27","title":null},{"date":"$oldest"}],"next_before":null}""")
                        }
                        oldest -> {
                            assertEquals("20", limit)
                            respond("""{"days":[],"next_before":null}""")
                        }
                        else -> throw AssertionError("Unexpected diary list cursor")
                    }
                    "/v1/diary/days/$newest" -> {
                        assertNull(before)
                        assertEquals("20", limit)
                        respond("""
                            {"date":"$newest","entries":[{"id":"$entryId","transcript":"День","events":["Встреча"]}],
                             "next_after":null,"title":"$wireTitle"}
                        """.trimIndent())
                    }
                    else -> throw AssertionError("Unexpected diary route")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val first = assertIs<DiaryDaysResult.Loaded>(client.diaryDays(limit = 2)).page
                assertEquals(DiaryDaysPage(listOf(DiaryDayListItem(newest, title), DiaryDayListItem(cursor)), cursor), first)
                assertEquals(listOf("/v1/diary/days"), requested)
                val second = assertIs<DiaryDaysResult.Loaded>(client.diaryDays(first.nextBefore, limit = 2)).page
                assertEquals(DiaryDaysPage(listOf(DiaryDayListItem("2024-02-27"), DiaryDayListItem(oldest)), null), second)
                assertEquals(DiaryDaysResult.Loaded(DiaryDaysPage(emptyList(), null)), client.diaryDays(before = second.days.last().date))
                val entry = DiaryDayEntry(entryId, "День", listOf("Встреча"))
                assertEquals(
                    DiaryDayResult.Loaded(DiaryDayPage(newest, listOf(entry), null, title)),
                    client.diaryDay(first.days.first().date),
                )
                assertEquals(4, requested.size)
                assertEquals(stored, vault.read())
                assertFalse(Files.exists(Path.of(path)))
            }
        }
    }

    @Test
    fun rejectsInvalidDiaryListParametersWithoutSending() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            withHttp(MockEngine { throw AssertionError("Invalid parameters must not send requests") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(DiaryDaysResult.AuthRequired, client.diaryDays())
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                for (before in listOf("", "0000-01-01", "2023-02-29", "2024-2-29", "$cursor&limit=1")) {
                    assertEquals(DiaryDaysResult.InvalidRequest, client.diaryDays(before))
                }
                for (limit in listOf(0, 101)) {
                    assertEquals(DiaryDaysResult.InvalidRequest, client.diaryDays(limit = limit))
                }
            }
        }
    }

    @Test
    fun rejectsInvalidDiaryListPagesAndSeparatesRequestFailures() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val badPages = listOf(
                "{",
                """{"days":[]}""",
                """{"next_before":null}""",
                """{"days":[{"date":"2024-02-30"}],"next_before":null}""",
                """{"days":[{"date":"$cursor"},{"date":"$newest"}],"next_before":null}""",
                """{"days":[{"date":"$cursor"},{"date":"$cursor"}],"next_before":null}""",
                """{"days":[{"date":"$newest"},{"date":"$cursor"},{"date":"$oldest"}],"next_before":null}""",
                """{"days":[{"date":"$newest"}],"next_before":"$newest"}""",
                """{"days":[{"date":"$newest"},{"date":"$cursor"}],"next_before":"$newest"}""",
                """{"days":[{"date":"$newest"},{"date":"$cursor"}],"next_before":"2024-2-29"}""",
            )
            for (body in badPages) {
                withHttp(MockEngine { respond(body) }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    assertEquals(DiaryDaysResult.Error, client.diaryDays(limit = 2), body)
                }
            }
            withHttp(MockEngine { respond("""{"days":[{"date":"$cursor"}],"next_before":null}""") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(DiaryDaysResult.Error, client.diaryDays(before = cursor))
            }
            val errors = listOf(
                HttpStatusCode.BadRequest to DiaryDaysResult.InvalidRequest,
                HttpStatusCode.Unauthorized to DiaryDaysResult.AuthRequired,
                HttpStatusCode.ServiceUnavailable to DiaryDaysResult.Offline,
                HttpStatusCode.NotFound to DiaryDaysResult.Error,
                null to DiaryDaysResult.Offline,
            )
            for ((status, expected) in errors) {
                withHttp(MockEngine {
                    if (status == null) throw IOException("Diary list connection interrupted")
                    respond("", status)
                }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    assertEquals(expected, client.diaryDays())
                }
            }
        }
    }

    @Test
    fun propagatesCancellationWhileLoadingDiaryDays() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val started = CompletableDeferred<Unit>()
            val propagated = CompletableDeferred<Unit>()
            withHttp(MockEngine {
                started.complete(Unit)
                awaitCancellation()
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val job = launch {
                    try {
                        client.diaryDays()
                    } catch (cancelled: CancellationException) {
                        propagated.complete(Unit)
                        throw cancelled
                    }
                }
                started.await()
                job.cancelAndJoin()
                assertTrue(propagated.isCompleted)
            }
        }
    }
}

class DiaryDayClientTest {
    private val day = "2024-02-29"
    private val nextDay = "2024-03-01"
    private val first = DiaryDayEntry(
        "a1000000-1234-4abc-8def-1234567890ab",
        "  Утро ☕\nЗапись\t ",
        listOf("  позже  ", "раньше\n", "  позже  "),
    )
    private val last = DiaryDayEntry("b1000000-1234-4abc-8def-1234567890ab", "", emptyList())

    @Test
    fun readsDiaryPagesAndEmptyDayWithTheActiveSession() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(original)))
            val requests = mutableListOf<String?>()
            val title = "  Музей 📚\r\nПрогулка\t "
            val wireTitle = """  Музей 📚\r\nПрогулка\t """
            val firstPage = DiaryDayPage(day, listOf(first), first.id, title)
            val lastPage = DiaryDayPage(day, listOf(last), null, title)
            val endOfDay = DiaryDayPage(day, emptyList(), null, title)
            val emptyDay = DiaryDayPage(nextDay, emptyList(), null)
            val legacyDay = "2024-03-02"
            val legacyEntry = DiaryDayEntry("c1000000-1234-4abc-8def-1234567890ab", "Без заголовка", emptyList())
            withHttp(MockEngine { request ->
                assertEquals(HttpMethod.Get, request.method)
                assertEquals("127.0.0.1", request.url.host)
                assertEquals(8080, request.url.port)
                assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                assertIs<OutgoingContent.NoContent>(request.body)
                val after = request.url.parameters.getAll("after")?.single()
                assertEquals(
                    if (after == null) setOf("limit") else setOf("limit", "after"),
                    request.url.parameters.names(),
                )
                requests += after
                val body = when (request.url.encodedPath) {
                    "/v1/diary/days/$day" -> {
                        assertEquals("1", request.url.parameters.getAll("limit")?.single())
                        when (after) {
                            null -> """
                                {"date":"$day","entries":[
                                  {"id":"${first.id}","transcript":"  Утро ☕\nЗапись\t ","events":["  позже  ","раньше\n","  позже  "]}
                                ],"next_after":"${first.id}","title":"$wireTitle"}
                            """.trimIndent()
                            first.id -> """
                                {"date":"$day","entries":[{"id":"${last.id}","transcript":"","events":[]}],
                                 "next_after":null,"title":"$wireTitle"}
                            """.trimIndent()
                            last.id -> """{"date":"$day","entries":[],"next_after":null,"title":"$wireTitle"}"""
                            else -> throw AssertionError("Unexpected diary continuation")
                        }
                    }
                    "/v1/diary/days/$nextDay" -> {
                        assertNull(after)
                        assertEquals("20", request.url.parameters.getAll("limit")?.single())
                        """{"date":"$nextDay","entries":[],"next_after":null}"""
                    }
                    "/v1/diary/days/$legacyDay" -> {
                        assertNull(after)
                        """
                            {"date":"$legacyDay","entries":[{"id":"${legacyEntry.id}","transcript":"Без заголовка","events":[]}],
                             "next_after":null}
                        """.trimIndent()
                    }
                    else -> throw AssertionError("Unexpected diary route")
                }
                respond(body)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val firstResult = assertIs<DiaryDayResult.Loaded>(client.diaryDay(day, limit = 1)).page
                assertEquals(firstPage, firstResult)
                assertEquals(listOf<String?>(null), requests)
                val after = assertNotNull(firstResult.nextAfter).uppercase()
                assertEquals(DiaryDayResult.Loaded(lastPage), client.diaryDay(day, after, 1))
                assertEquals(DiaryDayResult.Loaded(endOfDay), client.diaryDay(day, after = last.id, limit = 1))
                assertEquals(DiaryDayResult.Loaded(emptyDay), client.diaryDay(nextDay))
                assertEquals(DiaryDayResult.Loaded(DiaryDayPage(legacyDay, listOf(legacyEntry), null)), client.diaryDay(legacyDay))
                assertEquals(listOf(null, first.id, last.id, null, null), requests)
                assertEquals(HistoryState(true, listOf(original), HistoryStatus.CACHED), client.cached())
                assertEquals("25", cache.cursor(scope))
                assertEquals(stored, vault.read())
            }
        }
    }

    @Test
    fun rejectsInvalidDiaryParametersWithoutSending() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            withHttp(MockEngine { throw AssertionError("This diary request must not reach the server") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(DiaryDayResult.AuthRequired, client.diaryDay(day))
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                for (badDate in listOf("0000-01-01", "2023-02-29", "2024-2-29", "$day?limit=2")) {
                    assertEquals(DiaryDayResult.InvalidRequest, client.diaryDay(badDate))
                }
                assertEquals(DiaryDayResult.InvalidRequest, client.diaryDay(day, after = "${first.id}/"))
                for (limit in listOf(0, 101)) {
                    assertEquals(DiaryDayResult.InvalidRequest, client.diaryDay(day, limit = limit))
                }
            }
        }
    }

    @Test
    fun rejectsMalformedDiaryPages() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val responses = listOf(
                "{",
                """{"date":"$day","entries":[]}""",
                """{"date":"$day","entries":[{"id":"${first.id}","events":[]}],"next_after":null}""",
                historyJson.encodeToString(DiaryDayPage(nextDay, emptyList(), null)),
                historyJson.encodeToString(DiaryDayPage(day, listOf(first, first), null)),
                historyJson.encodeToString(DiaryDayPage(day, listOf(last, first), null)),
                historyJson.encodeToString(DiaryDayPage(day, listOf(first.copy(id = first.id.uppercase())), null)),
                historyJson.encodeToString(DiaryDayPage(day, listOf(first), first.id)),
                historyJson.encodeToString(DiaryDayPage(day, listOf(first, last), first.id)),
                historyJson.encodeToString(DiaryDayPage(day, listOf(last, first, last), null)),
            )
            for (body in responses) {
                withHttp(MockEngine { respond(body) }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    assertEquals(DiaryDayResult.Error, client.diaryDay(day, limit = 2), body)
                }
            }
            withHttp(MockEngine { respond(historyJson.encodeToString(DiaryDayPage(day, listOf(first), null))) }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(DiaryDayResult.Error, client.diaryDay(day, after = first.id))
            }
        }
    }

    @Test
    fun separatesDiaryTransportAndServerFailures() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val cases = listOf(
                HttpStatusCode.BadRequest to DiaryDayResult.InvalidRequest,
                HttpStatusCode.Unauthorized to DiaryDayResult.AuthRequired,
                HttpStatusCode.ServiceUnavailable to DiaryDayResult.Offline,
                HttpStatusCode.InternalServerError to DiaryDayResult.Error,
                null to DiaryDayResult.Offline,
            )
            for ((status, expected) in cases) {
                withHttp(MockEngine {
                    if (status == null) throw IOException("Diary connection interrupted")
                    respond("", status)
                }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    assertEquals(expected, client.diaryDay(day))
                    assertEquals(stored, vault.read())
                }
            }
        }
    }

    @Test
    fun propagatesCancellationWhileReadingDiary() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val started = CompletableDeferred<Unit>()
            val propagated = CompletableDeferred<Unit>()
            withHttp(MockEngine {
                started.complete(Unit)
                awaitCancellation()
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val job = launch {
                    try {
                        client.diaryDay(day)
                    } catch (cancelled: CancellationException) {
                        propagated.complete(Unit)
                        throw cancelled
                    }
                }
                started.await()
                job.cancelAndJoin()
                assertTrue(propagated.isCompleted)
            }
        }
    }
}

class DiaryDayTitleWriteClientTest {
    private val day = "2024-02-29"
    private val title = "\ufeff  Музей 📚\r\nПрогулка\t "
    private val receipt = """{"title":"\ufeff  Музей 📚\r\nПрогулка\t "}"""

    @Test
    fun sendsOneTitleWritePerInvocationAndAllowsExplicitSameScopeRetry() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val session = StoredSession(origin, accountID, token)
            vault.write(historyJson.encodeToString(session))
            val renewed = session.copy(token = "b".repeat(43))
            val bodies = mutableListOf<String>()
            withHttp(MockEngine { request ->
                assertEquals(HttpMethod.Put, request.method)
                assertEquals("/v1/diary/days/$day/title", request.url.encodedPath)
                assertEquals("127.0.0.1", request.url.host)
                assertEquals(8080, request.url.port)
                assertTrue(request.url.parameters.names().isEmpty())
                assertNull(request.headers["Idempotency-Key"])
                val expectedToken = if (bodies.isEmpty()) token else renewed.token
                assertEquals("Bearer $expectedToken", request.headers[HttpHeaders.Authorization])
                val body = assertIs<TextContent>(request.body)
                assertEquals(ContentType.Application.Json, body.contentType.withoutParameters())
                assertEquals(mapOf("title" to title), historyJson.decodeFromString<Map<String, String>>(body.text))
                bodies += body.text
                if (bodies.size == 1) throw IOException("Response lost")
                assertEquals(2, bodies.size)
                respond(receipt, HttpStatusCode.OK)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val ready = assertIs<DiaryDayTitlePreparationResult.Ready>(client.prepareDiaryDayTitle(day, title))
                assertFalse(ready.command.toString().contains("Музей"))
                assertTrue(bodies.isEmpty())
                assertEquals(DiaryDayTitleWriteResult.Unconfirmed, client.sendDiaryDayTitle(ready.command))
                assertEquals(1, bodies.size)

                val otherScopes = listOf(session.copy(accountID = "other-account"), session.copy(origin = "https://example.test"))
                for (other in otherScopes) {
                    vault.write(historyJson.encodeToString(other))
                    assertEquals(DiaryDayTitleWriteResult.StaleCommand, client.sendDiaryDayTitle(ready.command))
                }
                vault.remove()
                assertEquals(DiaryDayTitleWriteResult.AuthRequired, client.sendDiaryDayTitle(ready.command))
                assertEquals(1, bodies.size)

                val stored = historyJson.encodeToString(renewed)
                vault.write(stored)
                assertEquals(DiaryDayTitleWriteResult.Accepted(title), client.sendDiaryDayTitle(ready.command))
                assertEquals(2, bodies.size)
                assertEquals(bodies.first(), bodies.last())
                assertEquals(stored, vault.read())
                assertFalse(Files.exists(Path.of(path)))
            }
        }
    }

    @Test
    fun validatesTitleAndEncodedBodyBeforeAnyRequest() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            withHttp(MockEngine { throw AssertionError("Title preparation must not send requests") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(DiaryDayTitlePreparationResult.AuthRequired, client.prepareDiaryDayTitle(day, title))
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                val invalid = DiaryDayTitlePreparationResult.InvalidRequest
                assertEquals(invalid, client.prepareDiaryDayTitle("2023-02-29", title))
                assertEquals(invalid, client.prepareDiaryDayTitle("$day?date=other", title))
                for (text in listOf("", " \u0085\u00a0\t", "x\u0000", "\uD800", "\uDC00", "a".repeat(4097))) {
                    assertEquals(invalid, client.prepareDiaryDayTitle(day, text))
                }
                assertIs<DiaryDayTitlePreparationResult.Ready>(client.prepareDiaryDayTitle(day, "\u001c"))
                for (text in listOf("я".repeat(2042), "\"".repeat(2042))) {
                    val boundary = assertIs<DiaryDayTitlePreparationResult.Ready>(client.prepareDiaryDayTitle(day, text))
                    assertEquals(4096, boundary.command.body.encodeToByteArray().size)
                    assertEquals(invalid, client.prepareDiaryDayTitle(day, text + "a"))
                }
            }
        }
    }

    @Test
    fun distinguishesTitleWriteResultsAndRequiresAnExactReceipt() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val unconfirmed = DiaryDayTitleWriteResult.Unconfirmed
            val cases = listOf(
                Triple(HttpStatusCode.OK, receipt, DiaryDayTitleWriteResult.Accepted(title)),
                Triple(HttpStatusCode.OK, """{"title":"Музей"}""", unconfirmed),
                Triple(HttpStatusCode.OK, """{"title":1}""", unconfirmed),
                Triple(HttpStatusCode.OK, """{"title":null}""", unconfirmed),
                Triple(HttpStatusCode.OK, "{}", unconfirmed),
                Triple(HttpStatusCode.OK, "{", unconfirmed),
                Triple(HttpStatusCode.Created, receipt, unconfirmed),
                Triple(HttpStatusCode.BadRequest, "", DiaryDayTitleWriteResult.InvalidRequest),
                Triple(HttpStatusCode.Unauthorized, "", DiaryDayTitleWriteResult.AuthRequired),
                Triple(HttpStatusCode.NotFound, """{"code":"diary_day_not_found"}""", DiaryDayTitleWriteResult.Unavailable),
                Triple(HttpStatusCode.NotFound, """{"code":"not_found"}""", unconfirmed),
                Triple(HttpStatusCode.NotFound, "404 page not found", unconfirmed),
                Triple(HttpStatusCode.ServiceUnavailable, "", unconfirmed),
            )
            for ((status, body, expected) in cases) {
                withHttp(MockEngine { respond(body, status) }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    val ready = assertIs<DiaryDayTitlePreparationResult.Ready>(client.prepareDiaryDayTitle(day, title))
                    assertEquals(expected, client.sendDiaryDayTitle(ready.command))
                    assertEquals(stored, vault.read())
                }
            }
        }
    }

    @Test
    fun propagatesCancellationWhileWritingTitle() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val started = CompletableDeferred<Unit>()
            val propagated = CompletableDeferred<Unit>()
            withHttp(MockEngine {
                started.complete(Unit)
                awaitCancellation()
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val ready = assertIs<DiaryDayTitlePreparationResult.Ready>(client.prepareDiaryDayTitle(day, title))
                val job = launch {
                    try {
                        client.sendDiaryDayTitle(ready.command)
                    } catch (cancelled: CancellationException) {
                        propagated.complete(Unit)
                        throw cancelled
                    }
                }
                started.await()
                job.cancelAndJoin()
                assertTrue(propagated.isCompleted)
            }
        }
    }
}

class DiaryEntryWriteClientTest {
    private val day = "2024-02-29"
    private val id = "ab000000-1234-4abc-8def-1234567890ab"
    private val transcript = "\ufeff  Расшифровка 🌤️.\r\nЕщё строка\t "
    private val events = listOf(" Повтор ", "Первая\r\nстрока", " Повтор ", "")
    private val expected = DiaryDayEntry(id, transcript, events)

    @Test
    fun retriesTheOriginalDiaryEntryAfterTokenRefresh() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val session = StoredSession(origin, accountID, token)
            vault.write(historyJson.encodeToString(session))
            val renewed = session.copy(token = "b".repeat(43))
            val bodies = mutableListOf<String>()
            withHttp(MockEngine { request ->
                assertEquals(HttpMethod.Put, request.method)
                assertEquals("/v1/diary/days/$day/entries/$id", request.url.encodedPath)
                assertEquals("127.0.0.1", request.url.host)
                assertEquals(8080, request.url.port)
                assertTrue(request.url.parameters.names().isEmpty())
                assertNull(request.headers["Idempotency-Key"])
                val expectedToken = if (bodies.isEmpty()) token else renewed.token
                assertEquals("Bearer $expectedToken", request.headers[HttpHeaders.Authorization])
                val requestBody = assertIs<TextContent>(request.body)
                assertEquals(ContentType.Application.Json, requestBody.contentType.withoutParameters())
                assertEquals(
                    JsonObject(mapOf(
                        "transcript" to JsonPrimitive(transcript),
                        "events" to JsonArray(events.map { JsonPrimitive(it) }),
                    )),
                    historyJson.parseToJsonElement(requestBody.text),
                )
                bodies += requestBody.text
                if (bodies.size == 1) throw IOException("Response lost after commit")
                assertEquals(2, bodies.size)
                respond(historyJson.encodeToString(expected), HttpStatusCode.OK)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val mutableEvents = events.toMutableList()
                val ready = assertIs<DiaryEntryPreparationResult.Ready>(
                    client.prepareDiaryEntry(day, id.uppercase(), transcript, mutableEvents),
                )
                mutableEvents.clear()
                mutableEvents.add("Поздняя правка")
                assertFalse(ready.command.toString().contains("Расшифровка"))
                assertTrue(bodies.isEmpty())
                assertEquals(DiaryEntryWriteResult.Unconfirmed, client.sendDiaryEntry(ready.command))
                val otherScopes = listOf(
                    session.copy(accountID = "other-account"), session.copy(origin = "https://example.test"),
                )
                for (other in otherScopes) {
                    vault.write(historyJson.encodeToString(other))
                    assertEquals(DiaryEntryWriteResult.StaleCommand, client.sendDiaryEntry(ready.command))
                }
                vault.remove()
                assertEquals(DiaryEntryWriteResult.AuthRequired, client.sendDiaryEntry(ready.command))
                assertEquals(1, bodies.size)
                val stored = historyJson.encodeToString(renewed)
                vault.write(stored)
                assertEquals(DiaryEntryWriteResult.Accepted(expected), client.sendDiaryEntry(ready.command))
                assertEquals(2, bodies.size)
                assertEquals(bodies.first(), bodies.last())
                assertEquals(stored, vault.read())
                assertFalse(Files.exists(Path.of(path)))
            }
        }
    }

    @Test
    fun validatesDiaryEntryJsonSizeAndUnicodeBeforeSending() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            withHttp(MockEngine { throw AssertionError("Preparation must not send a diary request") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(DiaryEntryPreparationResult.AuthRequired, client.prepareDiaryEntry(day, id, "", emptyList()))
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                val emptyBody = """{"transcript":"","events":[]}"""
                val ready = assertIs<DiaryEntryPreparationResult.Ready>(client.prepareDiaryEntry(day, id, "", emptyList()))
                assertEquals(emptyBody, ready.command.body)
                val blankTranscript = "\r\n\u00a0"
                val blankEvents = listOf("", "\t")
                val blank = assertIs<DiaryEntryPreparationResult.Ready>(
                    client.prepareDiaryEntry(day, id, blankTranscript, blankEvents),
                )
                val blankBody = assertIs<JsonObject>(historyJson.parseToJsonElement(blank.command.body))
                assertEquals(JsonPrimitive(blankTranscript), blankBody["transcript"])
                assertEquals(JsonArray(blankEvents.map { JsonPrimitive(it) }), blankBody["events"])
                val invalid = DiaryEntryPreparationResult.InvalidRequest
                assertEquals(invalid, client.prepareDiaryEntry("2023-02-29", id, "", emptyList()))
                assertEquals(invalid, client.prepareDiaryEntry(day, "$id/entries", "", emptyList()))
                for (invalidText in listOf("x\u0000", "\uD800", "\uDC00")) {
                    assertEquals(invalid, client.prepareDiaryEntry(day, id, invalidText, emptyList()))
                    assertEquals(invalid, client.prepareDiaryEntry(day, id, "", listOf(invalidText)))
                }
                val limit = 32 * 1024
                val transcriptBytes = limit - emptyBody.length
                val maxTranscript = "я".repeat(transcriptBytes / 2) + "a".repeat(transcriptBytes % 2)
                val eventBytes = limit - """{"transcript":"","events":[""]}""".length
                val maxEvent = "\"".repeat(eventBytes / 2) + "a".repeat(eventBytes % 2)
                for ((text, items) in listOf(maxTranscript to emptyList<String>(), "" to listOf(maxEvent))) {
                    val boundary = assertIs<DiaryEntryPreparationResult.Ready>(
                        client.prepareDiaryEntry(day, id, text, items),
                    )
                    assertEquals(limit, boundary.command.body.encodeToByteArray().size)
                    assertEquals(invalid, client.prepareDiaryEntry(day, id, text + "a", items))
                }
                assertEquals(invalid, client.prepareDiaryEntry(day, id, "", List(limit) { "" }))
            }
        }
    }

    @Test
    fun onlyAcceptsReceiptsThatMatchThePreparedDiaryEntry() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val unconfirmed = DiaryEntryWriteResult.Unconfirmed
            val cases = listOf(
                Triple(HttpStatusCode.Created, historyJson.encodeToString(expected), DiaryEntryWriteResult.Accepted(expected)),
                Triple(HttpStatusCode.Created, "", unconfirmed),
                Triple(HttpStatusCode.OK, """{"id":"$id","transcript":""}""", unconfirmed),
                Triple(HttpStatusCode.OK, historyJson.encodeToString(expected.copy(id = "different")), unconfirmed),
                Triple(HttpStatusCode.OK, historyJson.encodeToString(expected.copy(transcript = transcript.trim())), unconfirmed),
                Triple(HttpStatusCode.OK, historyJson.encodeToString(expected.copy(events = events.reversed())), unconfirmed),
                Triple(HttpStatusCode.NoContent, "", unconfirmed),
                Triple(HttpStatusCode.BadRequest, "", DiaryEntryWriteResult.InvalidRequest),
                Triple(HttpStatusCode.Unauthorized, "", DiaryEntryWriteResult.AuthRequired),
                Triple(HttpStatusCode.Conflict, """{"code":"diary_entry_id_reused"}""", DiaryEntryWriteResult.IdReused),
                Triple(HttpStatusCode.Conflict, """{"code":"other_error"}""", unconfirmed),
                Triple(HttpStatusCode.Conflict, "{", unconfirmed),
                Triple(HttpStatusCode.ServiceUnavailable, "", unconfirmed),
            )
            for ((status, body, result) in cases) {
                withHttp(MockEngine { respond(body, status) }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    val ready = assertIs<DiaryEntryPreparationResult.Ready>(
                        client.prepareDiaryEntry(day, id, transcript, events),
                    )
                    assertEquals(result, client.sendDiaryEntry(ready.command))
                    assertEquals(stored, vault.read())
                }
            }
        }
    }

    @Test
    fun propagatesCancellationWhileSendingDiaryEntry() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val started = CompletableDeferred<Unit>()
            val propagated = CompletableDeferred<Unit>()
            withHttp(MockEngine {
                started.complete(Unit)
                awaitCancellation()
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val ready = assertIs<DiaryEntryPreparationResult.Ready>(
                    client.prepareDiaryEntry(day, id, "", emptyList()),
                )
                val job = launch {
                    try {
                        client.sendDiaryEntry(ready.command)
                    } catch (cancelled: CancellationException) {
                        propagated.complete(Unit)
                        throw cancelled
                    }
                }
                started.await()
                job.cancelAndJoin()
                assertTrue(propagated.isCompleted)
            }
        }
    }
}

class DiaryClarificationClientTest {
    private val day = "2024-02-29"
    private val entryId = "a1000000-1234-4abc-8def-1234567890ab"
    private val clarificationId = "b1000000-1234-4abc-8def-1234567890ab"
    private val event = "\ufeff  Уточнение 🫐.\r\nЕщё строка\t "

    @Test
    fun retriesTheSameDiaryCommandOnlyInItsOriginalScope() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val session = StoredSession(origin, accountID, token)
            vault.write(historyJson.encodeToString(session))
            val refreshed = session.copy(token = "b".repeat(43))
            val bodies = mutableListOf<String>()
            withHttp(MockEngine { request ->
                assertEquals(HttpMethod.Put, request.method)
                assertEquals(
                    "/v1/diary/days/$day/entries/$entryId/clarifications/$clarificationId",
                    request.url.encodedPath,
                )
                assertEquals("127.0.0.1", request.url.host)
                assertEquals(8080, request.url.port)
                assertTrue(request.url.parameters.names().isEmpty())
                assertNull(request.headers["Idempotency-Key"])
                val expectedToken = if (bodies.isEmpty()) token else refreshed.token
                assertEquals("Bearer $expectedToken", request.headers[HttpHeaders.Authorization])
                val body = assertIs<TextContent>(request.body)
                assertEquals(ContentType.Application.Json, body.contentType.withoutParameters())
                assertEquals(mapOf("event" to event), historyJson.decodeFromString<Map<String, String>>(body.text))
                bodies += body.text
                if (bodies.size == 1) throw IOException("Response lost after commit")
                assertEquals(2, bodies.size)
                respond("", HttpStatusCode.NoContent)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val prepared = client.prepareDiaryClarification(day, entryId.uppercase(), clarificationId.uppercase(), event)
                val command = assertIs<DiaryClarificationPreparationResult.Ready>(prepared).command
                assertTrue(bodies.isEmpty())
                assertEquals(DiaryClarificationResult.Unconfirmed, client.sendDiaryClarification(command))
                assertEquals(1, bodies.size)
                val otherScopes = listOf(session.copy(accountID = "other-account"), session.copy(origin = "https://example.test"))
                for (differentSession in otherScopes) {
                    vault.write(historyJson.encodeToString(differentSession))
                    assertEquals(DiaryClarificationResult.StaleCommand, client.sendDiaryClarification(command))
                }
                vault.remove()
                assertEquals(DiaryClarificationResult.AuthRequired, client.sendDiaryClarification(command))
                assertEquals(1, bodies.size)
                val stored = historyJson.encodeToString(refreshed)
                vault.write(stored)
                assertEquals(DiaryClarificationResult.Accepted, client.sendDiaryClarification(command))
                assertEquals(2, bodies.size)
                assertEquals(bodies.first(), bodies.last())
                assertEquals(stored, vault.read())
                assertFalse(Files.exists(Path.of(path)))
            }
        }
    }

    @Test
    fun validatesDiaryCommandBeforeAnyRequest() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            withHttp(MockEngine { throw AssertionError("Diary preparation must never send a request") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(
                    DiaryClarificationPreparationResult.AuthRequired,
                    client.prepareDiaryClarification(day, entryId, clarificationId, event),
                )
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                val invalid = DiaryClarificationPreparationResult.InvalidRequest
                assertEquals(invalid, client.prepareDiaryClarification("2023-02-29", entryId, clarificationId, event))
                assertEquals(invalid, client.prepareDiaryClarification(day, "$entryId/", clarificationId, event))
                assertEquals(invalid, client.prepareDiaryClarification(day, entryId, "$clarificationId?", event))
                for (text in listOf("", " \u0085\u00a0\t", "x\u0000", "\uD800", "\uDC00")) {
                    assertEquals(invalid, client.prepareDiaryClarification(day, entryId, clarificationId, text))
                }
                assertIs<DiaryClarificationPreparationResult.Ready>(
                    client.prepareDiaryClarification(day, entryId, clarificationId, "\u001c"),
                )
                for (text in listOf("я".repeat(2042), "\"".repeat(2042))) {
                    val ready = assertIs<DiaryClarificationPreparationResult.Ready>(
                        client.prepareDiaryClarification(day, entryId, clarificationId, text),
                    )
                    assertEquals(4096, ready.command.body.encodeToByteArray().size)
                    assertEquals(invalid, client.prepareDiaryClarification(day, entryId, clarificationId, text + "a"))
                }
            }
        }
    }

    @Test
    fun distinguishesDiaryAcknowledgmentAndRejections() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val cases = listOf(
                Triple(HttpStatusCode.Created, "", DiaryClarificationResult.Accepted),
                Triple(HttpStatusCode.BadRequest, "", DiaryClarificationResult.InvalidRequest),
                Triple(HttpStatusCode.Unauthorized, "", DiaryClarificationResult.AuthRequired),
                Triple(HttpStatusCode.NotFound, "", DiaryClarificationResult.Unavailable),
                Triple(HttpStatusCode.Conflict, """{"code":"clarification_id_reused"}""", DiaryClarificationResult.IdReused),
                Triple(HttpStatusCode.Conflict, """{"code":"other_conflict"}""", DiaryClarificationResult.Unconfirmed),
                Triple(HttpStatusCode.Conflict, """{"broken""", DiaryClarificationResult.Unconfirmed),
                Triple(HttpStatusCode.OK, "", DiaryClarificationResult.Unconfirmed),
                Triple(HttpStatusCode.ServiceUnavailable, "", DiaryClarificationResult.Unconfirmed),
            )
            for ((status, body, expected) in cases) {
                withHttp(MockEngine { respond(body, status) }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    val ready = assertIs<DiaryClarificationPreparationResult.Ready>(
                        client.prepareDiaryClarification(day, entryId, clarificationId, event),
                    )
                    assertEquals(expected, client.sendDiaryClarification(ready.command))
                    assertEquals(stored, vault.read())
                }
            }
        }
    }

    @Test
    fun propagatesCancellationWhileSendingDiaryClarification() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val started = CompletableDeferred<Unit>()
            val propagated = CompletableDeferred<Unit>()
            withHttp(MockEngine {
                started.complete(Unit)
                awaitCancellation()
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val ready = assertIs<DiaryClarificationPreparationResult.Ready>(
                    client.prepareDiaryClarification(day, entryId, clarificationId, event),
                )
                val job = launch {
                    try {
                        client.sendDiaryClarification(ready.command)
                    } catch (cancelled: CancellationException) {
                        propagated.complete(Unit)
                        throw cancelled
                    }
                }
                started.await()
                job.cancelAndJoin()
                assertTrue(propagated.isCompleted)
            }
        }
    }
}

class HabitListClientTest {
    private val simpleId = "a1000000-1234-4abc-8def-1234567890ab"
    private val compoundId = "b1000000-1234-4abc-8def-1234567890ab"
    private val simple = """{"id":"$simpleId","name":"Крем для рук","kind":"simple"}"""
    private val compound = """{"id":"$compoundId","name":"Зубы","kind":"compound"}"""

    @Test
    fun readsPagesOnDemandAndLeavesLocalStateUntouched() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            assertTrue(cache.enqueuePortionCorrection(scope, correction))
            val requests = mutableListOf<Pair<String, String?>>()
            withHttp(MockEngine { request ->
                assertEquals(HttpMethod.Get, request.method)
                assertEquals("/v1/habits", request.url.encodedPath)
                assertEquals("127.0.0.1", request.url.host)
                assertEquals(8080, request.url.port)
                assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                assertIs<OutgoingContent.NoContent>(request.body)
                val limit = assertNotNull(request.url.parameters.getAll("limit")).single()
                val after = request.url.parameters.getAll("after")?.single()
                assertEquals(if (after == null) setOf("limit") else setOf("limit", "after"), request.url.parameters.names())
                requests += limit to after
                when {
                    after == null && limit == "1" -> respond(pageJson(listOf(simple), simpleId))
                    after == null && limit == "2" -> respond(pageJson(listOf(simple, compound)))
                    after == simpleId -> respond(pageJson(listOf(compound)))
                    after == compoundId -> respond(pageJson(emptyList()))
                    else -> error("Unexpected list cursor")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val first = assertIs<HabitListResult.Loaded>(client.habitList(limit = 1)).page
                assertEquals(HabitListPage(listOf(HabitListEntry(simpleId, "Крем для рук", HabitKind.SIMPLE)), simpleId), first)
                assertEquals(listOf<Pair<String, String?>>("1" to null), requests)
                val cursor = assertNotNull(first.nextAfter).uppercase()
                assertEquals(
                    HabitListResult.Loaded(HabitListPage(listOf(HabitListEntry(compoundId, "Зубы", HabitKind.COMPOUND)), null)),
                    client.habitList(after = cursor, limit = 1),
                )
                assertEquals(listOf("1" to null, "1" to simpleId), requests)
                assertEquals(HabitListResult.Loaded(HabitListPage(emptyList(), null)), client.habitList(after = compoundId))
                assertEquals(
                    HabitListResult.Loaded(HabitListPage(listOf(
                        HabitListEntry(simpleId, "Крем для рук", HabitKind.SIMPLE),
                        HabitListEntry(compoundId, "Зубы", HabitKind.COMPOUND),
                    ), null)),
                    client.habitList(limit = 2),
                )
                assertEquals(listOf("1" to null, "1" to simpleId, "50" to compoundId, "2" to null), requests)
                assertEquals(
                    HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.CACHED, listOf(correction)),
                    client.cached(),
                )
                assertEquals("25", cache.cursor(scope))
                assertEquals(stored, vault.read())
            }
        }
    }

    @Test
    fun rejectsMissingSessionAndInvalidLimitOrCursorWithoutSending() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            withHttp(MockEngine { throw AssertionError("Missing session or invalid parameters must not send HTTP") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(HabitListResult.AuthRequired, client.habitList())
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                for (cursor in listOf("", " $simpleId", "$simpleId%2fparts")) {
                    assertEquals(HabitListResult.InvalidRequest, client.habitList(after = cursor))
                }
                for (limit in listOf(-1, 0, 101, Int.MAX_VALUE)) {
                    assertEquals(HabitListResult.InvalidRequest, client.habitList(limit = limit))
                }
            }
        }
    }

    @Test
    fun rejectsMalformedOrInconsistentPages() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            data class Case(val body: String, val limit: Int = 2, val after: String? = null)
            val cases = listOf(
                Case("{"),
                Case("""{"habits":[]}"""),
                Case(pageJson(listOf(simple.replace(simpleId, simpleId.uppercase())))),
                Case(pageJson(listOf(simple.replace(simpleId, "invalid-id")))),
                Case(pageJson(listOf(simple.replace("simple", "other")))),
                Case(pageJson(listOf(simple, compound)), limit = 1),
                Case(pageJson(listOf(compound, simple))),
                Case(pageJson(listOf(simple, simple))),
                Case(pageJson(listOf(simple)), after = simpleId),
                Case(pageJson(listOf(simple)), after = compoundId),
                Case(pageJson(listOf(simple), simpleId)),
                Case(pageJson(listOf(simple, compound), simpleId)),
                Case(pageJson(listOf(simple, compound), compoundId.uppercase())),
                Case(pageJson(emptyList(), simpleId)),
            )
            for (case in cases) {
                withHttp(MockEngine { respond(case.body) }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    assertEquals(HabitListResult.Error, client.habitList(case.after, case.limit), case.body)
                }
            }
        }
    }

    @Test
    fun separatesHttpRejectionsAndTemporaryFailures() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val cases = listOf(
                HttpStatusCode.BadRequest to HabitListResult.InvalidRequest,
                HttpStatusCode.Unauthorized to HabitListResult.AuthRequired,
                HttpStatusCode.ServiceUnavailable to HabitListResult.Offline,
                HttpStatusCode.InternalServerError to HabitListResult.Error,
                HttpStatusCode.NoContent to HabitListResult.Error,
                null to HabitListResult.Offline,
            )
            for ((status, expected) in cases) {
                withHttp(MockEngine {
                    if (status == null) throw IOException("connection interrupted")
                    respond("", status)
                }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    assertEquals(expected, client.habitList())
                    assertEquals(stored, vault.read())
                }
            }
        }
    }

    @Test
    fun propagatesCancellationWhileAwaitingThePage() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val started = CompletableDeferred<Unit>()
            val propagated = CompletableDeferred<Unit>()
            withHttp(MockEngine {
                started.complete(Unit)
                awaitCancellation()
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val job = launch {
                    try {
                        client.habitList()
                    } catch (cancelled: CancellationException) {
                        propagated.complete(Unit)
                        throw cancelled
                    }
                }
                started.await()
                job.cancelAndJoin()
                assertTrue(propagated.isCompleted)
            }
        }
    }

    private fun pageJson(entries: List<String>, cursor: String? = null): String {
        val next = cursor?.let { "\"$it\"" } ?: "null"
        return """{"habits":[${entries.joinToString(",")}],"next_after":$next}"""
    }
}

class HabitHistoryTest {
    @Test
    fun readsTheThreeGroupingsWithoutChangingTheMealCacheOrQueue() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val cache = HistoryCache(path)
            val scope = CacheScope(origin, accountID)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            assertTrue(cache.enqueuePortionCorrection(scope, correction))

            val from = "2024-02-27"
            val to = "2024-03-01"
            val dailyGoal = "9223372036854775807"
            val total = "27670116110564327421"
            val march = HabitHistoryPeriod(to, to, to, 1, null, 0, 0)
            val cases = mapOf(
                "day" to HabitHistory(HabitHistoryGrouping.DAY, listOf(
                    HabitHistoryPeriod(from, from, from, 1, dailyGoal, 1, 0),
                    HabitHistoryPeriod("2024-02-28", "2024-02-28", "2024-02-28", 0, dailyGoal, 1, 0),
                    HabitHistoryPeriod("2024-02-29", "2024-02-29", "2024-02-29", 0, dailyGoal, 1, 0),
                    march,
                )),
                "week" to HabitHistory(HabitHistoryGrouping.WEEK, listOf(
                    HabitHistoryPeriod("2024-02-26", from, to, 2, total, 3, 0),
                )),
                "month" to HabitHistory(HabitHistoryGrouping.MONTH, listOf(
                    HabitHistoryPeriod("2024-02-01", from, "2024-02-29", 1, total, 3, 0),
                    march,
                )),
            )
            val requests = mutableListOf<String>()
            withHttp(MockEngine { request ->
                assertEquals(HttpMethod.Get, request.method)
                assertEquals(habitHistoryPath, request.url.encodedPath)
                assertEquals("127.0.0.1", request.url.host)
                assertEquals(8080, request.url.port)
                assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                assertEquals(setOf("from", "to", "group_by"), request.url.parameters.names())
                assertEquals(listOf(from), request.url.parameters.getAll("from"))
                assertEquals(listOf(to), request.url.parameters.getAll("to"))
                val scale = assertNotNull(request.url.parameters.getAll("group_by")).single()
                requests += scale
                respond(habitHistoryJson(scale, cases.getValue(scale).periods))
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                for (history in cases.values) {
                    assertEquals(
                        HabitHistoryResult.Loaded(history),
                        client.habitHistory(historyHabitId.uppercase(), from, to, history.grouping),
                    )
                }
                assertEquals(HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.CACHED, listOf(correction)), client.cached())
                assertEquals("25", cache.cursor(scope))
                assertEquals(stored, vault.read())
            }
            assertEquals(listOf("day", "week", "month"), requests)
        }
    }

    @Test
    fun returnsAuthRequiredOrUnavailableWithoutRequestingWithoutSessionOrValidId() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            withHttp(MockEngine { throw AssertionError("An absent session or invalid UUID must not send HTTP") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(HabitHistoryResult.AuthRequired, client.habitHistory(historyHabitId, historyDay, historyDay, HabitHistoryGrouping.DAY))
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                assertEquals(HabitHistoryResult.Unavailable, client.habitHistory("../another", historyDay, historyDay, HabitHistoryGrouping.DAY))
            }
        }
    }

    @Test
    fun distinguishesHttpRejectionsAndConnectionFailuresFromWrongResponses() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val valid = habitHistoryJson("day", listOf(
                HabitHistoryPeriod(historyDay, historyDay, historyDay, 0, null, 0, 0),
            ))
            data class Case(val expected: HabitHistoryResult, val status: HttpStatusCode? = HttpStatusCode.OK, val body: String = "")
            val cases = listOf(
                Case(HabitHistoryResult.InvalidRequest, HttpStatusCode.BadRequest),
                Case(HabitHistoryResult.AuthRequired, HttpStatusCode.Unauthorized),
                Case(HabitHistoryResult.Unavailable, HttpStatusCode.NotFound),
                Case(HabitHistoryResult.Offline, HttpStatusCode.BadGateway),
                Case(HabitHistoryResult.Offline, HttpStatusCode.ServiceUnavailable),
                Case(HabitHistoryResult.Offline, HttpStatusCode.GatewayTimeout),
                Case(HabitHistoryResult.Offline, null),
                Case(HabitHistoryResult.Error, HttpStatusCode.InternalServerError),
                Case(HabitHistoryResult.Error, body = "{"),
                Case(HabitHistoryResult.Error, body = valid.replace("\"day\"", "\"week\"")),
                Case(HabitHistoryResult.Error, body = valid.replace("\"day\"", "\"year\"")),
                Case(HabitHistoryResult.Error, body = valid.replace("\"goal_total\":null,", "")),
                Case(HabitHistoryResult.Error, body = valid.replace("\"goal_total\":null", "\"goal_total\":123")),
                Case(HabitHistoryResult.Error, body = valid.replace("\"goal_total\":null", "\"goal_total\":\"1e42\"")),
                Case(HabitHistoryResult.Error, body = """{"group_by":"day","periods":[]}"""),
            )
            for (case in cases) {
                withHttp(MockEngine { request ->
                    val from = if (case.status == HttpStatusCode.BadRequest) "invalid&group_by=month" else historyDay
                    assertEquals(listOf(from), request.url.parameters.getAll("from"))
                    assertEquals(listOf("day"), request.url.parameters.getAll("group_by"))
                    val status = case.status ?: throw IOException("connection interrupted")
                    respond(case.body, status)
                }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    val from = if (case.status == HttpStatusCode.BadRequest) "invalid&group_by=month" else historyDay
                    assertEquals(case.expected, client.habitHistory(historyHabitId, from, historyDay, HabitHistoryGrouping.DAY))
                }
            }
        }
    }

    @Test
    fun propagatesCancellationDuringHabitHistoryRead() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val started = CompletableDeferred<Unit>()
            val propagated = CompletableDeferred<Unit>()
            withHttp(MockEngine { request ->
                assertEquals(habitHistoryPath, request.url.encodedPath)
                started.complete(Unit)
                awaitCancellation()
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val job = launch {
                    try {
                        client.habitHistory(historyHabitId, historyDay, historyDay, HabitHistoryGrouping.DAY)
                    } catch (cancelled: CancellationException) {
                        propagated.complete(Unit)
                        throw cancelled
                    }
                }
                started.await()
                job.cancelAndJoin()
                assertTrue(propagated.isCompleted)
            }
        }
    }

    private fun habitHistoryJson(grouping: String, periods: List<HabitHistoryPeriod>): String {
        val body = periods.joinToString(",") { period ->
            val goal = period.goalTotal?.let { "\"$it\"" } ?: "null"
            """
            {"period_start":"${period.periodStart}","first_day":"${period.firstDay}","last_day":"${period.lastDay}",
             "completed_count":${period.completedCount},"goal_total":$goal,"days_with_goal":${period.daysWithGoal},
             "days_meeting_goal":${period.daysMeetingGoal}}
            """.trimIndent()
        }
        return """{"group_by":"$grouping","periods":[$body]}"""
    }
}

class HabitPartsClientTest {
    @Test
    fun readsPartsAndRepeatsTheExactEmptyPutAfterALostResponse() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            assertTrue(cache.enqueuePortionCorrection(scope, correction))

            val beforeStart = "2024-02-28"
            var marked = false
            val received = mutableListOf<Pair<HttpMethod, String>>()
            withHttp(MockEngine { request ->
                assertEquals("127.0.0.1", request.url.host)
                assertEquals(8080, request.url.port)
                assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                assertNull(request.headers["Idempotency-Key"])
                assertIs<OutgoingContent.NoContent>(request.body)
                assertFalse(request.url.toString().contains(token))
                received += request.method to request.url.toString()
                when (request.method) {
                    HttpMethod.Get -> {
                        assertEquals(habitPartsPath, request.url.encodedPath)
                        assertEquals(setOf("date"), request.url.parameters.names())
                        val day = assertNotNull(request.url.parameters.getAll("date")).single()
                        assertTrue(day == beforeStart || day == historyDay)
                        respond(partStatesJson(day, if (day == beforeStart) null else 2, marked && day == historyDay))
                    }
                    HttpMethod.Put -> {
                        assertEquals(habitPartMarkPath, request.url.encodedPath)
                        assertTrue(request.url.parameters.names().isEmpty())
                        if (!marked) {
                            marked = true
                            throw IOException("response lost after the mark was stored")
                        }
                        respond("", HttpStatusCode.NoContent)
                    }
                    else -> error("Unexpected request")
                }
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(partsLoaded(beforeStart, null, false), client.habitDayParts(historyHabitId, beforeStart))
                assertEquals(partsLoaded(historyDay, 2, false), client.habitDayParts(historyHabitId.uppercase(), historyDay))
                assertEquals(
                    HabitPartMarkResult.Unconfirmed,
                    client.markHabitPart(historyHabitId.uppercase(), morningPartId.uppercase(), historyDay),
                )
                assertEquals(
                    HabitPartMarkResult.Accepted,
                    client.markHabitPart(historyHabitId, morningPartId, historyDay),
                )
                assertEquals(
                    HabitPartMarkResult.Accepted,
                    client.markHabitPart(historyHabitId, morningPartId, historyDay),
                )
                assertEquals(partsLoaded(historyDay, 2, true), client.habitDayParts(historyHabitId, historyDay))
                assertEquals(HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.CACHED, listOf(correction)), client.cached())
                assertEquals("25", cache.cursor(scope))
                assertEquals(stored, vault.read())
            }
            assertEquals(
                listOf(HttpMethod.Get, HttpMethod.Get, HttpMethod.Put, HttpMethod.Put, HttpMethod.Put, HttpMethod.Get),
                received.map { it.first },
            )
            assertEquals(List(3) { "$origin$habitPartMarkPath" }, received.filter { it.first == HttpMethod.Put }.map { it.second })
        }
    }

    @Test
    fun doesNotSendRequestsForMissingSessionOrInvalidPathInputs() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            withHttp(MockEngine { throw AssertionError("A missing session or invalid path input must not send HTTP") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(HabitDayPartsResult.AuthRequired, client.habitDayParts(historyHabitId, historyDay))
                assertEquals(HabitPartMarkResult.AuthRequired, client.markHabitPart(historyHabitId, morningPartId, historyDay))
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                for (id in listOf("../another", "$historyHabitId%2Fparts", " $historyHabitId")) {
                    assertEquals(HabitDayPartsResult.Unavailable, client.habitDayParts(id, historyDay))
                    assertEquals(HabitPartMarkResult.Unavailable, client.markHabitPart(id, morningPartId, historyDay))
                    assertEquals(HabitPartMarkResult.Unavailable, client.markHabitPart(historyHabitId, id, historyDay))
                }
                for (date in listOf("2024-02-30", "2024-2-29", "0000-02-29", "$historyDay/../completions")) {
                    assertEquals(HabitDayPartsResult.InvalidRequest, client.habitDayParts(historyHabitId, date))
                    assertEquals(HabitPartMarkResult.InvalidRequest, client.markHabitPart(historyHabitId, morningPartId, date))
                }
            }
        }
    }

    @Test
    fun distinguishesKnownErrorsAndKeepsUncertainWritesUnconfirmed() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            data class Case(
                val status: HttpStatusCode?,
                val read: HabitDayPartsResult,
                val mark: HabitPartMarkResult,
                val body: String = "",
            )
            val cases = listOf(
                Case(HttpStatusCode.BadRequest, HabitDayPartsResult.InvalidRequest, HabitPartMarkResult.InvalidRequest),
                Case(HttpStatusCode.Unauthorized, HabitDayPartsResult.AuthRequired, HabitPartMarkResult.AuthRequired),
                Case(HttpStatusCode.NotFound, HabitDayPartsResult.Unavailable, HabitPartMarkResult.Unavailable),
                Case(HttpStatusCode.Conflict, HabitDayPartsResult.NoParts, HabitPartMarkResult.Unconfirmed,
                    """{"code":"habit_has_no_parts"}"""),
                Case(HttpStatusCode.Conflict, HabitDayPartsResult.Error, HabitPartMarkResult.NotStarted,
                    """{"code":"habit_not_started"}"""),
                Case(HttpStatusCode.Conflict, HabitDayPartsResult.Error, HabitPartMarkResult.Unconfirmed, """{"code":"other"}"""),
                Case(HttpStatusCode.Conflict, HabitDayPartsResult.Error, HabitPartMarkResult.Unconfirmed, "{"),
                Case(null, HabitDayPartsResult.Offline, HabitPartMarkResult.Unconfirmed),
                Case(HttpStatusCode.ServiceUnavailable, HabitDayPartsResult.Offline, HabitPartMarkResult.Unconfirmed),
                Case(HttpStatusCode.InternalServerError, HabitDayPartsResult.Error, HabitPartMarkResult.Unconfirmed),
                Case(HttpStatusCode.OK, HabitDayPartsResult.Error, HabitPartMarkResult.Unconfirmed, "{"),
                Case(HttpStatusCode.OK, HabitDayPartsResult.Error, HabitPartMarkResult.Unconfirmed,
                    partStatesJson("2024-03-01", 2, false)),
                Case(HttpStatusCode.OK, HabitDayPartsResult.Error, HabitPartMarkResult.Unconfirmed,
                    partStatesJson(historyDay, null, false).replace("\"goal\":null,", "")),
            )
            for (case in cases) {
                withHttp(MockEngine {
                    val status = case.status ?: throw IOException("connection interrupted")
                    respond(case.body, status)
                }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    assertEquals(case.read, client.habitDayParts(historyHabitId, historyDay))
                    assertEquals(case.mark, client.markHabitPart(historyHabitId, morningPartId, historyDay))
                }
            }
        }
    }

    @Test
    fun propagatesCancellationDuringReadAndWrite() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            for (method in listOf(HttpMethod.Get, HttpMethod.Put)) {
                val started = CompletableDeferred<Unit>()
                val propagated = CompletableDeferred<Unit>()
                withHttp(MockEngine { request ->
                    assertEquals(method, request.method)
                    started.complete(Unit)
                    awaitCancellation()
                }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    val job = launch {
                        try {
                            if (method == HttpMethod.Get) {
                                client.habitDayParts(historyHabitId, historyDay)
                            } else {
                                client.markHabitPart(historyHabitId, morningPartId, historyDay)
                            }
                        } catch (cancelled: CancellationException) {
                            propagated.complete(Unit)
                            throw cancelled
                        }
                    }
                    started.await()
                    job.cancelAndJoin()
                    assertTrue(propagated.isCompleted)
                }
            }
        }
    }

    private fun partsLoaded(date: String, goal: Int?, morningDone: Boolean) = HabitDayPartsResult.Loaded(
        HabitDayParts(date, if (morningDone) 1L else 0L, goal, listOf(
            HabitDayPart(morningPartId, "Утро", morningDone),
            HabitDayPart(eveningPartId, "Вечер", false),
        )),
    )

    private fun partStatesJson(date: String, goal: Int?, morningDone: Boolean) = """
        {"date":"$date","completed_count":${if (morningDone) 1 else 0},"goal":$goal,
         "parts":[{"id":"$morningPartId","name":"Утро","completed":$morningDone},
         {"id":"$eveningPartId","name":"Вечер","completed":false}]}
    """.trimIndent()
}

class CompoundHabitCreationTest {
    private val command = CompoundHabitCreationCommand(
        historyHabitId.uppercase(), " Зубы ", historyDay, listOf(" Утро", "Вечер "),
    )
    private val accepted = CompoundHabitCreationResult.Accepted(
        CompoundHabit(historyHabitId, "Зубы", historyDay, listOf(
            CompoundHabitPart(morningPartId, "Утро"),
            CompoundHabitPart(eveningPartId, "Вечер"),
        )),
    )

    @Test
    fun acceptsCreationAndReplaysTheExactPutAfterAResponseIsLost() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            assertTrue(cache.enqueuePortionCorrection(scope, correction))
            val expectedBody = """{"name":" Зубы ","start_date":"2024-02-29","parts":[" Утро","Вечер "]}"""
            val expectedUrl = "$origin/v1/habits/$historyHabitId/compound"
            for (loseFirstResponse in listOf(false, true)) {
                val requests = mutableListOf<Pair<String, String>>()
                withHttp(MockEngine { request ->
                    assertEquals(HttpMethod.Put, request.method)
                    assertEquals(expectedUrl, request.url.toString())
                    assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                    assertNull(request.headers["Idempotency-Key"])
                    val body = assertIs<TextContent>(request.body)
                    assertEquals(ContentType.Application.Json, body.contentType)
                    requests += request.url.toString() to body.text
                    if (loseFirstResponse && requests.size == 1) throw IOException("response lost after creation")
                    respond(habitReceiptJson(), if (loseFirstResponse) HttpStatusCode.OK else HttpStatusCode.Created)
                }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    if (loseFirstResponse) {
                        assertEquals(CompoundHabitCreationResult.Unconfirmed, client.createCompoundHabit(command))
                    }
                    assertEquals(accepted, client.createCompoundHabit(command))
                    assertEquals(HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.CACHED, listOf(correction)), client.cached())
                    assertEquals("25", cache.cursor(scope))
                    assertEquals(stored, vault.read())
                }
                assertEquals(List(if (loseFirstResponse) 2 else 1) { expectedUrl to expectedBody }, requests)
            }
        }
    }

    @Test
    fun requiresSessionUuidAndCalendarDateBeforeSending() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            withHttp(MockEngine { throw AssertionError("A missing session or invalid key or date must not send HTTP") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(CompoundHabitCreationResult.AuthRequired, client.createCompoundHabit(command))
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                for (invalid in listOf(
                    command.copy(habitId = "$historyHabitId/../another"),
                    command.copy(habitId = "$historyHabitId%2Fanother"),
                    command.copy(startDate = "2024-02-30"),
                    command.copy(startDate = "2024-2-29"),
                    command.copy(startDate = "0000-01-01"),
                )) {
                    assertEquals(CompoundHabitCreationResult.InvalidRequest, client.createCompoundHabit(invalid))
                }
            }
        }
    }

    @Test
    fun distinguishesKnownRejectionsAndValidatesSuccessfulReceipts() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            data class Case(
                val status: HttpStatusCode,
                val result: CompoundHabitCreationResult,
                val body: String = "",
                val input: CompoundHabitCreationCommand? = null,
            )
            val unconfirmed = CompoundHabitCreationResult.Unconfirmed
            val cases = listOf(
                Case(
                    HttpStatusCode.BadRequest,
                    CompoundHabitCreationResult.InvalidRequest,
                    input = command.copy(name = "", parts = listOf("Утро")),
                ),
                Case(HttpStatusCode.Unauthorized, CompoundHabitCreationResult.AuthRequired),
                Case(HttpStatusCode.Conflict, CompoundHabitCreationResult.IdReused, """{"code":"habit_id_reused"}"""),
                Case(HttpStatusCode.Conflict, unconfirmed, """{"code":"other"}"""),
                Case(HttpStatusCode.Conflict, unconfirmed, "{"),
                Case(HttpStatusCode.ServiceUnavailable, unconfirmed),
                Case(HttpStatusCode.Accepted, unconfirmed, habitReceiptJson()),
                Case(HttpStatusCode.Created, unconfirmed, "{"),
                Case(HttpStatusCode.OK, unconfirmed, habitReceiptJson(id = morningPartId)),
                Case(HttpStatusCode.Created, unconfirmed, habitReceiptJson(date = "2024-03-01")),
                Case(HttpStatusCode.Created, unconfirmed, habitReceiptJson(name = "Другая привычка")),
                Case(HttpStatusCode.OK, unconfirmed, habitReceiptJson(parts = """[{"id":"$morningPartId","name":"Утро"}]""")),
                Case(
                    HttpStatusCode.OK,
                    unconfirmed,
                    habitReceiptJson(parts = """[{"id":"$eveningPartId","name":"Вечер"},{"id":"$morningPartId","name":"Утро"}]"""),
                ),
                Case(HttpStatusCode.Created, unconfirmed, habitReceiptJson(eveningId = morningPartId)),
                Case(HttpStatusCode.OK, unconfirmed, habitReceiptJson(eveningId = eveningPartId.uppercase())),
                Case(HttpStatusCode.Created, unconfirmed, habitReceiptJson(eveningId = "invalid-id")),
            )
            for (case in cases) {
                var requests = 0
                withHttp(MockEngine {
                    requests++
                    respond(case.body, case.status)
                }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    assertEquals(
                        case.result,
                        client.createCompoundHabit(case.input ?: command),
                        "unexpected result for ${case.status} ${case.body}",
                    )
                }
                assertEquals(1, requests)
            }
        }
    }

    @Test
    fun propagatesCancellationWhileAwaitingCreationReceipt() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val started = CompletableDeferred<Unit>()
            val propagated = CompletableDeferred<Unit>()
            withHttp(MockEngine { request ->
                assertEquals(HttpMethod.Put, request.method)
                started.complete(Unit)
                awaitCancellation()
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val job = launch {
                    try {
                        client.createCompoundHabit(command)
                    } catch (cancelled: CancellationException) {
                        propagated.complete(Unit)
                        throw cancelled
                    }
                }
                started.await()
                job.cancelAndJoin()
                assertTrue(propagated.isCompleted)
            }
        }
    }

    private fun habitReceiptJson(
        id: String = historyHabitId,
        date: String = historyDay,
        name: String = "Зубы",
        eveningId: String = eveningPartId,
        parts: String = """[{"id":"$morningPartId","name":"Утро"},{"id":"$eveningId","name":"Вечер"}]""",
    ) = """{"id":"$id","name":"$name","start_date":"$date","parts":$parts}"""
}

class SimpleHabitCreationTest {
    private val command = SimpleHabitCreationCommand(historyHabitId.uppercase(), " \u0085Крем для рук\u00a0 ")
    private val accepted = SimpleHabitCreationResult.Accepted(SimpleHabit(historyHabitId, "Крем для рук"))

    @Test
    fun acceptsCreationAndRetriesTheExactPutAfterResponseLoss() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            assertTrue(cache.enqueuePortionCorrection(scope, correction))
            for (loseResponse in listOf(false, true)) {
                val bodies = mutableListOf<String>()
                withHttp(MockEngine { request ->
                    assertEquals(HttpMethod.Put, request.method)
                    assertEquals("$origin/v1/habits/$historyHabitId", request.url.toString())
                    assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                    assertNull(request.headers["Idempotency-Key"])
                    val body = assertIs<TextContent>(request.body)
                    assertEquals(ContentType.Application.Json, body.contentType)
                    assertEquals(
                        JsonObject(mapOf("name" to JsonPrimitive(command.name))),
                        historyJson.decodeFromString<JsonObject>(body.text),
                    )
                    bodies += body.text
                    if (loseResponse && bodies.size == 1) throw IOException("response lost after creation")
                    respond(simpleHabitReceipt(), if (loseResponse) HttpStatusCode.OK else HttpStatusCode.Created)
                }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    if (loseResponse) {
                        assertEquals(SimpleHabitCreationResult.Unconfirmed, client.createSimpleHabit(command))
                    }
                    assertEquals(accepted, client.createSimpleHabit(command))
                    assertEquals(
                        HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.CACHED, listOf(correction)),
                        client.cached(),
                    )
                    assertEquals("25", cache.cursor(scope))
                    assertEquals(stored, vault.read())
                }
                assertEquals(if (loseResponse) 2 else 1, bodies.size)
                assertEquals(1, bodies.distinct().size)
            }
        }
    }

    @Test
    fun rejectsMissingSessionAndInvalidUuidWithoutRequest() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            withHttp(MockEngine { throw AssertionError("A missing session or invalid UUID must not send HTTP") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(SimpleHabitCreationResult.AuthRequired, client.createSimpleHabit(command))
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                for (id in listOf("../another", "$historyHabitId%2Fparts", " $historyHabitId")) {
                    assertEquals(SimpleHabitCreationResult.InvalidRequest, client.createSimpleHabit(command.copy(habitId = id)))
                }
            }
        }
    }

    @Test
    fun distinguishesKnownRejectionsFromUnconfirmedResults() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            data class Case(
                val status: HttpStatusCode,
                val result: SimpleHabitCreationResult,
                val body: String = "",
                val inputName: String? = null,
            )
            val unconfirmed = SimpleHabitCreationResult.Unconfirmed
            val cases = listOf(
                Case(HttpStatusCode.BadRequest, SimpleHabitCreationResult.InvalidRequest, inputName = " \t"),
                Case(HttpStatusCode.Unauthorized, SimpleHabitCreationResult.AuthRequired),
                Case(HttpStatusCode.Conflict, SimpleHabitCreationResult.IdReused, """{"code":"habit_id_reused"}"""),
                Case(HttpStatusCode.Conflict, unconfirmed, """{"code":"other"}"""),
                Case(HttpStatusCode.Conflict, unconfirmed, "{"),
                Case(HttpStatusCode.ServiceUnavailable, unconfirmed),
                Case(HttpStatusCode.Accepted, unconfirmed, simpleHabitReceipt()),
                Case(HttpStatusCode.OK, unconfirmed, simpleHabitReceipt(id = morningPartId)),
                Case(HttpStatusCode.Created, unconfirmed, simpleHabitReceipt(id = historyHabitId.uppercase())),
                Case(HttpStatusCode.Created, unconfirmed, simpleHabitReceipt(name = "Другое имя")),
                Case(HttpStatusCode.Created, unconfirmed, simpleHabitReceipt(name = ""), inputName = " \t"),
                Case(HttpStatusCode.OK, unconfirmed, "{"),
            )
            for (case in cases) {
                var requests = 0
                withHttp(MockEngine { request ->
                    requests++
                    val body = assertIs<TextContent>(request.body)
                    assertEquals(
                        JsonObject(mapOf("name" to JsonPrimitive(case.inputName ?: command.name))),
                        historyJson.decodeFromString<JsonObject>(body.text),
                    )
                    respond(case.body, case.status)
                }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    val input = case.inputName?.let { command.copy(name = it) } ?: command
                    assertEquals(case.result, client.createSimpleHabit(input), "${case.status} ${case.body}")
                    assertEquals(stored, vault.read())
                }
                assertEquals(1, requests)
            }
        }
    }

    @Test
    fun propagatesCancellationWhileAwaitingSimpleHabitReceipt() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val started = CompletableDeferred<Unit>()
            val propagated = CompletableDeferred<Unit>()
            withHttp(MockEngine {
                started.complete(Unit)
                awaitCancellation()
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val job = launch {
                    try {
                        client.createSimpleHabit(command)
                    } catch (cancelled: CancellationException) {
                        propagated.complete(Unit)
                        throw cancelled
                    }
                }
                started.await()
                job.cancelAndJoin()
                assertTrue(propagated.isCompleted)
            }
        }
    }

    private fun simpleHabitReceipt(id: String = historyHabitId, name: String = "Крем для рук") =
        """{"id":"$id","name":"$name"}"""
}

class HabitCompletionMarkTest {
    private val completionId = "a2345678-1234-4abc-8def-1234567890ab"
    private val completionUrl = "$origin/v1/habits/$historyHabitId/completions/$completionId"

    @Test
    fun retriesTheSamePutAfterResponseLossAndLeavesLocalHistoryUntouched() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val scope = CacheScope(origin, accountID)
            val cache = HistoryCache(path)
            cache.replace(scope, null, Snapshot("25", listOf(mealBeforeCorrection)))
            assertTrue(cache.enqueuePortionCorrection(scope, correction))
            val requests = mutableListOf<Pair<String, String>>()
            withHttp(MockEngine { request ->
                assertEquals(HttpMethod.Put, request.method)
                assertEquals(completionUrl, request.url.toString())
                assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                assertNull(request.headers["Idempotency-Key"])
                val body = assertIs<TextContent>(request.body)
                assertEquals(ContentType.Application.Json, body.contentType)
                requests += request.url.toString() to body.text
                if (requests.size == 1) throw IOException("response lost after marking")
                respond("", HttpStatusCode.NoContent)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(
                    HabitCompletionMarkResult.Unconfirmed,
                    client.markHabitCompletion(historyHabitId.uppercase(), completionId.uppercase(), historyDay),
                )
                assertEquals(
                    HabitCompletionMarkResult.Accepted,
                    client.markHabitCompletion(historyHabitId, completionId, historyDay),
                )
                assertEquals(
                    HistoryState(true, listOf(mealBeforeCorrection), HistoryStatus.CACHED, listOf(correction)),
                    client.cached(),
                )
                assertEquals("25", cache.cursor(scope))
                assertEquals(stored, vault.read())
            }
            assertEquals(List(2) { completionUrl to """{"date":"$historyDay"}""" }, requests)
        }
    }

    @Test
    fun rejectsMissingSessionAndInvalidIdsOrDatesWithoutSending() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            withHttp(MockEngine { throw AssertionError("Missing session or invalid inputs must not send HTTP") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(HabitCompletionMarkResult.AuthRequired, client.markHabitCompletion(historyHabitId, completionId, historyDay))
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                for (id in listOf("../another", "$historyHabitId%2Fparts", " $completionId")) {
                    assertEquals(HabitCompletionMarkResult.Unavailable, client.markHabitCompletion(id, completionId, historyDay))
                    assertEquals(HabitCompletionMarkResult.InvalidRequest, client.markHabitCompletion(historyHabitId, id, historyDay))
                }
                for (date in listOf("2024-02-30", "2024-2-29", "0000-01-01", "$historyDay&next=1")) {
                    assertEquals(HabitCompletionMarkResult.InvalidRequest, client.markHabitCompletion(historyHabitId, completionId, date))
                }
            }
        }
    }

    @Test
    fun distinguishesKnownRejectionsAndRequiresNoContentForSuccess() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            data class Case(val status: HttpStatusCode, val result: HabitCompletionMarkResult, val body: String = "")
            val unconfirmed = HabitCompletionMarkResult.Unconfirmed
            val cases = listOf(
                Case(HttpStatusCode.BadRequest, HabitCompletionMarkResult.InvalidRequest),
                Case(HttpStatusCode.Unauthorized, HabitCompletionMarkResult.AuthRequired),
                Case(HttpStatusCode.NotFound, HabitCompletionMarkResult.Unavailable),
                Case(HttpStatusCode.Conflict, HabitCompletionMarkResult.CompletionIdReused, """{"code":"completion_id_reused"}"""),
                Case(HttpStatusCode.Conflict, HabitCompletionMarkResult.UsesParts, """{"code":"habit_uses_parts"}"""),
                Case(HttpStatusCode.Conflict, unconfirmed, """{"code":"habit_not_started"}"""),
                Case(HttpStatusCode.Conflict, unconfirmed, "{"),
                Case(HttpStatusCode.ServiceUnavailable, unconfirmed),
                Case(HttpStatusCode.OK, unconfirmed),
                Case(HttpStatusCode.Created, unconfirmed),
            )
            for (case in cases) {
                withHttp(MockEngine { respond(case.body, case.status) }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    assertEquals(
                        case.result,
                        client.markHabitCompletion(historyHabitId, completionId, historyDay),
                        "${case.status} ${case.body}",
                    )
                    assertEquals(stored, vault.read())
                }
            }
        }
    }

    @Test
    fun propagatesCancellationWhileAwaitingTheMarkResponse() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val started = CompletableDeferred<Unit>()
            val propagated = CompletableDeferred<Unit>()
            withHttp(MockEngine {
                started.complete(Unit)
                awaitCancellation()
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                val job = launch {
                    try {
                        client.markHabitCompletion(historyHabitId, completionId, historyDay)
                    } catch (cancelled: CancellationException) {
                        propagated.complete(Unit)
                        throw cancelled
                    }
                }
                started.await()
                job.cancelAndJoin()
                assertTrue(propagated.isCompleted)
            }
        }
    }
}

class HabitGoalUpdateTest {
    @Test
    fun writesTheDatedGoalOrExplicitNullAndDoesNotRetryAnUnconfirmedWrite() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            val stored = historyJson.encodeToString(StoredSession(origin, accountID, token))
            vault.write(stored)
            val requests = mutableListOf<String>()
            withHttp(MockEngine { request ->
                assertEquals(HttpMethod.Put, request.method)
                assertEquals("$origin/v1/habits/$historyHabitId/goals/$historyDay", request.url.toString())
                assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
                val body = assertIs<OutgoingContent.WriteChannelContent>(request.body)
                assertEquals(ContentType.Application.Json, body.contentType)
                val payload = body.toByteArray()
                assertEquals(payload.size.toLong(), body.contentLength)
                requests += payload.decodeToString()
                if (requests.size == 2) throw IOException("response lost after writing")
                respond("", HttpStatusCode.NoContent)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(HabitGoalUpdateResult.Accepted, client.setHabitGoal(historyHabitId.uppercase(), historyDay, 3))
                assertEquals(HabitGoalUpdateResult.Unconfirmed, client.setHabitGoal(historyHabitId, historyDay, null))
                assertEquals(listOf("""{"times_per_day":3}""", """{"times_per_day":null}"""), requests)
                assertEquals(stored, vault.read())
            }
        }
    }

    @Test
    fun writesBufferedJsonWhenTheTransportHandlesOneShotDelivery() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
            val goalPath = "/v1/habits/$historyHabitId/goals/$historyDay"
            withHttp(MockEngine { request ->
                assertEquals(goalPath, request.url.encodedPath)
                assertTrue(isHabitGoalWrite(request.method.value, request.url.encodedPath))
                assertFalse(isHabitGoalWrite(HttpMethod.Get.value, request.url.encodedPath))
                assertFalse(isHabitGoalWrite(request.method.value, habitHistoryPath))
                val body = assertIs<TextContent>(request.body)
                assertEquals(ContentType.Application.Json, body.contentType)
                assertEquals("""{"times_per_day":null}""", body.text)
                respond("", HttpStatusCode.NoContent)
            }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true, streamHabitGoalBody = false)
                assertEquals(HabitGoalUpdateResult.Accepted, client.setHabitGoal(historyHabitId, historyDay, null))
            }
        }
    }

    @Test
    fun validatesSessionAndInputBeforeSendingAndDistinguishesKnownResponses() = runTest {
        withDatabase { path ->
            val vault = TestVault()
            withHttp(MockEngine { error("This input must not send HTTP") }) { http ->
                val client = historyClient(http, path, vault, allowLocalHttp = true)
                assertEquals(HabitGoalUpdateResult.AuthRequired, client.setHabitGoal(historyHabitId, historyDay, 2))
                vault.write(historyJson.encodeToString(StoredSession(origin, accountID, token)))
                assertEquals(HabitGoalUpdateResult.Unavailable, client.setHabitGoal("../another", historyDay, 2))
                assertEquals(HabitGoalUpdateResult.InvalidRequest, client.setHabitGoal(historyHabitId, "2024-02-30", 2))
                for (count in listOf(0L, -1L, 9_007_199_254_740_992L)) {
                    assertEquals(HabitGoalUpdateResult.InvalidRequest, client.setHabitGoal(historyHabitId, historyDay, count))
                }
            }

            data class Case(val status: HttpStatusCode, val result: HabitGoalUpdateResult, val body: String = "")
            for (case in listOf(
                Case(HttpStatusCode.BadRequest, HabitGoalUpdateResult.InvalidRequest),
                Case(HttpStatusCode.Unauthorized, HabitGoalUpdateResult.AuthRequired),
                Case(HttpStatusCode.NotFound, HabitGoalUpdateResult.Unavailable),
                Case(HttpStatusCode.Conflict, HabitGoalUpdateResult.DateConflict, """{"code":"habit_goal_date_conflict"}"""),
                Case(HttpStatusCode.Conflict, HabitGoalUpdateResult.UsesParts, """{"code":"habit_uses_parts"}"""),
                Case(HttpStatusCode.Conflict, HabitGoalUpdateResult.Unconfirmed, """{"code":"unexpected"}"""),
                Case(HttpStatusCode.OK, HabitGoalUpdateResult.Unconfirmed),
                Case(HttpStatusCode.ServiceUnavailable, HabitGoalUpdateResult.Unconfirmed),
            )) {
                withHttp(MockEngine { respond(case.body, case.status) }) { http ->
                    val client = historyClient(http, path, vault, allowLocalHttp = true)
                    assertEquals(case.result, client.setHabitGoal(historyHabitId, historyDay, 9_007_199_254_740_991L))
                }
            }
        }
    }
}

private const val historyHabitId = "b91c0817-b2e0-43b6-bbb9-88ccb5c0cd83"
private const val habitHistoryPath = "/v1/habits/$historyHabitId/history"
private const val historyDay = "2024-02-29"
private const val morningPartId = "6bb18080-919f-4031-9333-6ec66e28f72b"
private const val eveningPartId = "1d00e782-c77b-45d6-b898-a97867ac8f3e"
private const val habitPartsPath = "/v1/habits/$historyHabitId/parts"
private const val habitPartMarkPath = "$habitPartsPath/$morningPartId/completions/$historyDay"

private class TestVault : SessionVault {
    private var stored: String? = null
    override fun read(): String? = stored
    override fun write(value: String): Boolean {
        stored = value
        return true
    }
    override fun remove(): Boolean {
        stored = null
        return true
    }
}

private inline fun withDatabase(block: (String) -> Unit) {
    val directory = Files.createTempDirectory("history-cache-test")
    try {
        block(directory.resolve("history.sqlite").toString())
    } finally {
        directory.toFile().deleteRecursively()
    }
}

private inline fun withHttp(engine: MockEngine, block: (HttpClient) -> Unit) {
    val http = HttpClient(engine) { configureHistoryHttp() }
    try {
        block(http)
    } finally {
        http.close()
        engine.close()
    }
}

private const val origin = "http://127.0.0.1:8080"
private const val accountID = "fixture-owner"
private val token = "a".repeat(43)
private val sessionJSON = """{"account_id":"$accountID","access_token":"$token"}"""
private val original = MealEntry("first", "Гречка", "2026-11-24", "2026-11-24T09:53:07Z", 56, 12600, 7056, 1)
private val updated = original.copy(grams = 28, proteinMg = 3528, revision = 2)
private const val correctionMealId = "0e4694f6-7d0a-40f1-95d5-998c720d631d"
private const val correctionPath = "/v1/meals/$correctionMealId/portion"
private val mealBeforeCorrection = original.copy(id = correctionMealId)
private val mealAfterCorrection = updated.copy(id = correctionMealId)
private val serverPortion = mealBeforeCorrection.copy(grams = 42, proteinMg = 5292, revision = 2)
private val voiceMealCreation = VoiceMealCommand(
    name = "  Йогурт без добавок  ",
    date = "2026-11-23",
    grams = 125,
    transcript = "  Сегодня съел йогурт с черникой 🫐.\n150 граммов.\t ",
    idempotencyKey = "voice-meal-1",
)
private val voiceMealReceipt = MealEntry(
    id = "b7596a36-2b2d-49ef-a645-f52df6d78874",
    name = "Йогурт без добавок",
    date = voiceMealCreation.date,
    recordedAt = "2026-11-25T16:00:00Z",
    grams = voiceMealCreation.grams,
    proteinMgPer100g = null,
    proteinMg = null,
    revision = 1,
)
private val correction = PortionCorrectionCommand(correctionMealId, 28, 1, "correct-portion-1")
private fun conflictBody(meal: MealEntry): String =
    """{"code":"revision_conflict","current":${historyJson.encodeToString(meal)}}"""
