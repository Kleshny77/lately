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
import kotlinx.serialization.json.jsonObject
import java.nio.file.Files
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNotNull
import kotlin.test.assertNull

class WeightSyncClientTest {
    @Test
    fun usesTheExistingSessionAndReplaysTheExactBatch() = runTest {
        val writes = mutableListOf<String>()
        val batch = mutableListOf<String>()
        val engine = MockEngine { request ->
            assertEquals("Bearer $token", request.headers[HttpHeaders.Authorization])
            when (request.url.encodedPath) {
                weightPath -> if (request.method == HttpMethod.Get) {
                    assertEquals("1", request.url.parameters["limit"])
                    respond("""{"sync":${state(0, enabled = false, source = null)},"measurements":[]}""")
                } else {
                    assertEquals(HttpMethod.Put, request.method)
                    batch += (request.body as TextContent).text
                    if (batch.size == 1) throw IOException("The connection dropped after the server committed")
                    respond(state(2, last = measuredAt))
                }
                settingsPath -> {
                    assertEquals(HttpMethod.Put, request.method)
                    writes += (request.body as TextContent).text
                    respond(if (writes.size == 1) state(1) else state(3, enabled = false, last = measuredAt))
                }
                else -> error("Unexpected weight route")
            }
        }
        withClient(engine) { client, _ ->
            val scope = assertNotNull(client.weightSyncScope())
            assertEquals(WeightSyncScope(origin, "fixture-owner"), scope)
            assertEquals(AccountWeightSyncState(false, null, 0, null), client.readWeightSync(scope).state)
            assertEquals(
                AccountWeightSyncState(true, source, 1, null),
                client.setWeightSync(scope, source.uppercase(), enabled = true, baseRevision = 0).state,
            )
            val changes = listOf(AccountWeightSample(sample.uppercase(), measuredAt, 73.2))
            val first = client.applyWeightSync(scope, source, 1, changes, listOf(deleted))
            assertEquals(WeightSyncResult(WeightSyncStatus.OFFLINE), first)
            val replay = client.applyWeightSync(scope, source, 1, changes, listOf(deleted))
            assertEquals(
                WeightSyncResult(WeightSyncStatus.READY, AccountWeightSyncState(true, source, 2, measuredAt)),
                replay,
            )
            assertEquals(
                AccountWeightSyncState(false, source, 3, measuredAt),
                client.setWeightSync(scope, null, enabled = false, baseRevision = 2).state,
            )
        }

        assertEquals(2, batch.size)
        assertEquals(batch[0], batch[1])
        assertJsonEquals(
            """
                {
                  "source_id":"$source",
                  "base_revision":1,
                  "upserts":[{"id":"$sample","measured_at":"$measuredAt","kilograms":73.2}],
                  "deletes":["$deleted"]
                }
            """.trimIndent(),
            batch[0],
        )
        assertJsonEquals("""{"source_id":"$source","base_revision":0,"enabled":true}""", writes[0])
        assertJsonEquals("""{"base_revision":2,"enabled":false}""", writes[1])
    }

    @Test
    fun rejectsAnotherAccountOrServerBeforeSendingAndValidatesChanges() = runTest {
        var requests = 0
        val engine = MockEngine {
            requests++
            respond("{}")
        }
        withClient(engine) { client, vault ->
            val original = assertNotNull(client.weightSyncScope())
            val upserts = listOf(AccountWeightSample(sample, measuredAt, 73.2))
            val otherScopes = listOf(origin to "other-owner", "http://127.0.0.1:8081" to "fixture-owner")
            for ((endpoint, account) in otherScopes) {
                vault.setSession(endpoint, account)
                assertEquals(WeightSyncStatus.STALE_SCOPE, client.readWeightSync(original).status)
                assertEquals(WeightSyncStatus.STALE_SCOPE, client.setWeightSync(original, null, false, 1).status)
                assertEquals(
                    WeightSyncStatus.STALE_SCOPE,
                    client.applyWeightSync(original, source, 1, upserts, emptyList()).status,
                )
            }

            vault.remove()
            assertNull(client.weightSyncScope())
            assertEquals(
                WeightSyncStatus.AUTH_REQUIRED,
                client.applyWeightSync(original, source, 1, upserts, emptyList()).status,
            )
            vault.setSession()
            assertEquals(WeightSyncStatus.INVALID_REQUEST, client.setWeightSync(original, null, true, 0).status)
            assertEquals(WeightSyncStatus.INVALID_REQUEST, client.setWeightSync(original, source, false, 0).status)
            assertEquals(
                WeightSyncStatus.INVALID_REQUEST,
                client.setWeightSync(original, null, false, Long.MAX_VALUE).status,
            )
            assertEquals(
                WeightSyncStatus.INVALID_REQUEST,
                client.applyWeightSync(original, source, 1, upserts, listOf(sample)).status,
            )
            val invalidSamples = listOf(
                AccountWeightSample("invalid", measuredAt, 73.2),
                AccountWeightSample(sample, "2024-02-31T12:00:00Z", 73.2),
                AccountWeightSample(sample, measuredAt, Double.NaN),
                AccountWeightSample(sample, measuredAt, 0.0),
            )
            for (measurement in invalidSamples) {
                assertEquals(
                    WeightSyncStatus.INVALID_REQUEST,
                    client.applyWeightSync(original, source, 1, listOf(measurement), emptyList()).status,
                )
            }
            assertEquals(0, requests)
        }
    }

