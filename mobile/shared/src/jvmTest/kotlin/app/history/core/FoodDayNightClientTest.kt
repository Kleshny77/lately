package app.history.core

import io.ktor.client.HttpClient
import io.ktor.client.engine.mock.MockEngine
import io.ktor.client.engine.mock.respond
import io.ktor.http.HttpHeaders
import io.ktor.http.HttpMethod
import io.ktor.http.HttpStatusCode
import io.ktor.http.content.TextContent
import io.ktor.http.encodedPath
import kotlinx.coroutines.test.runTest
import kotlinx.io.IOException
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.jsonObject
import java.nio.file.Files
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertIs
import kotlin.test.assertNull
import kotlin.test.assertTrue

class FoodDayNightClientTest {
    @Test
    fun rereadsBothFoodDaysAfterConfirmationCorrectionAndWithdrawal() = runTest {
        val onset = FoodDayNightInterval("2026-12-03T23:00:00Z", "2026-12-04T04:00:00Z", "Europe/Moscow")
        val laterWake = onset.copy(wakesAt = "2026-12-04T05:00:00Z")
        val revisions = listOf(null, onset, laterWake, null)
        var revision = 0
        val readDates = mutableListOf<String>()
        val engine = MockEngine { request ->
            assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
            when (request.url.encodedPath) {
                path -> {
                    if (request.method == HttpMethod.Put) {
                        assertEquals(writeBody(revision.toLong(), revisions[revision + 1]),
                            historyJson.decodeFromString<FoodDayNightRequest>((request.body as TextContent).text))
                        revision++
                    } else {
                        assertEquals(HttpMethod.Get, request.method)
                    }
                    respond(readBody(revision.toLong(), revisions[revision]))
                }
                "/v1/nutrition/food-days/$previousDate/overview",
                "/v1/nutrition/food-days/$date/overview" -> {
                    assertEquals(HttpMethod.Get, request.method)
                    assertEquals("no-cache, no-store", request.headers[HttpHeaders.CacheControl])
                    val requested = request.url.encodedPath.split('/')[4]
                    readDates += requested
                    respond(historyJson.encodeToString(overview(requested, revision)))
                }
                else -> error("Unexpected path")
            }
        }
        withClient(engine) { client, vault ->
            vault.signIn()
            var snapshot = assertIs<FoodDayNightReadResult.Loaded>(client.loadFoodDayNight(date)).snapshot
            val totals = listOf(null to 9000L, 2000L to 7000L, 5000L to 4000L, null to 9000L)
            for ((step, expected) in totals.withIndex()) {
                val previous = assertIs<FoodDayOverviewResult.Loaded>(client.loadFoodDayOverview(previousDate)).overview
                val current = assertIs<FoodDayOverviewResult.Loaded>(client.loadFoodDayOverview(date)).overview
                assertEquals(expected, previous.summary.knownProteinMg to current.summary.knownProteinMg)
                assertEquals(expected.first?.let { AmountRange(it, it) }, previous.summary.totalProteinMg)
                assertEquals(AmountRange(expected.second, expected.second), current.summary.totalProteinMg)
                val ids = listOf(firstMeal.id, middleMeal.id, undatedMeal.id)
                val moves = listOf(0, 1, 2, 0)[step]
                assertEquals(ids.take(moves), previous.meals.map { it.id })
                assertEquals(ids.drop(moves), current.meals.map { it.id })
                assertTrue(previous.meals.all { it.basis == FoodDayMealBasis.CONFIRMED_WAKE && it.recordedDate == date })
                assertTrue(current.meals.all { it.basis == FoodDayMealBasis.RECORDED_DATE && it.recordedDate == date })
                assertNull(current.meals.last().consumedAt)
                if (step < totals.lastIndex) {
                    val command = assertIs<FoodDayNightPreparationResult.Ready>(
                        client.prepareFoodDayNight(snapshot, revisions[step + 1]),
                    ).command
                    snapshot = assertIs<FoodDayNightWriteResult.Accepted>(client.sendFoodDayNight(command)).snapshot
                }
            }
            assertEquals(listOf(previousDate, date, previousDate, date, previousDate, date, previousDate, date), readDates)
        }
    }

