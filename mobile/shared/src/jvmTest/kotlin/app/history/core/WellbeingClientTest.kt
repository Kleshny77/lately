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
import java.nio.file.Files
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertIs
import kotlin.test.assertNull

class WellbeingClientTest {
    @Test
    fun replaysTheExactWriteAndKeepsServerPageOrder() = runTest {
        val writes = mutableListOf<Pair<String, String>>()
        val firstEntry = entryJson(firstId, mood = null, energy = 4)
        val secondEntry = entryJson(secondId, mood = 8, energy = 7)
        val engine = MockEngine { request ->
            assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
            when (request.method) {
                HttpMethod.Put -> {
                    writes += request.url.encodedPath to (request.body as TextContent).text
                    when (writes.size) {
                        1 -> throw IOException("Lost response after saving")
                        2 -> respond(firstEntry)
                        3 -> respond(secondEntry, HttpStatusCode.Created)
                        else -> error("Unexpected repeat")
                    }
                }
                HttpMethod.Get -> {
                    assertEquals(dayPath, request.url.encodedPath)
                    when (request.url.parameters["limit"]) {
                        "20" -> {
                            assertNull(request.url.parameters["after"])
                            respond(pageJson("$firstEntry,$secondEntry"))
                        }
                        "1" -> when (val after = request.url.parameters["after"]) {
                            null -> respond(pageJson(firstEntry, next = firstId))
                            firstId -> respond(pageJson(secondEntry))
                            else -> error("Unexpected cursor $after")
                        }
                        else -> error("Unexpected page size")
                    }
                }
                else -> error("Unexpected HTTP method")
            }
        }
        withClient(engine) { client, _ ->
            val first = assertIs<WellbeingEntryPreparationResult.Ready>(
                client.prepareWellbeingEntry(date, firstId.uppercase(), mood = null, energy = 4),
            ).command
            assertEquals(WellbeingEntryWriteResult.Unconfirmed, client.sendWellbeingEntry(first))
            val savedFirst = WellbeingEntry(firstId, mood = null, energy = 4)
            assertEquals(WellbeingEntryWriteResult.Accepted(savedFirst), client.sendWellbeingEntry(first))
            val second = assertIs<WellbeingEntryPreparationResult.Ready>(
                client.prepareWellbeingEntry(date, secondId, mood = 8, energy = 7),
            ).command
            val savedSecond = WellbeingEntry(secondId, mood = 8, energy = 7)
            assertEquals(WellbeingEntryWriteResult.Accepted(savedSecond), client.sendWellbeingEntry(second))

            val firstPage = assertIs<WellbeingDayResult.Loaded>(client.wellbeingDay(date, limit = 1)).page
            assertEquals(WellbeingDayPage(date, listOf(savedFirst), firstId), firstPage)
            val lastPage = assertIs<WellbeingDayResult.Loaded>(
                client.wellbeingDay(date, after = firstPage.nextAfter, limit = 1),
            ).page
            assertEquals(WellbeingDayPage(date, listOf(savedSecond), null), lastPage)
            val fullDay = assertIs<WellbeingDayResult.Loaded>(client.wellbeingDay(date)).page
            assertEquals(listOf(savedFirst, savedSecond), fullDay.entries)
        }
        assertEquals(
            listOf(
                "$dayPath/entries/$firstId" to """{"mood":null,"energy":4}""",
                "$dayPath/entries/$firstId" to """{"mood":null,"energy":4}""",
                "$dayPath/entries/$secondId" to """{"mood":8,"energy":7}""",
            ),
            writes,
        )
    }

    @Test
    fun checksRatingsAndSessionBeforeSendingAndDistinguishesServerRejections() = runTest {
        var requests = 0
        var status = HttpStatusCode.BadRequest
        var body = ""
        val engine = MockEngine {
            requests++
            respond(body, status)
        }
        withClient(engine) { client, vault ->
            assertEquals(WellbeingDayResult.InvalidRequest, client.wellbeingDay("2025-02-29"))
            assertEquals(WellbeingDayResult.InvalidRequest, client.wellbeingDay(date, after = "invalid"))
            assertEquals(WellbeingDayResult.InvalidRequest, client.wellbeingDay(date, limit = 101))
            for ((mood, energy) in listOf(null to null, 0 to 4, 9 to 11)) {
                assertEquals(
                    WellbeingEntryPreparationResult.InvalidRequest,
                    client.prepareWellbeingEntry(date, firstId, mood, energy),
                )
            }
            val prepared = assertIs<WellbeingEntryPreparationResult.Ready>(
                client.prepareWellbeingEntry(date, firstId, mood = 1, energy = 10),
            ).command
            vault.setSession(account = "other-owner")
            assertEquals(WellbeingEntryWriteResult.StaleCommand, client.sendWellbeingEntry(prepared))
            vault.setSession(origin = "http://127.0.0.1:8081")
            assertEquals(WellbeingEntryWriteResult.StaleCommand, client.sendWellbeingEntry(prepared))
            vault.remove()
            assertEquals(WellbeingEntryWriteResult.AuthRequired, client.sendWellbeingEntry(prepared))
            assertEquals(WellbeingDayResult.AuthRequired, client.wellbeingDay(date))
            assertEquals(0, requests)

            vault.setSession()
            assertEquals(WellbeingDayResult.InvalidRequest, client.wellbeingDay(date))
            assertEquals(WellbeingEntryWriteResult.InvalidRequest, client.sendWellbeingEntry(prepared))
            status = HttpStatusCode.Unauthorized
            assertEquals(WellbeingDayResult.AuthRequired, client.wellbeingDay(date))
            assertEquals(WellbeingEntryWriteResult.AuthRequired, client.sendWellbeingEntry(prepared))
            status = HttpStatusCode.Conflict
            body = """{"code":"wellbeing_entry_id_reused"}"""
            assertEquals(WellbeingEntryWriteResult.IdReused, client.sendWellbeingEntry(prepared))
            body = """{"code":"other_conflict"}"""
            assertEquals(WellbeingEntryWriteResult.Unconfirmed, client.sendWellbeingEntry(prepared))
            status = HttpStatusCode.InternalServerError
            assertEquals(WellbeingEntryWriteResult.Unconfirmed, client.sendWellbeingEntry(prepared))
        }
    }

