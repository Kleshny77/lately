package app.history.android

import android.os.SystemClock
import androidx.compose.ui.test.ComposeTimeoutException
import androidx.compose.ui.test.assertCountEquals
import androidx.compose.ui.test.assertIsDisplayed
import androidx.compose.ui.test.assertTextContains
import androidx.compose.ui.test.assertTextEquals
import androidx.compose.ui.test.hasTestTag
import androidx.compose.ui.test.junit4.createAndroidComposeRule
import androidx.compose.ui.test.onAllNodesWithTag
import androidx.compose.ui.test.onNodeWithTag
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performScrollTo
import androidx.compose.ui.test.performScrollToNode
import androidx.compose.ui.test.performTextClearance
import androidx.compose.ui.test.performTextInput
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import java.net.HttpURLConnection
import java.net.Proxy
import java.net.URL
import org.json.JSONObject
import org.junit.Assume.assumeTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class LiveDemoDiaryTest {
    @get:Rule
    val compose = createAndroidComposeRule<MainActivity>()

    @Test
    fun opensDiaryPagesAndSignsOutDuringLoading() {
        val args = InstrumentationRegistry.getArguments()
        val suppliedOrigin = args.getString("diary_origin")
        assumeTrue("Live demo requires diary_origin", suppliedOrigin != null)
        val origin = checkNotNull(suppliedOrigin)
        val port = Regex("""http://10\.0\.2\.2:([1-9][0-9]{0,4})""")
            .matchEntire(origin)?.groupValues?.get(1)?.toIntOrNull()
        check(port != null && port in 1..65535) { "Invalid diary demo address" }
        val credential = args.getString("diary_credential").orEmpty()
        check(Regex("[A-Za-z0-9_-]{24,128}").matches(credential)) { "Missing or invalid diary demo key" }

        signIn(origin, credential)
        val newest = "diary_day_2024-03-04"
        val untitled = "diary_day_2024-03-02"
        val older = "diary_day_2024-02-29"
        await("The first diary page did not load") { hasTag(newest) && hasTag(untitled) }
        compose.onNodeWithTag(newest).assertTextContains("День в музее")
        compose.onNodeWithTag(untitled).assertTextEquals("2024-03-02")
        compose.onNodeWithTag(older).assertDoesNotExist()

        compose.onNodeWithTag(newest).performClick()
        val museumID = "30000000-0000-4000-8000-000000000001"
        val walkID = "30000000-0000-4000-8000-000000000002"
        val eveningID = "30000000-0000-4000-8000-000000000005"
        await("The selected diary day did not load") { hasTag("diary_transcript_$museumID") }
        compose.onNodeWithTag("diary_detail_date").assertTextEquals("2024-03-04")
        compose.onNodeWithTag("diary_detail_title").assertTextEquals("День в музее")
        val detail = compose.onNodeWithTag("diary_detail")
        compose.onNodeWithTag("diary_transcript_$museumID").assertTextEquals("Вымышленная запись о музее")
        compose.onNodeWithTag("diary_event_${museumID}_0").assertTextEquals("Поездка в музей")
        compose.onNodeWithTag("diary_event_${museumID}_1").assertTextEquals("Поездка в музей")
        detail.performScrollToNode(hasTestTag("diary_event_${walkID}_0"))
        compose.onNodeWithTag("diary_transcript_$walkID").assertTextEquals("Вторая запись о прогулке")
        compose.onNodeWithTag("diary_event_${walkID}_0").assertTextEquals("Прогулка у реки")
        compose.onNodeWithTag("diary_transcript_$eveningID").assertDoesNotExist()
        detail.performScrollToNode(hasTestTag("diary_more_entries"))
        compose.onNodeWithTag("diary_more_entries").performClick()
        await("The second entry page did not load") { hasTag("diary_transcript_$eveningID") }
        detail.performScrollToNode(hasTestTag("diary_event_${eveningID}_0"))
        compose.onNodeWithTag("diary_transcript_$eveningID").assertTextEquals("Вечерняя запись о встрече")
        compose.onNodeWithTag("diary_event_${eveningID}_0").assertTextEquals("Встретился с командой")
        compose.onNodeWithTag("diary_more_entries").assertDoesNotExist()

        compose.onNodeWithTag("diary_back").performClick()
        await("The day list did not reopen") { hasTag("diary_more_days") }
        compose.onNodeWithTag("diary_more_days").performClick()
        await("The older day did not load") { hasTag(older) }
        compose.onNodeWithTag(older).assertTextContains("Ужин с друзьями")
        for (tag in listOf(newest, untitled, older)) compose.onAllNodesWithTag(tag).assertCountEquals(1)
        compose.onNodeWithTag("diary_more_days").assertDoesNotExist()

        compose.onNodeWithTag("diary_back").performClick()
        await("The diary entry did not reopen from history") { hasTag("diary_open") }
        compose.onNodeWithTag("diary_open").performClick()
        await("The fresh diary page did not load") { hasTag("diary_more_days") }
        compose.onNodeWithTag(older).assertDoesNotExist()
        compose.onNodeWithTag("diary_more_days").performClick()
        await("The diary did not show loading") { hasTag("diary_loading") }
        awaitRelay(origin, "waiting")
        try {
            compose.onNodeWithTag("diary_sign_out").performClick()
            await("Diary content stayed visible during logout", timeout = 3_000) {
                !hasTag("diary_list") && !hasTag(newest) && !hasTag("diary_detail")
            }
            check(!relayStatus(origin).getBoolean("completed")) { "The relay answered before the logout check" }
        } finally {
            withRelay(origin, "release", "POST") { connection ->
                check(connection.responseCode == 204) { "Could not release the held diary page" }
            }
        }
        awaitRelay(origin, "completed")
        await("Logout did not return to sign-in") { hasTag("sign_in") }
        for (tag in listOf(newest, untitled, older, "diary_detail", "diary_open")) {
            compose.onNodeWithTag(tag).assertDoesNotExist()
        }
    }

    private fun signIn(origin: String, credential: String) {
        await("Fresh sign-in form did not open") { hasTag("sign_in") }
        // Compose text diagnostics can include the entered value.
        runCatching {
            for ((tag, value) in listOf("server_address" to origin, "credential" to credential)) {
                val field = compose.onNodeWithTag(tag)
                field.performClick()
                field.performTextClearance()
                field.performTextInput(value)
            }
            compose.onNodeWithTag("sign_in").performScrollTo().performClick()
        }.getOrElse { throw AssertionError("Could not submit the diary demo key") }
        await("The diary entry did not appear after sign-in") { hasTag("diary_open") }
        compose.onNodeWithTag("diary_open").assertIsDisplayed().performClick()
    }

    private fun await(failure: String, timeout: Long = 15_000, ready: () -> Boolean) {
        try {
            compose.waitUntil(timeoutMillis = timeout, condition = ready)
        } catch (_: ComposeTimeoutException) {
            throw AssertionError(failure)
        }
    }

    private fun hasTag(tag: String): Boolean =
        compose.onAllNodesWithTag(tag).fetchSemanticsNodes().isNotEmpty()

    private fun awaitRelay(origin: String, field: String) {
        val deadline = SystemClock.elapsedRealtime() + 8_000
        do {
            if (relayStatus(origin).getBoolean(field)) return
            SystemClock.sleep(100)
        } while (SystemClock.elapsedRealtime() < deadline)
        throw AssertionError("The diary relay did not report $field")
    }

    private fun relayStatus(origin: String): JSONObject = withRelay(origin, "status", "GET") { connection ->
        check(connection.responseCode == 200) { "Could not read diary relay status" }
        JSONObject(connection.inputStream.bufferedReader().use { it.readText() })
    }

    private fun <T> withRelay(
        origin: String,
        action: String,
        method: String,
        read: (HttpURLConnection) -> T,
    ): T {
        val connection = URL("$origin/__diary_smoke/$action").openConnection(Proxy.NO_PROXY) as HttpURLConnection
        connection.requestMethod = method
        connection.instanceFollowRedirects = false
        connection.connectTimeout = 2_000
        connection.readTimeout = 2_000
        try {
            return read(connection)
        } finally {
            connection.disconnect()
        }
    }
}
