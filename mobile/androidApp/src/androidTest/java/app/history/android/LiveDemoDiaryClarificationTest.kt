package app.history.android

import androidx.compose.ui.test.ComposeTimeoutException
import androidx.compose.ui.test.assertIsEnabled
import androidx.compose.ui.test.assertIsNotEnabled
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
import org.junit.Assume.assumeTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class LiveDemoDiaryClarificationTest {
    @get:Rule
    val compose = createAndroidComposeRule<MainActivity>()

    @Test
    fun clarifiesSelectedEntryAndRecoversAfterLostReplies() {
        val args = InstrumentationRegistry.getArguments()
        val suppliedOrigin = args.getString("diary_clarification_origin")
        assumeTrue("Live demo requires diary_clarification_origin", suppliedOrigin != null)
        val origin = checkNotNull(suppliedOrigin)
        val port = Regex("""http://10\.0\.2\.2:([1-9][0-9]{0,4})""")
            .matchEntire(origin)?.groupValues?.get(1)?.toIntOrNull()
        check(port != null && port in 1..65535) { "Invalid diary demo address" }
        val credential = args.getString("diary_clarification_credential").orEmpty()
        check(Regex("[A-Za-z0-9_-]{24,128}").matches(credential)) { "Missing or invalid diary demo key" }

        signInAndOpenDiary(origin, credential)
        openDay()
        node("diary_transcript_$targetID").assertDoesNotExist()
        openSecondPage()
        show("diary_transcript_$targetID").assertTextEquals("Вечерняя запись о встрече")

        openEditor()
        show("diary_clarification_save").assertIsNotEnabled()
        replaceText("diary_clarification_field", "  \u00a0")
        show("diary_clarification_save").assertIsNotEnabled()
        submit("Android clarification after reread")
        await("The failed refresh should leave a read-only retry") { hasTag("diary_clarification_refresh_failed") }
        show("diary_clarification_saved").assertExists()
        node("diary_clarification_field").assertDoesNotExist()
        node("diary_clarification_retry").assertDoesNotExist()
        show("diary_clarification_reload").assertIsEnabled().performClick()
        verifyEvent(1, "Android clarification after reread")
        show("diary_event_${targetID}_0").assertTextEquals("Встретился с командой")
        show("diary_transcript_$targetID").assertTextEquals("Вечерняя запись о встрече")
        show("diary_detail_title").assertTextEquals("Private draft")

        openEditor()
        submit("Android clarification after lost reply")
        await("A lost successful reply should leave an unconfirmed draft") { hasTag("diary_clarification_unconfirmed") }
        show("diary_clarification_field").assertTextContains("Android clarification after lost reply").assertIsNotEnabled()
        node("diary_event_${targetID}_2").assertDoesNotExist()
        withRelay(origin, "allow_retry", "POST") { connection ->
            check(connection.responseCode == 204) { "Could not restore the test connection before retry" }
        }
        show("diary_clarification_retry").performClick()
        verifyEvent(2, "Android clarification after lost reply")

        openEditor()
        submit("Android clarification before back")
        withHeldReply(origin) {
            node("diary_back").performClick()
            await("Back did not show the list of diary days") { hasTag("diary_list") }
            node("diary_clarification_field").assertDoesNotExist()
            node(day).performClick()
            await("The same date did not reopen") { hasTag("diary_detail") }
            node("diary_clarification_saved").assertDoesNotExist()
        }
        await("The reopened day did not load") { hasTag(firstEntry) }
        openSecondPage()
        verifyEvent(3, "Android clarification before back")
        node("diary_clarification_saved").assertDoesNotExist()

        openEditor()
        submit("Android clarification before logout")
        await("The clarification did not enter the saving state") { hasTag("diary_clarification_saving") }
        withHeldReply(origin) {
            node("diary_sign_out").performClick()
            await("The clarification editor or diary stayed visible during logout", timeout = 3_000) {
                !hasTag("diary_clarification_field") && !hasTag("diary_detail") && !hasTag("diary_list")
            }
        }
        await("Logout did not return to sign-in") { hasTag("sign_in") }
        for (tag in listOf("diary_detail", "diary_clarification_field", "diary_clarification_saved", "diary_open")) {
            node(tag).assertDoesNotExist()
        }
    }

    private fun signInAndOpenDiary(origin: String, credential: String) {
        await("Fresh sign-in form did not open") { hasTag("sign_in") }
        // Compose text diagnostics can include the entered value.
        runCatching {
            replaceText("server_address", origin)
            replaceText("credential", credential)
            node("sign_in").performScrollTo().performClick()
        }.getOrElse { throw AssertionError("Could not submit the diary demo key") }
        await("The diary did not become available after sign-in") { hasTag("diary_open") }
        node("diary_open").performClick()
    }

    private fun openDay() {
        await("The selected diary date did not load") { hasTag(day) }
        node(day).performClick()
        await("The selected diary day did not load") { hasTag(firstEntry) }
    }

    private fun openSecondPage() {
        show("diary_more_entries").performClick()
        await("The second diary page did not return") { hasTag("diary_transcript_$targetID") }
    }

    private fun openEditor() {
        show("diary_clarification_add_$targetID").assertIsEnabled().performClick()
        show("diary_clarification_field").assertExists()
    }

    private fun submit(text: String) {
        replaceText("diary_clarification_field", text)
        show("diary_clarification_save").assertIsEnabled().performClick()
    }

    private fun verifyEvent(index: Int, expected: String) {
        val tag = "diary_event_${targetID}_$index"
        await("The server's event didn't appear on the selected entry") { hasTag(tag) }
        show(tag).assertTextEquals(expected)
        node("diary_clarification_field").assertDoesNotExist()
    }

    private fun withHeldReply(origin: String, leaveDiary: () -> Unit) {
        awaitRelay(origin, "waiting")
        try {
            leaveDiary()
            check(!relayStatus(origin).getBoolean("completed")) { "The relay answered before leaving the day" }
        } finally {
            withRelay(origin, "release", "POST") { connection ->
                check(connection.responseCode == 204) { "Could not release the held clarification response" }
            }
        }
        awaitRelay(origin, "completed")
    }

    private fun replaceText(tag: String, value: String) {
        val field = if (tag == "diary_clarification_field") show(tag) else node(tag)
        field.performClick()
        field.performTextClearance()
        field.performTextInput(value)
    }

    private fun show(tag: String) = node(tag).also {
        node("diary_detail").performScrollToNode(hasTestTag(tag))
        it.performScrollTo()
    }

    private fun node(tag: String) = compose.onNodeWithTag(tag)

    private fun hasTag(tag: String): Boolean = compose.onAllNodesWithTag(tag).fetchSemanticsNodes().isNotEmpty()

    private fun await(failure: String, timeout: Long = 15_000, ready: () -> Boolean) {
        try {
            compose.waitUntil(timeoutMillis = timeout, condition = ready)
        } catch (_: ComposeTimeoutException) {
            throw AssertionError(failure)
        }
    }

    private companion object {
        const val day = "diary_day_2024-03-04"
        const val firstEntry = "diary_transcript_30000000-0000-4000-8000-000000000001"
        const val targetID = "30000000-0000-4000-8000-000000000005"
    }
}