    @Test
    fun rejectsMalformedReceiptsAndPages() = runTest {
        val firstEntry = entryJson(firstId, mood = null, energy = 4)
        val secondEntry = entryJson(secondId, mood = 8, energy = 7)
        val missingMood = """{"id":"$firstId","energy":4}"""
        val quotedRating = """{"id":"$firstId","mood":null,"energy":"4"}"""
        var body = ""
        val engine = MockEngine { respond(body) }
        withClient(engine) { client, _ ->
            val prepared = assertIs<WellbeingEntryPreparationResult.Ready>(
                client.prepareWellbeingEntry(date, firstId, mood = null, energy = 4),
            ).command
            val badReceipts = listOf(
                entryJson(secondId, mood = null, energy = 4),
                entryJson(firstId, mood = 8, energy = 4),
                entryJson(firstId, mood = null, energy = 5),
                missingMood,
                quotedRating,
                "{",
            )
            for (receipt in badReceipts) {
                body = receipt
                assertEquals(WellbeingEntryWriteResult.Unconfirmed, client.sendWellbeingEntry(prepared), body)
            }

            val badPages = listOf(
                """{"date":"2026-12-01","entries":[],"next_after":null}""",
                """{"date":"$date","entries":[]}""",
                pageJson("$firstEntry,$firstEntry"),
                pageJson(secondEntry),
                pageJson(entryJson(firstId, mood = null, energy = 11)),
                pageJson(entryJson(firstId, mood = null, energy = null)),
                pageJson(missingMood),
                pageJson(quotedRating),
                pageJson(firstEntry, next = firstId),
            )
            body = pageJson("$firstEntry,$secondEntry")
            assertEquals(WellbeingDayResult.Error, client.wellbeingDay(date, limit = 1))
            body = pageJson("$firstEntry,$secondEntry", next = firstId)
            assertEquals(WellbeingDayResult.Error, client.wellbeingDay(date, limit = 2))
            for (page in badPages) {
                body = page
                assertEquals(WellbeingDayResult.Error, client.wellbeingDay(date, after = secondId, limit = 2), body)
            }
        }
    }

    private suspend fun withClient(
        engine: MockEngine,
        block: suspend (HistoryClient, WellbeingTestVault) -> Unit,
    ) {
        val directory = Files.createTempDirectory("wellbeing-client-test")
        val http = HttpClient(engine) { configureHistoryHttp() }
        val vault = WellbeingTestVault().apply { setSession() }
        try {
            block(historyClient(http, directory.resolve("history.sqlite").toString(), vault, allowLocalHttp = true), vault)
        } finally {
            http.close()
            engine.close()
            directory.toFile().deleteRecursively()
        }
    }

    private fun entryJson(id: String, mood: Int?, energy: Int?): String =
        """{"id":"$id","mood":$mood,"energy":$energy}"""

    private fun pageJson(entries: String, next: String? = null): String {
        val nextAfter = next?.let { "\"$it\"" }
        return """{"date":"$date","entries":[$entries],"next_after":$nextAfter}"""
    }

    private class WellbeingTestVault : SessionVault {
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

        fun setSession(origin: String = "http://127.0.0.1:8080", account: String = "fixture-owner") {
            write(historyJson.encodeToString(StoredSession(origin, account, token)))
        }
    }

    private companion object {
        const val date = "2024-02-29"
        const val dayPath = "/v1/wellbeing/days/$date"
        const val firstId = "f2345678-90ab-4cde-8f01-2468ace02468"
        const val secondId = "12345678-90ab-4cde-8f01-2468ace02468"
        val token = "a".repeat(43)
    }
}
