package app.history.android

import android.os.ParcelFileDescriptor
import android.os.SystemClock
import android.view.accessibility.AccessibilityNodeInfo
import androidx.compose.ui.semantics.SemanticsProperties
import androidx.compose.ui.semantics.getOrNull
import androidx.compose.ui.test.SemanticsMatcher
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
    fun readsHealthConnectWeightAndRefreshes() = withDemo {
        openWeight()
        changePermission(allow = false)
        waitFor("weight_access_needed")
        node("weight_latest").assertDoesNotExist()
        changePermission(allow = true)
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

    private fun withDemo(action: () -> Unit) {
        val args = InstrumentationRegistry.getArguments()
        val origin = args.getString("weight_origin")
        assumeTrue("Live demo requires weight_origin", origin != null)
        val endpoint = checkNotNull(origin)
        check(Regex("""http://10\.0\.2\.2:[1-9][0-9]{0,4}""").matches(endpoint))
        val credential = args.getString("weight_credential").orEmpty()
        check(Regex("[A-Za-z0-9_-]{24,128}").matches(credential))
        ActivityScenario.launch(MainActivity::class.java).use {
            compose.waitUntil(15_000) { hasTag("sign_in") || hasTag("weight_open") }
            if (hasTag("sign_in")) {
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
            action()
        }
    }

    private fun openWeight() {
        waitFor("weight_open")
        node("weight_open").performClick()
        waitFor("weight_back")
    }

    private fun changePermission(allow: Boolean) {
        node("weight_access").performClick()
        waitForNode {
            it.viewIdResourceName?.endsWith(":id/allow") == true
        }
        assertTrue("The system dialog has no weight permission", findNode {
            it.text?.toString()?.contains("weight", ignoreCase = true) == true
        } != null)

        if (allow) {
            val toggle = waitForNode { it.isCheckable && it.isEnabled }
            if (!toggle.isChecked) {
                var target = toggle
                while (!target.isClickable && target.parent != null) {
                    target = checkNotNull(target.parent)
                }
                assertTrue(target.performAction(AccessibilityNodeInfo.ACTION_CLICK))
            }
            val enabled = waitForNode { it.viewIdResourceName?.endsWith(":id/allow") == true && it.isEnabled }
            assertTrue(enabled.performAction(AccessibilityNodeInfo.ACTION_CLICK))
        } else {
            val deny = waitForNode { it.viewIdResourceName?.endsWith(":id/dont_allow") == true }
            assertTrue(deny.performAction(AccessibilityNodeInfo.ACTION_CLICK))
        }
    }

    private fun fixture(phase: String) {
        val run = UUID.randomUUID().toString().replace("-", "").take(12)
        val launch = shell("am start -W -n test.lately.weightfixture/.WeightFixtureActivity --es phase $phase --es run $run")
        check("Status: ok" in launch) { launch }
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
    private fun waitFor(tag: String) = compose.waitUntil(15_000) { hasTag(tag) }

    private fun waitForNode(matches: (AccessibilityNodeInfo) -> Boolean): AccessibilityNodeInfo {
        val deadline = SystemClock.elapsedRealtime() + 8_000
        do {
            findNode(matches)?.let { return it }
            SystemClock.sleep(100)
        } while (SystemClock.elapsedRealtime() < deadline)
        throw AssertionError("Expected control missing in Health Connect")
    }

    private fun findNode(matches: (AccessibilityNodeInfo) -> Boolean): AccessibilityNodeInfo? {
        fun search(node: AccessibilityNodeInfo): AccessibilityNodeInfo? {
            if (matches(node)) return node
            for (index in 0 until node.childCount) {
                node.getChild(index)?.let { search(it)?.let { found -> return found } }
            }
            return null
        }
        return InstrumentationRegistry.getInstrumentation().uiAutomation.rootInActiveWindow?.let(::search)
    }

    private fun shell(command: String): String {
        val descriptor = InstrumentationRegistry.getInstrumentation().uiAutomation.executeShellCommand(command)
        return ParcelFileDescriptor.AutoCloseInputStream(descriptor).bufferedReader().use { it.readText() }
    }
}