    @Test
    fun requiresACurrentSessionAndRejectsAnInvalidOverview() = runTest {
        var reads = 0
        var payload = overview(date, 1)
        var status = HttpStatusCode.OK
        val engine = MockEngine { request ->
            assertEquals(HttpMethod.Get, request.method)
            assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
            reads++
            respond(historyJson.encodeToString(payload), status)
        }
        withClient(engine) { client, vault ->
            assertEquals(FoodDayOverviewResult.AuthRequired, client.loadFoodDayOverview(date))
            vault.signIn()
            assertEquals(FoodDayOverviewResult.Error, client.loadFoodDayOverview("2026-02-31"))
            assertEquals(0, reads)
            val valid = payload
            assertIs<FoodDayOverviewResult.Loaded>(client.loadFoodDayOverview(date))
            payload = valid.copy(summary = valid.summary.copy(date = previousDate))
            assertEquals(FoodDayOverviewResult.Error, client.loadFoodDayOverview(date))
            payload = valid.copy(meals = listOf(valid.meals.first().copy(recordedDate = "2026-11-31"), valid.meals.last()))
            assertEquals(FoodDayOverviewResult.Error, client.loadFoodDayOverview(date))
            payload = valid
            status = HttpStatusCode.ServiceUnavailable
            assertEquals(FoodDayOverviewResult.Offline, client.loadFoodDayOverview(date))
            status = HttpStatusCode.Unauthorized
            assertEquals(FoodDayOverviewResult.AuthRequired, client.loadFoodDayOverview(date))
            assertEquals(5, reads)
        }
    }

    @Test
    fun acceptsFallbackBasesOnlyWithMatchingAccountPreferences() = runTest {
        val current = overview(date, 1)
        val originalTimedMeal = current.meals.first()
        var payload = current.copy(
            meals = listOf(originalTimedMeal.copy(basis = FoodDayMealBasis.DEFAULT_BOUNDARY), current.meals.last()),
            preferences = FoodDayPreferences(timeZone = "Europe/Moscow"),
        )
        val engine = MockEngine { respond(historyJson.encodeToString(payload)) }
        withClient(engine) { client, vault ->
            vault.signIn()
            val loaded = assertIs<FoodDayOverviewResult.Loaded>(client.loadFoodDayOverview(date)).overview
            assertEquals(payload, loaded)
            payload = payload.copy(
                meals = listOf(originalTimedMeal.copy(basis = FoodDayMealBasis.CONFIGURED_BEDTIME), current.meals.last()),
                preferences = FoodDayPreferences(timeZone = "Europe/Moscow", bedtime = "04:00"),
            )
            assertEquals(payload, assertIs<FoodDayOverviewResult.Loaded>(client.loadFoodDayOverview(date)).overview)
            payload = payload.copy(preferences = FoodDayPreferences(timeZone = "Europe/Moscow"))
            assertEquals(FoodDayOverviewResult.Error, client.loadFoodDayOverview(date))
            payload = payload.copy(preferences = FoodDayPreferences(timeZone = "Europe/Moscow", bedtime = "24:00"))
            assertEquals(FoodDayOverviewResult.Error, client.loadFoodDayOverview(date))
        }
    }

    @Test
    fun confirmsCorrectsAndWithdrawsWithExplicitNulls() = runTest {
        var storedRevision = 0L
        var storedInterval: FoodDayNightInterval? = null
        val requests = mutableListOf<FoodDayNightRequest>()
        val engine = MockEngine { request ->
            assertEquals(path, request.url.encodedPath)
            assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
            if (request.method == HttpMethod.Put) {
                val payload = (request.body as TextContent).text
                val fields = historyJson.parseToJsonElement(payload).jsonObject
                assertEquals(setOf("revision", "starts_at", "wakes_at", "time_zone"), fields.keys)
                if (storedRevision == 2L) {
                    for (field in listOf("starts_at", "wakes_at", "time_zone")) {
                        assertEquals(JsonNull, fields[field])
                    }
                }
                val body = historyJson.decodeFromString<FoodDayNightRequest>(payload)
                requests += body
                assertEquals(storedRevision, body.revision)
                storedInterval = when (storedRevision) {
                    0L -> first
                    1L -> corrected
                    else -> null
                }
                storedRevision++
                assertEquals(writeBody(body.revision, storedInterval), body)
            } else {
                assertEquals(HttpMethod.Get, request.method)
            }
            respond(readBody(storedRevision, storedInterval))
        }
        withClient(engine) { client, vault ->
            vault.signIn()
            val initial = assertIs<FoodDayNightReadResult.Loaded>(client.loadFoodDayNight(date)).snapshot
            assertEquals(date, initial.date)
            assertEquals(0L, initial.revision)
            assertNull(initial.interval)

            val device = FoodDayNightInterval("2026-12-04T02:00:00.123456789+03:00", "2026-12-04T07:00:00+03:00", "Europe/Moscow")
            val confirm = assertIs<FoodDayNightPreparationResult.Ready>(client.prepareFoodDayNight(initial, device)).command
            assertTrue(requests.isEmpty())
            val confirmed = assertIs<FoodDayNightWriteResult.Accepted>(client.sendFoodDayNight(confirm)).snapshot
            assertEquals(1L, confirmed.revision)
            assertEquals(first, confirmed.interval)
            assertEquals(first, assertIs<FoodDayNightReadResult.Loaded>(client.loadFoodDayNight(date)).snapshot.interval)

            val correct = assertIs<FoodDayNightPreparationResult.Ready>(client.prepareFoodDayNight(confirmed, corrected)).command
            val correctedSnapshot = assertIs<FoodDayNightWriteResult.Accepted>(client.sendFoodDayNight(correct)).snapshot
            assertEquals(2L, correctedSnapshot.revision)
            assertEquals(corrected, correctedSnapshot.interval)

            val revoke = assertIs<FoodDayNightPreparationResult.Ready>(client.prepareFoodDayNight(correctedSnapshot, null)).command
            val revoked = assertIs<FoodDayNightWriteResult.Accepted>(client.sendFoodDayNight(revoke)).snapshot
            assertEquals(3L, revoked.revision)
            assertNull(revoked.interval)
            assertEquals(listOf(writeBody(0, first), writeBody(1, corrected), writeBody(2, null)), requests)
        }
    }