    @Test
    fun requiresAnExactAcknowledgmentAndPropagatesConflictsWithoutRebasing() = runTest {
        var status = HttpStatusCode.OK
        var body = ""
        var requests = 0
        val engine = MockEngine {
            requests++
            respond(body, status)
        }
        withClient(engine) { client, _ ->
            val scope = assertNotNull(client.weightSyncScope())
            val changes = listOf(AccountWeightSample(sample, measuredAt, 73.2))
            for (response in listOf(
                state(1, last = measuredAt),
                state(3, last = measuredAt),
                state(2, enabled = false, last = measuredAt),
                state(2, source = sample, last = measuredAt),
                state(2),
                state(2, last = "2024-02-31T12:00:00Z"),
                state(2, source = "unknown", last = measuredAt),
                """{"enabled":true,"source_id":"$source","revision":2}""",
            )) {
                body = response
                assertEquals(
                    WeightSyncResult(WeightSyncStatus.ERROR),
                    client.applyWeightSync(scope, source, 1, changes, emptyList()),
                )
            }
            body = """{"sync":${state(0)}}"""
            assertEquals(WeightSyncResult(WeightSyncStatus.ERROR), client.readWeightSync(scope))

            for ((httpStatus, result) in listOf(
                HttpStatusCode.Unauthorized to WeightSyncStatus.AUTH_REQUIRED,
                HttpStatusCode.NotFound to WeightSyncStatus.UNAVAILABLE,
                HttpStatusCode.Conflict to WeightSyncStatus.CONFLICT,
                HttpStatusCode.BadRequest to WeightSyncStatus.INVALID_REQUEST,
                HttpStatusCode.ServiceUnavailable to WeightSyncStatus.OFFLINE,
            )) {
                status = httpStatus
                val before = requests
                assertEquals(WeightSyncResult(result), client.applyWeightSync(scope, source, 1, changes, emptyList()))
                assertEquals(before + 1, requests)
            }
        }
    }

    private suspend fun withClient(
        engine: MockEngine,
        block: suspend (HistoryClient, WeightTestVault) -> Unit,
    ) {
        val directory = Files.createTempDirectory("lately-weight-client-test")
        val http = HttpClient(engine) { configureHistoryHttp() }
        try {
            val vault = WeightTestVault().also { it.setSession() }
            val client = historyClient(http, directory.resolve("history.sqlite").toString(), vault, allowLocalHttp = true)
            block(client, vault)
        } finally {
            http.close()
            directory.toFile().deleteRecursively()
        }
    }

    private class WeightTestVault : SessionVault {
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

        fun setSession(endpoint: String = origin, account: String = "fixture-owner") {
            write(historyJson.encodeToString(StoredSession(endpoint, account, token)))
        }
    }

    private companion object {
        const val origin = "http://127.0.0.1:8080"
        const val weightPath = "/v1/health/weight"
        const val settingsPath = "/v1/health/weight-sync"
        const val source = "d2345678-90ab-4cde-8f01-2468ace02468"
        const val sample = "f2345678-90ab-4cde-8f01-2468ace02468"
        const val deleted = "a2345678-90ab-4cde-8f01-2468ace02468"
        const val measuredAt = "2026-12-01T10:00:00.123Z"
        val token = "a".repeat(43)

        fun state(revision: Long, enabled: Boolean = true, source: String? = this.source, last: String? = null): String {
            val sourceJSON = source?.let { "\"$it\"" }
            val lastJSON = last?.let { "\"$it\"" }
            return """{"enabled":$enabled,"source_id":$sourceJSON,"revision":$revision,"last_synced_at":$lastJSON}"""
        }

        fun assertJsonEquals(expected: String, actual: String) {
            assertEquals(
                historyJson.parseToJsonElement(expected).jsonObject,
                historyJson.parseToJsonElement(actual).jsonObject,
            )
        }
    }
}
