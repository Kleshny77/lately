package app.history.android

import android.accessibilityservice.AccessibilityServiceInfo
import android.os.Bundle
import android.os.SystemClock
import android.view.accessibility.AccessibilityNodeInfo
import androidx.compose.ui.semantics.SemanticsProperties
import androidx.compose.ui.semantics.getOrNull
import androidx.compose.ui.test.ComposeTimeoutException
import androidx.compose.ui.test.assertIsEnabled
import androidx.compose.ui.test.isDisplayed
import androidx.compose.ui.test.junit4.createEmptyComposeRule
import androidx.compose.ui.test.onAllNodesWithTag
import androidx.compose.ui.test.onNodeWithTag
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performScrollTo
import androidx.compose.ui.test.performTextClearance
import androidx.compose.ui.test.performTextInput
import androidx.health.connect.client.HealthConnectClient
import androidx.health.connect.client.permission.HealthPermission
import androidx.health.connect.client.records.SleepSessionRecord
import androidx.health.connect.client.request.ReadRecordsRequest
import androidx.health.connect.client.time.TimeRangeFilter
import androidx.test.core.app.ActivityScenario
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import java.time.Instant
import java.time.LocalDate
import java.time.LocalTime
import java.time.YearMonth
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import java.time.format.FormatStyle
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class LiveDemoFoodDaySleepTest {
    @get:Rule
    val compose = createEmptyComposeRule()

    @Test
    fun foodDayFromHealthConnect() {
        val args = InstrumentationRegistry.getArguments()
        val origin = checkNotNull(args.getString("sleep_origin"))
        check(Regex("""http://10\.0\.2\.2:[1-9][0-9]{0,4}""").matches(origin))
        val credential = checkNotNull(args.getString("sleep_credential"))
        check(Regex("[A-Za-z0-9_-]{24,128}").matches(credential))
        val date = LocalDate.parse(args.getString("sleep_date"))
        val phase = checkNotNull(args.getString("sleep_phase"))
        val instrumentation = InstrumentationRegistry.getInstrumentation()
        val automation = instrumentation.uiAutomation
        val automationInfo = automation.serviceInfo
        automationInfo.flags = automationInfo.flags or AccessibilityServiceInfo.FLAG_REPORT_VIEW_IDS or
            AccessibilityServiceInfo.FLAG_RETRIEVE_INTERACTIVE_WINDOWS
        automation.serviceInfo = automationInfo
        ActivityScenario.launch(MainActivity::class.java).use {
            waitFor("sign-in or history") { hasTag("sign_in") || enabled("food_day_open") }
            if (hasTag("sign_in")) {
                try {
                    enterText("server_address", origin)
                    enterText("credential", credential)
                    click("sign_in")
                } catch (_: AssertionError) {
                    throw AssertionError("Could not sign in to the temporary demo")
                }
            }
            waitFor("food day entry") { enabled("food_day_open") }
            click("food_day_open")
            val localToday = LocalDate.now()
            selectDate(localToday, date)
            if (phase == "probe-warmup") {
                waitFor("sleep read panel") { enabled("food_day_sleep_read") }
                click("food_day_sleep_read")
                assertText("food_day_sleep_status", string(R.string.food_day_sleep_access_needed))
                return@use
            }
            if (phase == "probe-incomplete-history") {
                val expectedVisibleStart = Instant.parse(checkNotNull(args.getString("sleep_probe_target")))
                probeIncompleteHistory(date, expectedVisibleStart)
                return@use
            }
            if (phase == "probe-recent") {
                waitFor("sleep read panel") { enabled("food_day_sleep_read") }
                selectSleep("00:45", R.string.food_day_sleep_confirm)
                return@use
            }
            if (phase.startsWith("probe-")) {
                probeRead(phase == "probe-press", checkNotNull(args.getString("sleep_probe_target")))
                return@use
            }
            when (phase) {
                "before" -> {
                    waitFor("account time zone") { hasTag("food_day_time_zone") }
                    enterText("food_day_time_zone", "Europe/Moscow")
                    click("food_day_save_settings")
                    assertTotals(0, 0)
                    click("food_day_sleep_read")
                    assertText("food_day_sleep_status", string(R.string.food_day_sleep_access_needed))
                }
                "confirmed" -> {
                    assertTotals(0, 0)
                    selectSleep("00:45", R.string.food_day_sleep_confirm)
                    assertTotals(2, 12)
                }
                "corrected" -> {
                    assertTextContains("food_day_sleep_saved", "00:45")
                    assertTotals(2, 12)
                    selectSleep("01:15", R.string.food_day_sleep_correct)
                    assertTotals(1, 7)
                }
                "withdrawn" -> {
                    assertTextContains("food_day_sleep_saved", "01:15")
                    click("food_day_sleep_revoke")
                    waitFor("revoke dialogue") { hasTag("food_day_sleep_revoke_confirm") }
                    node("food_day_sleep_revoke_confirm").performClick()
                    assertTotals(0, 0)
                    node("food_day_sleep_saved").assertDoesNotExist()
                }
                else -> error("Unknown sleep phase")
            }
            selectDate(date, date.minusDays(1))
            when (phase) {
                "before", "withdrawn" -> assertTotals(2, 12)
                "confirmed" -> assertTotals(0, 0)
                "corrected" -> assertTotals(1, 5)
            }
        }
    }

    private fun probeIncompleteHistory(date: LocalDate, expectedVisibleStart: Instant) {
        waitFor("sleep read panel") { enabled("food_day_sleep_read") }
        val instrumentation = InstrumentationRegistry.getInstrumentation()
        val accountZone = ZoneId.of("Europe/Moscow")
        val queryStart = date.minusDays(1).atTime(LocalTime.NOON).atZone(accountZone).toInstant()
        val queryEnd = date.atTime(LocalTime.NOON).atZone(accountZone).toInstant()
        val visibleStarts = runBlocking {
            withTimeout(20_000) {
                // Read straight from the provider under the app's grant, without the food-day reader.
                val client = HealthConnectClient.getOrCreate(instrumentation.targetContext)
                assertEquals(setOf(HealthPermission.getReadPermission(SleepSessionRecord::class)),
                    client.permissionController.getGrantedPermissions())
                val response = client.readRecords(ReadRecordsRequest(
                    recordType = SleepSessionRecord::class,
                    timeRangeFilter = TimeRangeFilter.between(queryStart, queryEnd),
                ))
                assertTrue("The synthetic provider response fits on one page", response.pageToken.isNullOrEmpty())
                response.records.map { it.startTime }
            }
        }
        assertEquals(listOf(expectedVisibleStart), visibleStarts)

        val savedBefore = text("food_day_sleep_saved")
        click("food_day_sleep_read")
        val warning = string(R.string.food_day_sleep_incomplete_history)
        assertText("food_day_sleep_status", warning)
        node("food_day_sleep_candidate_0").assertDoesNotExist()
        node("food_day_sleep_confirm").assertDoesNotExist()
        val savedAfter = text("food_day_sleep_saved")
        assertEquals(savedBefore, savedAfter)
        instrumentation.sendStatus(2, Bundle().apply {
            putString("sleep_probe_raw_starts", visibleStarts.joinToString("|"))
            putString("sleep_probe_incomplete_history", "true")
            putString("sleep_probe_read_status", warning)
            putString("sleep_probe_saved", savedAfter.orEmpty())
        })
    }

    private fun probeRead(press: Boolean, target: String) {
        waitFor("sleep read panel") { enabled("food_day_sleep_read") }
        val savedBefore = text("food_day_sleep_saved")
        click("food_day_sleep_read")
        waitFor("sleep read completes") {
            hasTag("food_day_sleep_candidate_0") || text("food_day_sleep_status")?.let {
                it != string(R.string.food_day_sleep_loading)
            } == true
        }
        val candidates = buildList {
            var index = 0
            while (true) {
                val value = text("food_day_sleep_candidate_$index") ?: break
                add(value)
                index++
            }
        }
        val readStatus = text("food_day_sleep_status").orEmpty()
        check(readStatus != string(R.string.food_day_sleep_access_needed) &&
            readStatus != string(R.string.food_day_sleep_unavailable) &&
            readStatus != string(R.string.food_day_sleep_provider_required)) {
            "Health Connect test access failed: $readStatus"
        }
        val emptyNight = readStatus == string(R.string.food_day_sleep_empty)
        if (emptyNight) {
            check(candidates.isEmpty()) { "An empty night unexpectedly offered a sleep candidate." }
            node("food_day_sleep_confirm").assertDoesNotExist()
        }
        var action = "not_requested"
        if (press) {
            val index = candidates.indexOfFirst { it.contains(target) }
            action = "unavailable"
            if (index >= 0) {
                click("food_day_sleep_candidate_$index")
                if (enabled("food_day_sleep_confirm")) {
                    click("food_day_sleep_confirm")
                    action = "pressed"
                    waitFor("attempted boundary save completes") {
                        text("food_day_sleep_saved")?.let { it != savedBefore } == true ||
                            hasTag("food_day_save_status")
                    }
                } else {
                    action = "disabled"
                }
            }
        }
        val result = Bundle().apply {
            putString("sleep_probe_candidates", candidates.joinToString("|"))
            putString("sleep_probe_read_status", readStatus)
            putString("sleep_probe_empty_night", emptyNight.toString())
            putString("sleep_probe_action", action)
            putString("sleep_probe_saved", text("food_day_sleep_saved").orEmpty())
            putString("sleep_probe_feedback", text("food_day_save_status").orEmpty())
        }
        InstrumentationRegistry.getInstrumentation().sendStatus(2, result)
    }

    private fun selectSleep(time: String, action: Int) {
        click("food_day_sleep_read")
        assertTextContains("food_day_sleep_candidate_0", time)
        node("food_day_sleep_candidate_1").assertDoesNotExist()
        click("food_day_sleep_candidate_0")
        assertText("food_day_sleep_confirm", string(action))
        click("food_day_sleep_confirm")
        assertTextContains("food_day_sleep_saved", time)
    }

    private fun assertTotals(count: Int, protein: Int) {
        if (count == 0) {
            assertText("food_day_status", string(R.string.food_day_empty))
            node("food_day_meal_count").assertDoesNotExist()
            node("food_day_protein").assertDoesNotExist()
        } else {
            assertText("food_day_meal_count", count.toString())
            assertText("food_day_protein", string(R.string.grams_value, protein.toString()))
        }
    }

    private fun selectDate(current: LocalDate, target: LocalDate) {
        val locale = InstrumentationRegistry.getInstrumentation().targetContext.resources.configuration.locales[0]
        val dateLabel = DateTimeFormatter.ofLocalizedDate(FormatStyle.LONG).withLocale(locale)
        assertText("food_day_date", current.format(dateLabel))
        if (current == target) return
        click("food_day_date")
        var currentMonth = YearMonth.from(current)
        val targetMonth = YearMonth.from(target)
        check(targetMonth <= currentMonth && targetMonth >= currentMonth.minusMonths(2))
        while (currentMonth != targetMonth) {
            pressNative("previous month") {
                it.viewIdResourceName == "android:id/prev" ||
                    it.contentDescription?.toString()?.equals("Previous month", ignoreCase = true) == true
            }
            InstrumentationRegistry.getInstrumentation().uiAutomation.waitForIdle(300, 5_000)
            currentMonth = currentMonth.minusMonths(1)
        }
        val descriptions = listOf("dd MMMM yyyy", "d MMMM yyyy", "MMMM d, yyyy", "EEEE, MMMM d, yyyy")
            .map { target.format(DateTimeFormatter.ofPattern(it, locale)) }.toSet()
        pressNative("calendar date $target") {
            it.contentDescription?.toString() in descriptions
        }
        pressNative("calendar confirmation") { it.viewIdResourceName == "android:id/button1" }
        assertText("food_day_date", target.format(dateLabel))
    }

    private fun pressNative(description: String, matches: (AccessibilityNodeInfo) -> Boolean) {
        val automation = InstrumentationRegistry.getInstrumentation().uiAutomation
        fun find(node: AccessibilityNodeInfo): AccessibilityNodeInfo? {
            if (node.isVisibleToUser && node.isEnabled && node.isClickable && matches(node)) return node
            return (0 until node.childCount).firstNotNullOfOrNull { node.getChild(it)?.let(::find) }
        }
        val deadline = SystemClock.elapsedRealtime() + 10_000
        while (SystemClock.elapsedRealtime() < deadline) {
            val match = automation.rootInActiveWindow?.let(::find)
                ?: automation.windows.firstNotNullOfOrNull { it.root?.let(::find) }
            if (match != null) {
                assertTrue(description, match.performAction(AccessibilityNodeInfo.ACTION_CLICK))
                return
            }
            SystemClock.sleep(120)
        }
        throw AssertionError("Missing Android control: $description")
    }

    private fun enterText(tag: String, value: String) {
        val field = node(tag)
        if (!field.isDisplayed()) field.performScrollTo()
        field.performClick()
        field.performTextClearance()
        field.performTextInput(value)
    }

    private fun click(tag: String) {
        val target = node(tag)
        if (!target.isDisplayed()) target.performScrollTo()
        target.assertIsEnabled().performClick()
    }

    private fun assertTextContains(tag: String, expected: String) =
        waitFor("$tag contains $expected") { text(tag)?.contains(expected) == true }

    private fun assertText(tag: String, expected: String) =
        waitFor("$tag shows $expected") { text(tag) == expected }

    private fun text(tag: String): String? =
        compose.onAllNodesWithTag(tag).fetchSemanticsNodes().singleOrNull()
            ?.config?.getOrNull(SemanticsProperties.Text)?.joinToString(" ") { it.text }

    private fun string(id: Int, vararg args: Any) =
        InstrumentationRegistry.getInstrumentation().targetContext.getString(id, *args)

    private fun waitFor(description: String, condition: () -> Boolean) {
        try {
            compose.waitUntil(20_000, condition = condition)
        } catch (_: ComposeTimeoutException) {
            throw AssertionError("Expected Android UI state: $description")
        }
    }

    private fun enabled(tag: String) = compose.onAllNodesWithTag(tag).fetchSemanticsNodes()
        .any { !it.config.contains(SemanticsProperties.Disabled) }

    private fun hasTag(tag: String) = compose.onAllNodesWithTag(tag).fetchSemanticsNodes().isNotEmpty()
    private fun node(tag: String) = compose.onNodeWithTag(tag)
}
