package app.history.android

import androidx.compose.ui.semantics.SemanticsProperties
import androidx.compose.ui.semantics.getOrNull
import androidx.compose.ui.test.ComposeTimeoutException
import androidx.compose.ui.test.assertIsEnabled
import androidx.compose.ui.test.assertIsNotEnabled
import androidx.compose.ui.test.assertTextContains
import androidx.compose.ui.test.assertTextEquals
import androidx.compose.ui.test.hasTestTag
import androidx.compose.ui.test.hasText
import androidx.compose.ui.test.junit4.createAndroidComposeRule
import androidx.compose.ui.test.onAllNodesWithTag
import androidx.compose.ui.test.onNodeWithTag
import androidx.compose.ui.test.onNodeWithText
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
class LiveDemoDiaryEntryTest {
    @get:Rule
    val compose = createAndroidComposeRule<MainActivity>()

    @Test
    fun savesRetriesAndSignsOutBeforeWriteReply() {
        val args = InstrumentationRegistry.getArguments()
        val suppliedOrigin = args.getString("diary_entry_origin")
        assumeTrue("Live demo requires diary_entry_origin", suppliedOrigin != null)
        val origin = checkNotNull(suppliedOrigin)
        val port = Regex("""http://10\.0\.2\.2:([1-9][0-9]{0,4})""")
            .matchEntire(origin)?.groupValues?.get(1)?.toIntOrNull()
        check(port != null && port in 1..65535) { "Invalid diary demo address" }
        val credential = args.getString("diary_entry_credential").orEmpty()
        check(Regex("[A-Za-z0-9_-]{24,128}").matches(credential)) { "Missing or invalid diary demo key" }

        signInAndOpenDay(origin, credential)
        val save = compose.onNodeWithTag("diary_entry_save")
        openEditor()
        save.performScrollTo().assertIsNotEnabled()
        replaceText("diary_entry_field", "  \u00a0")
        save.performScrollTo().assertIsNotEnabled()
        replaceText("diary_entry_field", "Android saved note")
        save.performScrollTo().assertIsEnabled().performClick()
        verifySavedNote("Android saved note")

        val detail = compose.onNodeWithTag("diary_detail")
        detail.performScrollToNode(hasTestTag("diary_more_entries"))
        compose.onNodeWithTag("diary_more_entries").performClick()
        val originalNote = "diary_transcript_30000000-0000-4000-8000-000000000005"
        await("The previous diary page did not return after saving") { hasTag(originalNote) }
        detail.performScrollToNode(hasTestTag(originalNote))
        compose.onNodeWithTag(originalNote).assertTextEquals("Вечерняя запись о встрече")
        detail.performScrollToNode(hasTestTag("diary_detail_title"))
        compose.onNodeWithTag("diary_detail_title").assertTextEquals("Private draft")

        openEditor()
        replaceText("diary_entry_field", "Android retry note")
        save.performScrollTo().performClick()
        await("A truncated successful response should leave an unconfirmed draft") {
            hasTag("diary_entry_unconfirmed")
        }
        val field = compose.onNodeWithTag("diary_entry_field")
        field.performScrollTo().assertTextContains("Android retry note").assertIsNotEnabled()
        compose.onNodeWithTag("diary_entry_retry").performScrollTo().performClick()
        verifySavedNote("Android retry note")

        openEditor()
        replaceText("diary_entry_field", "Android note before logout")
        save.performScrollTo().performClick()
        await("The diary did not enter the saving state") { hasTag("diary_entry_saving") }
        awaitRelay(origin, "waiting")
        try {
            compose.onNodeWithTag("diary_sign_out").performClick()
            await("The editor or diary stayed visible during logout", timeout = 3_000) {
                !hasTag("diary_entry_field") && !hasTag("diary_detail") && !hasTag("diary_list")
            }
            check(!relayStatus(origin).getBoolean("completed")) { "The last reply reached the client before logout" }
        } finally {
            withRelay(origin, "release", "POST") { connection ->
                check(connection.responseCode == 204) { "Could not release the held entry response" }
            }
        }
        awaitRelay(origin, "completed")
        await("Logout did not return to sign-in") { hasTag("sign_in") }
        for (tag in listOf("diary_detail", "diary_entry_saved", "diary_entry_field", "diary_open")) {
            compose.onNodeWithTag(tag).assertDoesNotExist()
        }
    }

    private fun signInAndOpenDay(origin: String, credential: String) {
        await("Fresh sign-in form did not open") { hasTag("sign_in") }
        // Compose text diagnostics can include the entered value.
        runCatching {
            replaceText("server_address", origin)
            replaceText("credential", credential)
            compose.onNodeWithTag("sign_in").performScrollTo().performClick()
        }.getOrElse { throw AssertionError("Could not submit the diary demo key") }
        await("The diary did not become available after sign-in") { hasTag("diary_open") }
        compose.onNodeWithTag("diary_open").performClick()
        val day = "diary_day_2024-03-04"
        await("The selected diary date did not load") { hasTag(day) }
        compose.onNodeWithTag(day).performClick()
        await("The selected diary day did not load") {
            hasTag("diary_transcript_30000000-0000-4000-8000-000000000001")
        }
    }

    private fun openEditor() {
        compose.onNodeWithTag("diary_detail").performScrollToNode(hasTestTag("diary_entry_add"))
        await("The diary did not finish loading after the previous operation") { entryAddIsEnabled() }
        compose.onNodeWithTag("diary_entry_add").performClick()
        await("The diary entry editor did not open") { hasTag("diary_entry_field") }
    }

    private fun verifySavedNote(transcript: String) {
        await("The diary did not confirm the save") {
            hasTag("diary_entry_saved") && !hasTag("diary_entry_field")
        }
        await("The day did not finish refreshing after save") { entryAddIsEnabled() }
        compose.onNodeWithTag("diary_detail").performScrollToNode(hasText(transcript))
        compose.onNodeWithText(transcript).assertExists()
    }

    private fun replaceText(tag: String, value: String) {
        if (tag == "diary_entry_field") {
            compose.onNodeWithTag("diary_detail").performScrollToNode(hasTestTag(tag))
        }
        val field = compose.onNodeWithTag(tag)
        field.performClick()
        field.performTextClearance()
        field.performTextInput(value)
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

    private fun entryAddIsEnabled(): Boolean =
        compose.onAllNodesWithTag("diary_entry_add").fetchSemanticsNodes()
            .singleOrNull()?.let { it.config.getOrNull(SemanticsProperties.Disabled) == null } == true
}
