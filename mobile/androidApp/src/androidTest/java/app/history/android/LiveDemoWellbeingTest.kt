package app.history.android

import android.content.Intent
import android.os.SystemClock
import androidx.compose.ui.test.ComposeTimeoutException
import androidx.compose.ui.test.assertIsEnabled
import androidx.compose.ui.test.assertIsNotEnabled
import androidx.compose.ui.test.assertTextEquals
import androidx.compose.ui.test.hasTestTag
import androidx.compose.ui.test.junit4.createEmptyComposeRule
import androidx.compose.ui.test.onAllNodesWithTag
import androidx.compose.ui.test.onNodeWithTag
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performScrollTo
import androidx.compose.ui.test.performScrollToNode
import androidx.compose.ui.test.performTextClearance
import androidx.compose.ui.test.performTextInput
import androidx.test.core.app.ActivityScenario
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import java.net.HttpURLConnection
import java.net.Proxy
import java.net.URL
import org.json.JSONObject
import org.junit.Assert.assertTrue
import org.junit.Assume.assumeTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class LiveDemoWellbeingTest {
    @get:Rule
    val compose = createEmptyComposeRule()

    @Test
    fun recordsTwoMarksAndRetriesAfterLostReply() {
        val args = InstrumentationRegistry.getArguments()
        val suppliedOrigin = args.getString("wellbeing_origin")
        assumeTrue("Live demo requires wellbeing_origin", suppliedOrigin != null)
        val origin = checkNotNull(suppliedOrigin)
        val port = Regex("""http://10\.0\.2\.2:([1-9][0-9]{0,4})""").matchEntire(origin)
            ?.groupValues?.get(1)?.toIntOrNull()
        check(port != null && port in 1..65535) { "Invalid wellbeing demo address" }
        val credential = args.getString("wellbeing_credential").orEmpty()
        check(Regex("[A-Za-z0-9_-]{24,128}").matches(credential)) { "Invalid wellbeing demo key" }

        val context = InstrumentationRegistry.getInstrumentation().targetContext
        val intent = Intent(context, MainActivity::class.java).putExtra("lately.debug.wellbeing.date", DAY)
        ActivityScenario.launch<MainActivity>(intent).use {
            signIn(origin, credential)
            verifyEntries(origin)
        }
    }

    private fun verifyEntries(origin: String) {
        openDay()
        await("The selected day should start empty") { hasTag("wellbeing_empty") }
        inDay("wellbeing_save").assertIsNotEnabled()
        choose("mood", "2")
        inDay("wellbeing_save").assertIsEnabled()
        choose("mood", "clear")
        inDay("wellbeing_save").assertIsNotEnabled()
        choose("energy", "4")
        inDay("wellbeing_save").assertIsEnabled().performClick()

        await("The screen did not show the pending write") { hasTag("wellbeing_saving") }
        awaitCommitted(origin)
        try {
            node("wellbeing_save").assertIsNotEnabled()
            node("wellbeing_energy").assertIsNotEnabled()
        } finally {
            relay(origin, "release", "POST", 204)
        }

        await("A lost reply should offer a repeat") { hasTag("wellbeing_unconfirmed") }
        node("wellbeing_energy").assertIsNotEnabled()
        inDay("wellbeing_retry").assertIsEnabled().performClick()
        val first = savedId(origin, 0)
        inDay("wellbeing_entry_$first")
        node("wellbeing_energy_$first", unmerged = true).assertTextEquals("Энергия: 4")
        node("wellbeing_mood_$first", unmerged = true).assertDoesNotExist()

        choose("mood", "8")
        choose("energy", "7")
        inDay("wellbeing_save").performClick()
        val second = savedId(origin, 1)
        check(first != second) { "A separate mark reused the first identifier" }
        inDay("wellbeing_entry_$second")
        node("wellbeing_mood_$second", unmerged = true).assertTextEquals("Настроение: 8")
        node("wellbeing_energy_$second", unmerged = true).assertTextEquals("Энергия: 7")

        node("wellbeing_back").performClick()
        openDay()
        await("The reopened day did not load both saved marks") {
            hasTag("wellbeing_entry_$first") && hasTag("wellbeing_entry_$second")
        }
        val morning = inDay("wellbeing_entry_$first")
        val evening = inDay("wellbeing_entry_$second")
        assertTrue(morning.fetchSemanticsNode().boundsInRoot.top < evening.fetchSemanticsNode().boundsInRoot.top)
        inDay("wellbeing_next_day").performClick()
        inDay("wellbeing_day").assertTextEquals("2024-03-01")
        await("The next day should be empty") { hasTag("wellbeing_empty") }
        node("wellbeing_entry_$first").assertDoesNotExist()
        node("wellbeing_entry_$second").assertDoesNotExist()

        node("wellbeing_sign_out").performClick()
        await("Signing out did not return to the sign-in form") { hasTag("sign_in") }
        node("wellbeing_list").assertDoesNotExist()
    }

    private fun signIn(origin: String, credential: String) {
        await("The temporary sign-in form did not open") { hasTag("sign_in") }
        // Keep the temporary demo key out of Compose error details.
        runCatching {
            for ((tag, value) in listOf("server_address" to origin, "credential" to credential)) {
                val field = node(tag)
                field.performClick()
                field.performTextClearance()
                field.performTextInput(value)
            }
            node("sign_in").performScrollTo().performClick()
        }.getOrElse { throw AssertionError("Could not submit the wellbeing demo key") }
    }

    private fun openDay() {
        await("The wellbeing entry point is missing after sign-in") { hasTag("wellbeing_open") }
        node("wellbeing_open").performClick()
        inDay("wellbeing_day").assertTextEquals(DAY)
    }

    private fun choose(field: String, rating: String) {
        inDay("wellbeing_$field").performClick()
        val tag = "wellbeing_${field}_$rating"
        await("The rating option did not open") { hasTag(tag) }
        node(tag).performScrollTo().performClick()
    }

    private fun savedId(origin: String, index: Int): String {
        await("The save confirmation did not appear") { hasTag("wellbeing_saved") }
        return JSONObject(relay(origin, "status")).getJSONArray("entries").getString(index)
    }

    private fun awaitCommitted(origin: String) {
        val deadline = SystemClock.elapsedRealtime() + 8_000
        do {
            if (JSONObject(relay(origin, "status")).getBoolean("waiting")) return
            SystemClock.sleep(100)
        } while (SystemClock.elapsedRealtime() < deadline)
        throw AssertionError("The test backend did not save the first mark")
    }

    private fun relay(origin: String, action: String, method: String = "GET", status: Int = 200): String {
        val url = URL("$origin/__wellbeing_smoke/$action")
        val connection = url.openConnection(Proxy.NO_PROXY) as HttpURLConnection
        connection.requestMethod = method
        connection.instanceFollowRedirects = false
        connection.connectTimeout = 2_000
        connection.readTimeout = 4_000
        try {
            check(connection.responseCode == status) { "Could not read the wellbeing fixture" }
            return if (status == 204) "" else connection.inputStream.bufferedReader().use { it.readText() }
        } finally {
            connection.disconnect()
        }
    }

    private fun inDay(tag: String) = node(tag).also {
        node("wellbeing_list").performScrollToNode(hasTestTag(tag))
        it.performScrollTo()
    }

    private fun node(tag: String, unmerged: Boolean = false) = compose.onNodeWithTag(tag, useUnmergedTree = unmerged)

    private fun hasTag(tag: String): Boolean = compose.onAllNodesWithTag(tag).fetchSemanticsNodes().isNotEmpty()

    private fun await(message: String, ready: () -> Boolean) {
        try {
            compose.waitUntil(timeoutMillis = 15_000, condition = ready)
        } catch (_: ComposeTimeoutException) {
            throw AssertionError(message)
        }
    }

    private companion object {
        const val DAY = "2024-02-29"
    }
}
