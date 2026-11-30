package app.history.android

import androidx.compose.ui.semantics.SemanticsProperties
import androidx.compose.ui.semantics.getOrNull
import androidx.compose.ui.test.ComposeTimeoutException
import androidx.compose.ui.test.assertIsEnabled
import androidx.compose.ui.test.assertIsNotEnabled
import androidx.compose.ui.test.assertTextContains
import androidx.compose.ui.test.assertTextEquals
import androidx.compose.ui.test.junit4.createAndroidComposeRule
import androidx.compose.ui.test.onAllNodesWithTag
import androidx.compose.ui.test.onNodeWithTag
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performScrollTo
import androidx.compose.ui.test.performTextClearance
import androidx.compose.ui.test.performTextInput
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import org.junit.Assume.assumeTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class LiveDemoDiaryTitleTest {
    @get:Rule
    val compose = createAndroidComposeRule<MainActivity>()

    @Test
    fun renamesDiaryDayRecoversAndSignsOutDuringSaving() {
        val args = InstrumentationRegistry.getArguments()
        val suppliedOrigin = args.getString("diary_title_origin")
        assumeTrue("Live demo requires diary_title_origin", suppliedOrigin != null)
        val origin = checkNotNull(suppliedOrigin)
        val port = Regex("""http://10\.0\.2\.2:([1-9][0-9]{0,4})""")
            .matchEntire(origin)?.groupValues?.get(1)?.toIntOrNull()
        check(port != null && port in 1..65535) { "Invalid diary demo address" }
        val credential = args.getString("diary_title_credential").orEmpty()
        check(Regex("[A-Za-z0-9_-]{24,128}").matches(credential)) { "Missing or invalid diary demo key" }

        signInAndOpenDiary(origin, credential)
        val day = "diary_day_2024-03-04"
        val detail = compose.onNodeWithTag("diary_detail_title")
        val save = compose.onNodeWithTag("diary_title_save")
        val saved = compose.onNodeWithTag("diary_title_saved")
        val field = compose.onNodeWithTag("diary_title_field")

        openEditor(day, "День в музее")
        replaceDraft("")
        save.assertIsNotEnabled()
        replaceDraft("  ")
        save.assertIsNotEnabled()
        replaceDraft("Museum day")
        save.assertIsEnabled().performScrollTo().performClick()
        await("The diary title save was not confirmed") { hasTag("diary_title_saved") }
        detail.assertTextEquals("Museum day")
        field.assertDoesNotExist()
        compose.onNodeWithTag("diary_back").performClick()
        await("The renamed date did not reappear in the list") { hasTag(day) }

        openEditor(day, "Museum day")
        replaceDraft("River evening")
        save.performScrollTo().performClick()
        await("Missing unconfirmed title after the relay truncated the PUT response") {
            hasTag("diary_title_unconfirmed")
        }
        detail.assertTextEquals("Museum day")
        saved.assertDoesNotExist()
        field.assertTextContains("River evening")

        replaceDraft("Private draft")
        compose.onNodeWithTag("diary_title_reload").performScrollTo().performClick()
        await("The current title was not reread") { hasTag("diary_title_observed") }
        detail.assertTextEquals("River evening")
        field.assertTextContains("Private draft")
        compose.onNodeWithTag("diary_title_unconfirmed").assertExists()
        saved.assertDoesNotExist()
        compose.onNodeWithTag("diary_back").performClick()
        await("The reread date did not reappear in the list") { hasTag(day) }

        openEditor(day, "River evening")
        field.assertTextContains("River evening")
        replaceDraft("Private draft")
        save.performScrollTo().performClick()
        await("The diary title did not show saving") { hasTag("diary_title_saving") }
        awaitRelay(origin, "waiting")
        try {
            compose.onNodeWithTag("diary_sign_out").performClick()
            await("The diary editor or previous title stayed visible during logout", timeout = 3_000) {
                !hasTag("diary_detail") && !hasTag("diary_title_field") && !hasTag(day)
            }
            check(!relayStatus(origin).getBoolean("completed")) { "The relay answered before the logout check" }
        } finally {
            withRelay(origin, "release", "POST") { connection ->
                check(connection.responseCode == 204) { "Could not release the held title response" }
            }
        }
        awaitRelay(origin, "completed")
        await("Logout did not return to sign-in") { hasTag("sign_in") }
        for (tag in listOf(day, "diary_detail", "diary_title_field", "diary_title_saved", "diary_open")) {
            compose.onNodeWithTag(tag).assertDoesNotExist()
        }
    }

    private fun signInAndOpenDiary(origin: String, credential: String) {
        await("Fresh sign-in form did not open") { hasTag("sign_in") }
        // Compose text diagnostics can include the entered value.
        runCatching {
            replaceText("server_address", origin)
            replaceText("credential", credential)
            compose.onNodeWithTag("sign_in").performScrollTo().performClick()
        }.getOrElse { throw AssertionError("Could not submit the diary demo key") }
        await("The diary entry did not appear after sign-in") { hasTag("diary_open") }
        compose.onNodeWithTag("diary_open").performClick()
    }

    private fun openEditor(day: String, expected: String) {
        await("The diary date did not load") { hasTag(day) }
        compose.onNodeWithTag(day).assertTextContains(expected).performClick()
        await("The title editor did not become available") {
            val edit = compose.onAllNodesWithTag("diary_title_edit").fetchSemanticsNodes()
            edit.size == 1 && edit.single().config.getOrNull(SemanticsProperties.Disabled) == null
        }
        compose.onNodeWithTag("diary_detail_title").assertTextEquals(expected)
        compose.onNodeWithTag("diary_title_edit").performClick()
        await("The diary title field did not open") { hasTag("diary_title_field") }
    }

    private fun replaceDraft(value: String) = replaceText("diary_title_field", value)

    private fun replaceText(tag: String, value: String) {
        val field = compose.onNodeWithTag(tag)
        field.performClick()
        field.performTextClearance()
        if (value.isNotEmpty()) field.performTextInput(value)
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
}