    @Test
    fun retriesTheSameCommandAfterALostResponseAndLetsTheCallerHandleConflict() = runTest {
        val writes = mutableListOf<String>()
        var reads = 0
        val engine = MockEngine { request ->
            if (request.method == HttpMethod.Get) {
                reads++
                respond(readBody(0, null))
            } else {
                assertEquals(HttpMethod.Put, request.method)
                writes += (request.body as TextContent).text
                when (writes.size) {
                    1 -> throw IOException("The server accepted the command before the response was lost")
                    2 -> respond(readBody(1, first))
                    else -> respond("""{"code":"revision_conflict"}""", HttpStatusCode.Conflict)
                }
            }
        }
        withClient(engine) { client, vault ->
            vault.signIn()
            val initial = assertIs<FoodDayNightReadResult.Loaded>(client.loadFoodDayNight(date)).snapshot
            val command = assertIs<FoodDayNightPreparationResult.Ready>(client.prepareFoodDayNight(initial, first)).command
            assertEquals(FoodDayNightWriteResult.Unconfirmed, client.sendFoodDayNight(command))
            val accepted = assertIs<FoodDayNightWriteResult.Accepted>(client.sendFoodDayNight(command)).snapshot
            assertEquals(1L, accepted.revision)
            assertEquals(first, accepted.interval)
            assertEquals(listOf(writes.first(), writes.first()), writes)

            val stale = assertIs<FoodDayNightPreparationResult.Ready>(client.prepareFoodDayNight(initial, corrected)).command
            assertEquals(FoodDayNightWriteResult.Conflict, client.sendFoodDayNight(stale))
            assertEquals(1, reads)
            assertEquals(3, writes.size)
        }
    }

    @Test
    fun readsAndWritesOnlyWithinTheSnapshotsAccountAndServer() = runTest {
        var requests = 0
        val engine = MockEngine { request ->
            assertEquals(HttpMethod.Get, request.method)
            requests++
            respond(readBody(1, first))
        }
        withClient(engine) { client, vault ->
            assertEquals(FoodDayNightReadResult.AuthRequired, client.loadFoodDayNight(date))
            vault.signIn()
            val initial = assertIs<FoodDayNightReadResult.Loaded>(client.loadFoodDayNight(date)).snapshot
            val command = assertIs<FoodDayNightPreparationResult.Ready>(client.prepareFoodDayNight(initial, null)).command
            vault.signIn(account = "another-account")
            assertEquals(FoodDayNightPreparationResult.StaleCommand, client.prepareFoodDayNight(initial, null))
            assertEquals(FoodDayNightWriteResult.StaleCommand, client.sendFoodDayNight(command))
            vault.signIn(origin = "http://127.0.0.1:8081")
            assertEquals(FoodDayNightPreparationResult.StaleCommand, client.prepareFoodDayNight(initial, null))
            assertEquals(FoodDayNightWriteResult.StaleCommand, client.sendFoodDayNight(command))
            assertEquals(1, requests)
        }
    }

