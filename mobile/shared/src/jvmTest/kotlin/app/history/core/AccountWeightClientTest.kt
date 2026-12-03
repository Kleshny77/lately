package app.history.core

import io.ktor.client.HttpClient
import io.ktor.client.engine.mock.MockEngine
import io.ktor.client.engine.mock.respond
import io.ktor.http.HttpHeaders
import io.ktor.http.HttpMethod
import io.ktor.http.HttpStatusCode
import io.ktor.http.encodedPath
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.test.runTest
import java.nio.file.Files
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertTrue

class AccountWeightClientTest {
    @Test
    fun readsLatestWithTheActiveSessionAndDoesNotReuseAnotherAccountsWeight() = runTest {
        val requests = mutableListOf<String>()
        val engine = MockEngine { request ->
            assertEquals(HttpMethod.Get, request.method)
            assertEquals("/v1/health/weight", request.url.encodedPath)
            assertEquals(setOf("limit"), request.url.parameters.names())
            assertEquals("1", request.url.parameters["limit"])
            val authorization = checkNotNull(request.headers[HttpHeaders.Authorization])
            requests += authorization
            when (authorization) {
                "Bearer $firstToken" -> respond(
                    """{"sync":{"enabled":false},"latest":{"kilograms":73.47,"measured_at":"2026-02-14T00:26:00.123456+03:00"},"measurements":[{"kilograms":99.87}],"has_more":true}""",
                )
                "Bearer $secondToken" -> respond("""{"latest":null}""")
                else -> error("Unexpected session")
            }
        }
        withClient(engine) { client, vault ->
            assertEquals(AccountWeightResult.AuthRequired, client.latestAccountWeight())
            assertTrue(requests.isEmpty())
            vault.signIn("first-owner", firstToken)
            assertEquals(
                AccountWeightResult.Loaded(AccountWeightMeasurement(73.47, 1_771_017_960_123)),
                client.latestAccountWeight(),
            )
            vault.signIn("second-owner", secondToken)
            assertEquals(AccountWeightResult.Loaded(null), client.latestAccountWeight())
            assertEquals(listOf("Bearer $firstToken", "Bearer $secondToken"), requests)
        }
    }

    @Test
    fun distinguishesEmptyWeightFromUnauthorizedUnavailableAndMalformedReplies() = runTest {
        var status = HttpStatusCode.OK
        var body = ""
        val engine = MockEngine { respond(body, status) }
        withClient(engine) { client, vault ->
            vault.signIn("first-owner", firstToken)
            val invalidResponses = listOf(
                """{"measurements":[]}""",
                """{"latest":{"kilograms":0,"measured_at":"2026-02-13T21:26:00Z"}}""",
                """{"latest":{"kilograms":"73.47","measured_at":"2026-02-13T21:26:00Z"}}""",
                """{"latest":{"kilograms":73.47,"measured_at":"2026-02-30T21:26:00Z"}}""",
                """{"latest":{"kilograms":73.47,"measured_at":"2026-02-13T21:26:00"}}""",
            )
            for (invalidResponse in invalidResponses) {
                body = invalidResponse
                assertEquals(AccountWeightResult.Error, client.latestAccountWeight(), body)
            }
            status = HttpStatusCode.Unauthorized
            assertEquals(AccountWeightResult.AuthRequired, client.latestAccountWeight())
            status = HttpStatusCode.ServiceUnavailable
            assertEquals(AccountWeightResult.Offline, client.latestAccountWeight())
            status = HttpStatusCode.OK
            body = """{"latest":null}"""
            assertEquals(AccountWeightResult.Loaded(null), client.latestAccountWeight())
        }
    }

    @Test
    fun cancellationReleasesTheClientForTheNextRead() = runTest {
        val started = CompletableDeferred<Unit>()
        var firstRequest = true
        val engine = MockEngine {
            if (firstRequest) {
                firstRequest = false
                started.complete(Unit)
                awaitCancellation()
            }
            respond("""{"latest":null}""")
        }
        withClient(engine) { client, vault ->
            vault.signIn("first-owner", firstToken)
            val reading = async { client.latestAccountWeight() }
            started.await()
            reading.cancelAndJoin()
            assertTrue(reading.isCancelled)
            assertEquals(AccountWeightResult.Loaded(null), client.latestAccountWeight())
        }
    }

    private suspend fun withClient(engine: MockEngine, block: suspend (HistoryClient, WeightTestVault) -> Unit) {
        val directory = Files.createTempDirectory("account-weight-client-test")
        val http = HttpClient(engine) { configureHistoryHttp() }
        val vault = WeightTestVault()
        try {
            block(historyClient(http, directory.resolve("history.sqlite").toString(), vault, allowLocalHttp = true), vault)
        } finally {
            http.close()
            engine.close()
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

        fun signIn(accountID: String, token: String) {
            write(historyJson.encodeToString(StoredSession("http://127.0.0.1:8080", accountID, token)))
        }
    }

    private companion object {
        val firstToken = "a".repeat(43)
        val secondToken = "b".repeat(43)
    }
}
