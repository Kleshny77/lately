package app.history.android

import android.accessibilityservice.AccessibilityServiceInfo
import android.os.ParcelFileDescriptor
import android.os.SystemClock
import android.view.accessibility.AccessibilityNodeInfo
import androidx.compose.ui.semantics.SemanticsProperties
import androidx.compose.ui.semantics.getOrNull
import androidx.compose.ui.test.ComposeTimeoutException
import androidx.compose.ui.test.SemanticsMatcher
import androidx.compose.ui.test.assertIsEnabled
import androidx.compose.ui.test.assertTextEquals
import androidx.compose.ui.test.junit4.createEmptyComposeRule
import androidx.compose.ui.test.onAllNodesWithTag
import androidx.compose.ui.test.onNodeWithTag
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performScrollTo
import androidx.compose.ui.test.performTextClearance
import androidx.compose.ui.test.performTextInput
import androidx.test.core.app.ActivityScenario
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import java.math.BigDecimal
import java.text.NumberFormat
import java.time.Instant
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import java.time.format.FormatStyle
import java.util.UUID
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertTrue
import org.junit.Assume.assumeTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class LiveDemoWeightTest {
    @get:Rule
    val compose = createEmptyComposeRule()

    @Test
    fun requestsWeightPermission() = withDemo {
        openWeight()
        changePermission(allow = false)
        waitFor("weight_access_needed")
        node("weight_latest").assertDoesNotExist()
        changePermission(allow = true)
        waitFor("weight_empty")
    }

    @Test
    fun readsHealthConnectWeightAndRefreshes() = withDemo {
        openWeight()
        waitFor("weight_empty")

        fixture("past")
        latest("69.25")
        waitFor("weight_history_empty")
        assertTrue(rows().isEmpty())

        fixture("seed")
        latest("72.625")
        val originalDate = text("weight_latest_date")
        val originalRows = rows()
        assertEquals(3, originalRows.size)
        assertEquals(3, originalRows.map { it.first }.toSet().size)
        originalRows.zip(listOf("72.625", "71.375", "70.125")).forEach { (row, value) ->
            assertTrue(row.second, row.second.normalizeDecimal().contains(value))
        }
        node("weight_back").performClick()
        openWeight()
        latest("72.625")
        assertEquals(originalRows, rows())

        fixture("correct")
        latest("73.875")
        assertEquals(originalDate, text("weight_latest_date"))
        assertEquals(3, rows().size)
        assertEquals(originalRows.drop(1), rows().drop(1))

        fixture("delete")
        latest("71.375")
        assertNotEquals(originalDate, text("weight_latest_date"))
        assertEquals(originalRows.drop(1), rows())

        fixture("clear-window")
        latest("69.25")
        waitFor("weight_history_empty")
        fixture("cutoff")
        waitFor("weight_empty")
        fixture("past")
        latest("69.25")
    }

    @Test
    fun hidesWeightAfterPermissionRevocation() = withDemo {
        openWeight()
        waitFor("weight_access_needed")
        node("weight_latest").assertDoesNotExist()
        assertTrue(rows().isEmpty())
        node("weight_sign_out").performClick()
        waitFor("sign_in")
        node("weight_open").assertDoesNotExist()
    }

    @Test
    fun readsAccountWeightAndClearsOnAccountSwitch() {
        val args = InstrumentationRegistry.getArguments()
        val origin = args.getString("account_weight_origin")
        assumeTrue("Live account weight demo requires account_weight_origin", origin != null)
        val populated = checkNotNull(origin)
        val empty = checkNotNull(args.getString("account_weight_empty_origin"))
        val populatedCredential = args.getString("account_weight_credential").orEmpty()
        val emptyCredential = args.getString("account_weight_empty_credential").orEmpty()
        check(populatedCredential != emptyCredential)
        validateDemoSignIn(populated, populatedCredential)
        validateDemoSignIn(empty, emptyCredential)

        val context = InstrumentationRegistry.getInstrumentation().targetContext
        val locale = context.resources.configuration.locales[0]
        val expectedMass = NumberFormat.getNumberInstance(locale).format(BigDecimal("73.465"))
        val expectedDate = DateTimeFormatter.ofLocalizedDateTime(FormatStyle.MEDIUM, FormatStyle.SHORT)
            .withLocale(locale)
            .withZone(ZoneId.systemDefault())
            .format(Instant.parse("2026-02-13T21:26:00Z"))

        ActivityScenario.launch(MainActivity::class.java).use {
            waitFor("sign_in")
            signIn(populated, populatedCredential)
            openAccountWeight()
            waitFor("account_weight_latest")
            node("account_weight_latest").assertTextEquals(context.getString(R.string.weight_kilograms, expectedMass))
            node("account_weight_date").assertTextEquals(expectedDate)
            node("weight_access").assertDoesNotExist()

            node("account_weight_sign_out").performClick()
            waitFor("sign_in")
            node("account_weight_latest").assertDoesNotExist()
            node("account_weight_date").assertDoesNotExist()

            signIn(empty, emptyCredential)
            openAccountWeight()
            waitFor("account_weight_empty")
            node("account_weight_latest").assertDoesNotExist()
            node("account_weight_date").assertDoesNotExist()
            node("weight_access").assertDoesNotExist()
            node("account_weight_sign_out").performClick()
            waitFor("sign_in")
        }
    }

    private fun withDemo(action: () -> Unit) {
        val args = InstrumentationRegistry.getArguments()
        val origin = args.getString("weight_origin")
        assumeTrue("Live demo requires weight_origin", origin != null)
        val endpoint = checkNotNull(origin)
        val credential = args.getString("weight_credential").orEmpty()
        validateDemoSignIn(endpoint, credential)
        ActivityScenario.launch(MainActivity::class.java).use {
            compose.waitUntil(15_000) { hasTag("sign_in") || hasTag("weight_open") }
            if (hasTag("sign_in")) signIn(endpoint, credential)
            action()
        }
    }

    private fun validateDemoSignIn(endpoint: String, credential: String) {
        check(Regex("""http://10\.0\.2\.2:[1-9][0-9]{0,4}""").matches(endpoint))
        check(Regex("[A-Za-z0-9_-]{24,128}").matches(credential))
    }

    private fun signIn(endpoint: String, credential: String) {
        try {
            for ((tag, value) in listOf("server_address" to endpoint, "credential" to credential)) {
                val field = node(tag)
                field.performClick()
                field.performTextClearance()
                field.performTextInput(value)
            }
            node("sign_in").performScrollTo().performClick()
        } catch (_: AssertionError) {
            throw AssertionError("Could not sign in to the temporary demo")
        }
    }

    private fun openAccountWeight() {
        compose.waitUntil(15_000) {
            compose.onAllNodesWithTag("account_weight_open").fetchSemanticsNodes()
                .any { !it.config.contains(SemanticsProperties.Disabled) }
        }
        node("account_weight_open").performClick()
        waitFor("account_weight_back")
    }

    private fun openWeight() {
        compose.waitUntil(15_000) {
            compose.onAllNodesWithTag("weight_open").fetchSemanticsNodes()
                .any { !it.config.contains(SemanticsProperties.Disabled) }
        }
        node("weight_open").assertIsEnabled().performClick()
        waitFor("weight_back")
    }

    private fun changePermission(allow: Boolean) {
        val automation = InstrumentationRegistry.getInstrumentation().uiAutomation
        val settings = automation.serviceInfo
        settings.flags = settings.flags or AccessibilityServiceInfo.FLAG_REPORT_VIEW_IDS or
            AccessibilityServiceInfo.FLAG_RETRIEVE_INTERACTIVE_WINDOWS
        automation.serviceInfo = settings
        waitFor("weight_access")
        node("weight_access").performClick()
        val firstControl = waitForNode("first consent control") { isAllow(it) || isHealthConnectStart(it) }
        val offer = if (isHealthConnectStart(firstControl)) {
            assertTrue(firstControl.performAction(AccessibilityNodeInfo.ACTION_CLICK))
            waitForNode("allow button", ::isAllow)
        } else {
            firstControl
        }
        assertTrue("The system dialog has no weight permission", findNode {
            it.text?.toString()?.contains("weight", ignoreCase = true) == true
        } != null)

        if (allow) {
            val toggle = findNode { it.isCheckable && it.isEnabled }
            if (toggle != null && !toggle.isChecked) {
                var target: AccessibilityNodeInfo = toggle
                while (!target.isClickable) {
                    target = target.parent ?: break
                }
                assertTrue(target.performAction(AccessibilityNodeInfo.ACTION_CLICK))
            }
            val enabled = if (offer.isEnabled && toggle == null) offer
            else waitForNode("enabled allow button") { isAllow(it) && it.isEnabled }
            assertTrue(enabled.performAction(AccessibilityNodeInfo.ACTION_CLICK))
        } else {
            val deny = waitForNode("deny button") {
                it.viewIdResourceName?.substringAfterLast('/') in setOf("dont_allow", "permission_deny_button") ||
                    it.text?.toString()?.trim()?.lowercase() in setOf("don't allow", "don’t allow", "deny")
            }
            assertTrue(deny.performAction(AccessibilityNodeInfo.ACTION_CLICK))
        }
    }

    private fun isAllow(node: AccessibilityNodeInfo) =
        node.isVisibleToUser &&
            (node.viewIdResourceName?.substringAfterLast('/') in setOf("allow", "permission_allow_button") ||
                node.text?.toString()?.trim()?.lowercase() in setOf("allow", "allow access"))

    private fun isHealthConnectStart(node: AccessibilityNodeInfo) =
        node.isVisibleToUser && node.packageName?.toString()?.contains("healthconnect") == true &&
            (node.viewIdResourceName?.endsWith(":id/get_started_button") == true ||
                node.text?.toString()?.trim()?.equals("Get started", ignoreCase = true) == true)

    private fun fixture(phase: String) {
        val run = UUID.randomUUID().toString().replace("-", "").take(12)
        val launch = shell("am start -n test.lately.weightfixture/.WeightFixtureActivity --es phase $phase --es run $run")
        check("Starting:" in launch && "Error" !in launch) { launch }
        val marker = "$run "
        val deadline = SystemClock.elapsedRealtime() + 8_000
        while (SystemClock.elapsedRealtime() < deadline) {
            val result = shell("logcat -d -s LatelyWeightFixture:I").lineSequence()
                .mapNotNull { it.substringAfter(marker, "").ifEmpty { null } }
                .firstOrNull()
            if (result != null) {
                assertEquals("Fixture phase $phase", "OK", result.trim())
                return
            }
            SystemClock.sleep(100)
        }
        throw AssertionError("Weight fixture did not finish $phase")
    }

    private fun rows() = compose.onAllNodes(SemanticsMatcher("Health Connect weight entry") {
        it.config.getOrNull(SemanticsProperties.TestTag)?.startsWith("weight_measurement_") == true
    }, useUnmergedTree = true).fetchSemanticsNodes().sortedBy { it.boundsInRoot.top }.map { row ->
        val content = row.children.flatMap { it.config.getOrNull(SemanticsProperties.Text).orEmpty() }
        row.config[SemanticsProperties.TestTag] to content.joinToString(" ") { it.text }
    }

    private fun latest(value: String) = compose.waitUntil(15_000) {
        hasTag("weight_latest") && text("weight_latest").normalizeDecimal().contains(value)
    }

    private fun text(tag: String) = node(tag).fetchSemanticsNode().config[SemanticsProperties.Text]
        .joinToString(" ") { it.text }

    private fun String.normalizeDecimal() = replace(',', '.')
    private fun node(tag: String) = compose.onNodeWithTag(tag)
    private fun hasTag(tag: String) = compose.onAllNodesWithTag(tag).fetchSemanticsNodes().isNotEmpty()
    private fun waitFor(tag: String) {
        try {
            compose.waitUntil(15_000) { hasTag(tag) }
        } catch (_: ComposeTimeoutException) {
            throw AssertionError("Expected Android UI state: $tag")
        }
    }

    private fun waitForNode(target: String, matches: (AccessibilityNodeInfo) -> Boolean): AccessibilityNodeInfo {
        val deadline = SystemClock.elapsedRealtime() + 12_000
        do {
            findNode(matches)?.let { return it }
            SystemClock.sleep(100)
        } while (SystemClock.elapsedRealtime() < deadline)
        val controls = mutableListOf<String>()
        findNode {
            if (controls.size < 60 && (it.viewIdResourceName != null || it.text != null)) {
                controls += "${it.packageName}/${it.viewIdResourceName}: ${it.text}"
            }
            false
        }
        throw AssertionError("Missing Health Connect $target. Visible controls: ${controls.joinToString()}")
    }

    private fun findNode(matches: (AccessibilityNodeInfo) -> Boolean): AccessibilityNodeInfo? {
        fun search(node: AccessibilityNodeInfo): AccessibilityNodeInfo? {
            if (matches(node)) return node
            for (index in 0 until node.childCount) {
                node.getChild(index)?.let { search(it)?.let { found -> return found } }
            }
            return null
        }
        val automation = InstrumentationRegistry.getInstrumentation().uiAutomation
        return automation.rootInActiveWindow?.let(::search)
            ?: automation.windows.firstNotNullOfOrNull { it.root?.let(::search) }
    }

    private fun shell(command: String): String {
        val descriptor = InstrumentationRegistry.getInstrumentation().uiAutomation.executeShellCommand(command)
        return ParcelFileDescriptor.AutoCloseInputStream(descriptor).bufferedReader().use { it.readText() }
    }
}