    @Test
    fun rejectsMalformedReadsAndDoesNotConfirmMalformedAcknowledgments() = runTest {
        var body = readBody(1, first)
        var status = HttpStatusCode.OK
        val engine = MockEngine { respond(body, status) }
        withClient(engine) { client, vault ->
            vault.signIn()
            val snapshot = assertIs<FoodDayNightReadResult.Loaded>(client.loadFoodDayNight(date)).snapshot
            val correction = assertIs<FoodDayNightPreparationResult.Ready>(client.prepareFoodDayNight(snapshot, corrected)).command
            val partial = """{"date":"$date","revision":2,"starts_at":"${first.startsAt}","wakes_at":null,"time_zone":null}"""
            val omitted = """{"date":"$date","revision":2,"starts_at":null,"wakes_at":null}"""
            for (invalidResponse in listOf(partial, omitted, readBody(0, first), readBody(2, corrected.copy(wakesAt = "2026-12-04T05:00:00")))) {
                body = invalidResponse
                assertEquals(FoodDayNightReadResult.Error, client.loadFoodDayNight(date))
                assertEquals(FoodDayNightWriteResult.Unconfirmed, client.sendFoodDayNight(correction))
            }
            for (nonMatchingAcknowledgment in listOf(readBody(2, first), readBody(3, corrected), readBody(2, null))) {
                body = nonMatchingAcknowledgment
                assertEquals(FoodDayNightWriteResult.Unconfirmed, client.sendFoodDayNight(correction))
            }
            status = HttpStatusCode.Unauthorized
            assertEquals(FoodDayNightReadResult.AuthRequired, client.loadFoodDayNight(date))
            assertEquals(FoodDayNightWriteResult.AuthRequired, client.sendFoodDayNight(correction))
            status = HttpStatusCode.ServiceUnavailable
            assertEquals(FoodDayNightReadResult.Offline, client.loadFoodDayNight(date))
            status = HttpStatusCode.BadRequest
            assertEquals(FoodDayNightWriteResult.InvalidRequest, client.sendFoodDayNight(correction))
        }
    }

    private suspend fun withClient(engine: MockEngine, block: suspend (HistoryClient, NightTestVault) -> Unit) {
        val directory = Files.createTempDirectory("food-day-night-client-test")
        val http = HttpClient(engine) { configureHistoryHttp() }
        try {
            val vault = NightTestVault()
            block(historyClient(http, directory.resolve("history.sqlite").toString(), vault, allowLocalHttp = true), vault)
        } finally {
            http.close()
            engine.close()
            directory.toFile().deleteRecursively()
        }
    }

    private class NightTestVault : SessionVault {
        private var value: String? = null

        override fun read(): String? = value

        override fun write(value: String): Boolean {
            this.value = value
            return true
        }

        override fun remove(): Boolean {
            value = null
            return true
        }

        fun signIn(account: String = "default-account", origin: String = "http://127.0.0.1:8080") {
            write(historyJson.encodeToString(StoredSession(origin, account, token)))
        }
    }

    private companion object {
        const val date = "2026-12-04"
        const val previousDate = "2026-12-03"
        const val path = "$foodDayNightsPath/$date"
        val token = "n".repeat(43)
        val first = FoodDayNightInterval("2026-12-03T23:00:00.123456Z", "2026-12-04T04:00:00Z", "Europe/Moscow")
        val corrected = first.copy(wakesAt = "2026-12-04T05:00:00Z")
        val firstMeal = food("00000000-0000-4000-8000-000000000001", "Суп", 2000, "2026-12-04T00:00:00Z")
        val middleMeal = food("00000000-0000-4000-8000-000000000002", "Рис", 3000, "2026-12-04T01:30:00Z")
        val undatedMeal = food("00000000-0000-4000-8000-000000000003", "Кефир", 4000, null)

        fun food(id: String, name: String, protein: Long, time: String?) =
            FoodDayMeal(id, name, null, protein, null, date, time, FoodDayMealBasis.RECORDED_DATE)

        fun overview(requested: String, revision: Int): FoodDayOverview {
            val all = listOf(firstMeal, middleMeal, undatedMeal)
            val moved = listOf(0, 1, 2, 0)[revision]
            val meals = if (requested == previousDate) {
                all.take(moved).map { it.copy(basis = FoodDayMealBasis.CONFIRMED_WAKE) }
            } else {
                all.drop(moved)
            }
            val protein = meals.takeIf { it.isNotEmpty() }?.sumOf { checkNotNull(it.proteinMg) }
            return FoodDayOverview(FoodDayOverviewSummary(
                date = requested, mealCount = meals.size.toLong(), mealsWithEnergy = 0, knownEnergyKcal = null,
                mealsWithProtein = meals.size.toLong(), mealsWithEstimatedProtein = 0, knownProteinMg = protein,
                totalProteinMg = protein?.let { AmountRange(it, it) },
            ), meals)
        }

        fun readBody(revision: Long, interval: FoodDayNightInterval?) = historyJson.encodeToString(
            FoodDayNightResponse(date, revision, interval?.startsAt, interval?.wakesAt, interval?.timeZone),
        )

        fun writeBody(revision: Long, interval: FoodDayNightInterval?) =
            FoodDayNightRequest(revision, interval?.startsAt, interval?.wakesAt, interval?.timeZone)
    }
}
