package app.history.android

import androidx.compose.ui.semantics.SemanticsProperties
import androidx.compose.ui.semantics.getOrNull
import androidx.compose.ui.test.ComposeTimeoutException
import androidx.compose.ui.test.SemanticsMatcher
import androidx.compose.ui.test.assertCountEquals
import androidx.compose.ui.test.assertIsDisplayed
import androidx.compose.ui.test.assertIsEnabled
import androidx.compose.ui.test.assertTextEquals
import androidx.compose.ui.test.hasTestTag
import androidx.compose.ui.test.hasText
import androidx.compose.ui.test.junit4.createAndroidComposeRule
import androidx.compose.ui.test.onAllNodesWithTag
import androidx.compose.ui.test.onNodeWithTag
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performScrollTo
import androidx.compose.ui.test.performTextClearance
import androidx.compose.ui.test.performTextInput
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import java.text.NumberFormat
import org.junit.Assume.assumeTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class LiveDemoHistoryTest {
    @get:Rule
    val compose = createAndroidComposeRule<MainActivity>()

    @Test
    fun opensDemoHistoryAndSignsOut() {
        val arguments = InstrumentationRegistry.getArguments()
        val origin = arguments.getString("demo_origin")
        assumeTrue("Live demo requires demo_origin", origin != null)
        val demoOrigin = checkNotNull(origin)
        val port = demoAddress.matchEntire(demoOrigin)?.groupValues?.get(1)?.toIntOrNull()
        check(port != null && port in 1..65535) { "Invalid demo server address" }
        val credential = arguments.getString("demo_credential").orEmpty()
        check(credential.isNotBlank() && credential != invalidCredential) { "Missing or invalid demo key" }
        val meals = arguments.getString("demo_meals").orEmpty().split(',')
        check(meals.size == 3 && meals.toSet().size == 3 && meals.all { mealTag.matches(it) }) {
            "Expected three distinct demo meal tags"
        }
        val yogurt = arguments.getString("demo_yogurt").orEmpty()
        check("meal_$yogurt" in meals && yogurt.endsWith("_v2")) { "Missing corrected yogurt tag" }

        await("Fresh sign-in form did not open") { hasTag("sign_in") }
        submit(demoOrigin, invalidCredential, "Could not submit the invalid demo key")
        await("No rejection appeared after the invalid demo key", ::screenMessage) { hasTag("sign_in_message") }
        check(hasMessage("sign_in_message", R.string.credential_invalid)) {
            "Expected AUTH_REQUIRED after the invalid demo key. ${screenMessage()}"
        }

        submit(demoOrigin, credential, "Could not submit the valid demo key")
        await("The three meals did not load after the valid demo key", ::screenMessage) {
            meals.all(::hasTag)
        }
        compose.onAllNodes(SemanticsMatcher("demo meal row") { node ->
            node.config.getOrNull(SemanticsProperties.TestTag)?.startsWith("meal_") == true
        }).assertCountEquals(3)
        meals.forEach { compose.onNodeWithTag(it).assertIsDisplayed() }

        compose.onNodeWithTag("meal_$yogurt").performClick()
        await("Corrected yogurt detail did not open") { hasTag("detail_$yogurt") }
        val activity = compose.activity
        val locale = activity.resources.configuration.locales[0]
        val portion = activity.getString(R.string.grams_value, NumberFormat.getIntegerInstance(locale).format(125))
        compose.onNodeWithTag("meal_portion").assertTextEquals(portion)

        compose.onNodeWithText(activity.getString(R.string.back)).performClick()
        await("Did not return to history from yogurt detail") { hasTag("sign_out") }
        compose.onNodeWithTag("sign_out").performClick()
        await("Sign-out did not return to the sign-in form") { hasTag("sign_in") }
        compose.onNodeWithTag("sign_out").assertDoesNotExist()
    }

    private fun submit(origin: String, credential: String, failure: String) {
        // Failed text actions may include input semantics in their diagnostics.
        runCatching {
            replaceText("server_address", origin)
            replaceText("credential", credential)
            compose.onNodeWithTag("sign_in").assertIsEnabled().performScrollTo().performClick()
        }.getOrElse { throw AssertionError(failure) }
    }

    private fun replaceText(tag: String, value: String) {
        val field = compose.onNodeWithTag(tag)
        field.performClick()
        field.performTextClearance()
        field.performTextInput(value)
    }

    private fun await(failure: String, detail: () -> String = { "" }, ready: () -> Boolean) {
        try {
            compose.waitUntil(timeoutMillis = 20_000, condition = ready)
        } catch (_: ComposeTimeoutException) {
            throw AssertionError("$failure. ${detail()}".trimEnd())
        }
    }

    private fun hasTag(tag: String): Boolean =
        compose.onAllNodesWithTag(tag).fetchSemanticsNodes().isNotEmpty()

    private fun hasMessage(tag: String, message: Int): Boolean =
        compose.onAllNodes(hasTestTag(tag) and hasText(compose.activity.getString(message)))
            .fetchSemanticsNodes().isNotEmpty()

    private fun screenMessage(): String {
        for ((tag, label, resource) in diagnosticMessages) {
            if (hasMessage(tag, resource)) return "$label: ${compose.activity.getString(resource)}"
        }
        return "No known sign-in or history message is visible"
    }

    private companion object {
        const val invalidCredential = "invalid-demo-key"
        val demoAddress = Regex("""http://10\.0\.2\.2:([0-9]{1,5})""")
        val mealTag = Regex("meal_[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}_v[1-9][0-9]*")
        val diagnosticMessages = listOf(
            Triple("sign_in_message", "AUTH_REQUIRED", R.string.credential_invalid),
            Triple("sign_in_message", "OFFLINE", R.string.sign_in_offline),
            Triple("sign_in_message", "ERROR", R.string.sign_in_error),
            Triple("history_status", "AUTH_REQUIRED", R.string.session_invalid),
            Triple("history_status", "OFFLINE", R.string.offline_history),
            Triple("history_status", "OFFLINE", R.string.offline_empty),
            Triple("history_status", "ERROR", R.string.history_error),
        )
    }
}
