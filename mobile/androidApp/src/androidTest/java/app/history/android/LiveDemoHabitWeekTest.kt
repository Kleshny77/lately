package app.history.android

import android.content.Intent
import android.os.SystemClock
import androidx.compose.ui.test.ComposeTimeoutException
import androidx.compose.ui.test.assertCountEquals
import androidx.compose.ui.test.assertIsDisplayed
import androidx.compose.ui.test.assertIsEnabled
import androidx.compose.ui.test.assertIsNotEnabled
import androidx.compose.ui.test.assertTextContains
import androidx.compose.ui.test.assertTextEquals
import androidx.compose.ui.test.hasTestTag
import androidx.compose.ui.test.hasText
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
import org.junit.Assume.assumeTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class LiveDemoHabitWeekTest {
    @get:Rule
    val compose = createEmptyComposeRule()

    @Test
    fun readsTwoWeeksAndDiscardsResponsesAfterLeaving() = withDemo { origin ->
        await("The empty habit list did not appear") { hasTag("habit_empty") }
        node("habit_empty").assertIsDisplayed()
        post(origin, "seed")
        node("habit_back").performClick()
        openHabits()
        openSecondPage()

        selectHabit(SIMPLE_ID)
        verifyWeek(SIMPLE_ID, listOf("0", "2", "0", "0", "1", "0", "0"), goal = null)
        node("habit_back").performClick()

        post(origin, "hold/$SIMPLE_ID")
        selectHabit(SIMPLE_ID)
        await("The habit did not enter the loading state") { hasTag("habit_week_loading") }
        withHeldReply(origin) {
            node("habit_back").performClick()
            selectHabit(COMPOUND_ID)
            if (hasTag(TODAY_COUNT)) node(TODAY_COUNT).assertTextEquals("1")
        }
        verifyWeek(COMPOUND_ID, listOf("0", "0", "1", "0", "0", "2", "0"), goal = "2")
        node("habit_week_$SIMPLE_ID").assertDoesNotExist()
        node("habit_back").performClick()

        post(origin, "hold/$COMPOUND_ID")
        selectHabit(COMPOUND_ID)
        signOutBeforeReply(origin, COMPOUND_ID)
    }

    @Test
    fun readsHabitMonthAndReturnsToCurrentWeek() = withDemo { origin ->
        fun openMonth() {
            node("habit_month_open").assertIsEnabled().performClick()
            await("The month did not open") { hasTag("habit_month") }
        }

        fun monthRow(firstDay: String) = node("habit_month_week_$firstDay").also {
            node("habit_month").performScrollToNode(hasTestTag("habit_month_week_$firstDay"))
            it.performScrollTo()
        }

        fun monthValue(field: String, firstDay: String) =
            compose.onNodeWithTag("habit_month_week_${field}_$firstDay", useUnmergedTree = true)

        fun verifyCurrentWeek() {
            await("The current week did not load") { hasTag("habit_week_$COMPOUND_ID") && !hasTag("habit_week_loading") }
            showInWeek(COMPOUND_ID, TODAY_COUNT).assertTextEquals("1")
            node("habit_selected_week_range").assertDoesNotExist()
            showInWeek(COMPOUND_ID, "habit_parts_open").assertIsEnabled()
        }

        fun verifySelectedWeek(first: String, last: String, edgeDay: String, edgeCount: String) {
            await("The full selected week did not load") { hasTag("habit_day_$first") }
            node("habit_selected_week_range").assertTextEquals("$first – $last")
            showInWeek(COMPOUND_ID, "habit_count_$edgeDay").assertTextEquals(edgeCount)
            node("habit_parts_open").assertDoesNotExist()
            node("habit_mark").assertDoesNotExist()
        }

        selectHabit(COMPOUND_ID)
        verifyCurrentWeek()
        openMonth()
        await("The failed month read did not show an error") { hasTag("habit_month_error") }
        node("habit_month_current").assertIsDisplayed()
        node("habit_month_retry").performClick()
        await("The first clipped week did not load") { hasTag("habit_month_week_2025-01-01") }
        node("habit_month_range").assertTextEquals("2025-01-01 – 2025-01-31")

        val firstDays = listOf("01", "06", "13", "20", "27")
        val lastDays = listOf("05", "12", "19", "26", "31")
        val counts = listOf("3", "0", "1", "0", "2")
        val goals = listOf("10", "14", "14", "14", "10")
        for (index in firstDays.indices) {
            val first = "2025-01-${firstDays[index]}"
            val last = "2025-01-${lastDays[index]}"
            monthRow(first).assertIsDisplayed()
            monthValue("range", first).assertTextEquals("$first – $last")
            monthValue("count", first).assertTextEquals(counts[index])
            monthValue("goal", first).assertTextEquals(goals[index])
        }

        monthRow("2025-01-01").performClick()
        verifySelectedWeek("2024-12-30", "2025-01-05", "2024-12-31", "2")
        node("habit_back").performClick()
        await("Back did not restore January") { hasTag("habit_month_week_2025-01-01") }
        node("habit_month_range").assertTextEquals("2025-01-01 – 2025-01-31")

        monthRow("2025-01-27").performClick()
        verifySelectedWeek("2025-01-27", "2025-02-02", "2025-02-01", "1")
        node("habit_selected_week_current").assertIsDisplayed().performClick()
        verifyCurrentWeek()

        post(origin, "hold/month")
        openMonth()
        withHeldReply(origin) {
            node("habit_month_loading").assertIsDisplayed()
            node("habit_month_current").assertIsDisplayed().performClick()
            await("Reading the current week waited for the month reply", timeout = 8_000) {
                !hasTag("habit_month") && hasTag("habit_week_$COMPOUND_ID") && hasTag(TODAY_COUNT)
            }
            node(TODAY_COUNT).assertTextEquals("1")
        }
        verifyCurrentWeek()
        node("habit_month").assertDoesNotExist()
        openMonth()
        node("habit_back").performClick()
        verifyCurrentWeek()
        node("habit_back").performClick()
        await("Back from the current week did not return to the habit list") { hasTag("habit_list") }
        node("habit_sign_out").performClick()
        await("Logout did not return to sign-in") { hasTag("sign_in") }
    }

    @Test
    fun readsHabitYearAndDrillsDownToWeek() = withDemo { origin ->
        fun verifyCurrentWeek() {
            await("The current week did not load") { hasTag(TODAY_COUNT) && hasTag("habit_month_open") }
            showInWeek(COMPOUND_ID, TODAY_COUNT).assertTextEquals("1")
            showInWeek(COMPOUND_ID, "habit_parts_open").assertIsEnabled()
        }

        fun openYear() {
            node("habit_year_open").assertIsEnabled().performClick()
            await("The year did not open") { hasTag("habit_year_range") }
            node("habit_year_range").assertTextEquals("2025-01-01 – 2025-12-31")
        }

        fun yearCell(firstDay: String) = node("habit_year_month_$firstDay").also {
            node("habit_year_grid").performScrollToNode(hasTestTag("habit_year_month_$firstDay"))
            it.performScrollTo()
        }

        fun yearValue(field: String, firstDay: String) =
            compose.onNodeWithTag("habit_year_month_${field}_$firstDay", useUnmergedTree = true)

        val firstOfFebruary = "2025-02-01"
        val februaryEdge = "habit_month_week_2025-02-24"
        val monthRange = "habit_month_range"
        val februaryRange = "2025-02-01 – 2025-02-28"
        val januaryRange = "2025-01-01 – 2025-01-31"
        val months = listOf(
            "Январь", "Февраль", "Март", "Апрель", "Май", "Июнь",
            "Июль", "Август", "Сентябрь", "Октябрь", "Ноябрь", "Декабрь",
        )
        val counts = listOf("3", "5", "1", "0", "0", "0", "0", "0", "0", "0", "0", "2")
        val goals = listOf("62", "56", "62", "60", "62", "60", "62", "62", "60", "62", "60", "62")

        selectHabit(COMPOUND_ID)
        verifyCurrentWeek()
        node("habit_month_open").performClick()
        await("January did not open") { hasTag("habit_month_week_2025-01-01") }
        node(monthRange).assertTextEquals(januaryRange)
        openYear()
        await("The failed year read did not show an error") { hasTag("habit_year_error") }
        node("habit_year_current").assertIsDisplayed()
        node("habit_year_retry").performClick()
        await("The year did not load on retry") { hasTag("habit_year_month_$firstOfFebruary") }

        for (index in months.indices) {
            val firstDay = "2025-${(index + 1).toString().padStart(2, '0')}-01"
            yearCell(firstDay).assertIsDisplayed()
            yearValue("name", firstDay).assertTextEquals(months[index])
            yearValue("count", firstDay).assertTextEquals(counts[index])
            yearValue("goal", firstDay).assertTextEquals(goals[index])
        }

        yearCell(firstOfFebruary).performClick()
        await("The selected February did not open") { hasTag(februaryEdge) }
        node(monthRange).assertTextEquals(februaryRange)
        node("habit_year_open").assertDoesNotExist()
        node(februaryEdge).performScrollTo().performClick()
        await("The full edge week did not load") { hasTag("habit_day_2025-02-24") }
        node("habit_selected_week_range").assertTextEquals("2025-02-24 – 2025-03-02")
        showInWeek(COMPOUND_ID, "habit_count_2025-02-28").assertTextEquals("2")
        showInWeek(COMPOUND_ID, "habit_count_2025-03-01").assertTextEquals("1")
        node("habit_parts_open").assertDoesNotExist()
        node("habit_mark").assertDoesNotExist()

        node("habit_back").performClick()
        await("Back did not restore February") { hasTag(februaryEdge) }
        node(monthRange).assertTextEquals(februaryRange)
        node("habit_back").performClick()
        await("Back did not restore the year") { hasTag("habit_year_range") }
        yearCell(firstOfFebruary).assertIsDisplayed()
        node("habit_back").performClick()
        await("Back did not restore January") { hasTag("habit_month_week_2025-01-01") }
        node(monthRange).assertTextEquals(januaryRange)

        post(origin, "hold/year")
        openYear()
        withHeldReply(origin) {
            node("habit_year_loading").assertIsDisplayed()
            node("habit_year_current").assertIsDisplayed().performClick()
            await("Reading the current week waited for the year reply", timeout = 8_000) {
                !hasTag("habit_year_range") && hasTag(TODAY_COUNT)
            }
            node(TODAY_COUNT).assertTextEquals("1")
        }
        verifyCurrentWeek()
        node("habit_year_range").assertDoesNotExist()
        node(monthRange).assertDoesNotExist()
        node("habit_back").performClick()
        await("Back from the current week did not return to the habit list") { hasTag("habit_list") }
        node("habit_sign_out").performClick()
        await("Logout did not return to sign-in") { hasTag("sign_in") }
    }

    @Test
    fun marksSimpleHabitAndRetriesTheSameCompletion() = withDemo { origin ->
        openSecondPage()
        selectHabit(COMPOUND_ID)
        verifyToday(COMPOUND_ID, "1")
        node("habit_mark").assertDoesNotExist()
        node("habit_back").performClick()

        selectHabit(SIMPLE_ID)
        verifyToday(SIMPLE_ID, "0")
        showInWeek(SIMPLE_ID, NEIGHBOR_COUNT).assertTextEquals("2")
        node("habit_month_open").assertIsEnabled()
        showInWeek(SIMPLE_ID, "habit_mark").assertIsEnabled().performClick()
        await("The failed refresh should leave a read-only retry") { hasTag("habit_mark_refresh_failed") }
        node("habit_month_open").assertIsNotEnabled()
        showInWeek(SIMPLE_ID, "habit_mark_saved").assertIsDisplayed()
        node("habit_mark_retry").assertDoesNotExist()
        showInWeek(SIMPLE_ID, TODAY_COUNT).assertTextEquals("0")
        showInWeek(SIMPLE_ID, "habit_mark_reload").performClick()
        verifyToday(SIMPLE_ID, "1")
        showInWeek(SIMPLE_ID, NEIGHBOR_COUNT).assertTextEquals("2")
        node("habit_month_open").assertIsEnabled()

        showInWeek(SIMPLE_ID, "habit_mark").assertIsEnabled().performClick()
        await("A lost successful reply should leave a pending completion") { hasTag("habit_mark_unconfirmed") }
        node("habit_month_open").assertIsNotEnabled()
        showInWeek(SIMPLE_ID, TODAY_COUNT).assertTextEquals("1")
        post(origin, "allow_retry")
        showInWeek(SIMPLE_ID, "habit_mark_retry").performClick()
        verifyToday(SIMPLE_ID, "2")
        node("habit_mark_unconfirmed").assertDoesNotExist()
        node("habit_month_open").assertIsEnabled()

        showInWeek(SIMPLE_ID, "habit_mark").assertIsEnabled().performClick()
        await("There should be a read after the last saved mark") { hasTag("habit_mark_refreshing") }
        signOutBeforeReply(origin, SIMPLE_ID)
    }

    @Test
    fun marksHabitPartsAndRefreshesTheWeekAfterClosing() = withDemo(today = PART_MARK_DATE) { origin ->
        val parts = request(origin, "parts", "GET") { connection ->
            check(connection.responseCode == 200) { "Could not read the habit part IDs" }
            JSONObject(connection.inputStream.bufferedReader().use { it.readText() })
        }
        val morning = parts.getString("morning")
        val evening = parts.getString("evening")
        val morningButton = "habit_part_mark_$morning"
        val eveningButton = "habit_part_mark_$evening"
        val morningDone = "habit_part_completed_$morning"
        val eveningDone = "habit_part_completed_$evening"

        selectHabit(SIMPLE_ID)
        await("The simple mark did not appear") { hasTag("habit_mark") }
        node("habit_parts_open").assertDoesNotExist()
        node("habit_back").performClick()

        openSecondPage()
        selectHabit(COMPOUND_ID)
        await("The parts action did not appear") { hasTag("habit_parts_open") }
        verifyCount(COMPOUND_ID, PART_MARK_COUNT, "0")
        showInWeek(COMPOUND_ID, TODAY_COUNT).assertTextEquals("1")
        showInWeek(COMPOUND_ID, "habit_parts_open").assertIsEnabled().performClick()
        await("Both available parts did not load") { hasTag(morningButton) && hasTag(eveningButton) }
        showInWeek(COMPOUND_ID, "habit_part_$morning").assertTextEquals("Утро")
        val eveningLabel = showInWeek(COMPOUND_ID, "habit_part_$evening").assertTextEquals("Вечер")
        check(node("habit_part_$morning").fetchSemanticsNode().boundsInRoot.top <
            eveningLabel.fetchSemanticsNode().boundsInRoot.top) { "Habit parts are out of order" }

        showInWeek(COMPOUND_ID, morningButton).assertIsEnabled().performClick()
        await("The lost reply did not leave a pending part mark") { hasTag("habit_part_mark_unconfirmed") }
        node("habit_month_open").assertIsNotEnabled()
        node(morningDone).assertDoesNotExist()
        node("habit_part_mark_reload").assertDoesNotExist()
        post(origin, "allow_retry")
        showInWeek(COMPOUND_ID, "habit_part_mark_retry").performClick()
        await("The failed part read did not offer read-only recovery") { hasTag("habit_part_mark_refresh_failed") }
        node("habit_month_open").assertIsNotEnabled()
        showInWeek(COMPOUND_ID, "habit_part_mark_saved").assertIsDisplayed()
        node("habit_part_mark_retry").assertDoesNotExist()

        showInWeek(COMPOUND_ID, "habit_part_mark_reload").performClick()
        await("The recorded part did not refresh") { hasTag(morningDone) }
        node(morningButton).assertDoesNotExist()
        verifyCount(COMPOUND_ID, PART_MARK_COUNT, "1")
        showInWeek(COMPOUND_ID, TODAY_COUNT).assertTextEquals("1")
        node("habit_month_open").assertIsEnabled()
        showInWeek(COMPOUND_ID, eveningButton).assertIsEnabled().performClick()

        withHeldReply(origin) {
            node(eveningDone).assertDoesNotExist()
            showInWeek(COMPOUND_ID, PART_MARK_COUNT).assertTextEquals("1")
            showInWeek(COMPOUND_ID, "habit_parts_close").performClick()
            await("The fresh week did not return after closing parts", timeout = 8_000) {
                hasTag("habit_parts_open") && !hasTag("habit_parts_close")
            }
            verifyCount(COMPOUND_ID, PART_MARK_COUNT, "2", timeout = 4_000)
        }
        showInWeek(COMPOUND_ID, TODAY_COUNT).assertTextEquals("1")
        showInWeek(COMPOUND_ID, "habit_parts_open").assertIsDisplayed()
        node("habit_parts_close").assertDoesNotExist()
        node(eveningDone).assertDoesNotExist()
        node("habit_parts_open").performClick()
        await("Reopened parts did not show both recorded marks") { hasTag(morningDone) && hasTag(eveningDone) }
        node(morningButton).assertDoesNotExist()
        node(eveningButton).assertDoesNotExist()
    }

    @Test
    fun createsSimpleHabitAndKeepsTheSameRequest() = withDemo { origin ->
        val open = "habit_create_open"
        val name = "habit_create_name"
        val save = "habit_create_save"
        val retry = "habit_create_retry"

        fun submit(title: String) {
            await("The create button did not appear") { hasTag(open) }
            showInList(open).performClick()
            showInList(save).assertIsNotEnabled()
            showInList(name).performTextInput(title)
            showInList(save).assertIsEnabled().performClick()
        }

        await("The empty list did not appear") { hasTag("habit_empty") }
        submit("Крем для рук")
        await("The lost reply did not leave a pending creation") { hasTag("habit_create_unconfirmed") }
        node(name).assertIsNotEnabled()
        node(save).assertDoesNotExist()
        val id = request(origin, "created", "GET") { connection ->
            check(connection.responseCode == 200) { "Could not read the recorded habit ID" }
            JSONObject(connection.inputStream.bufferedReader().use { it.readText() }).getString("id")
        }
        node("habit_week_$id").assertDoesNotExist()
        post(origin, "allow_retry")
        showInList(retry).assertIsEnabled().performClick()

        await("The new habit week did not open") { hasTag("habit_week_$id") }
        verifyToday(id, "0")
        showInWeek(id, "habit_mark").assertIsEnabled().performClick()
        verifyToday(id, "1")
        node("habit_back").performClick()
        await("The created habit did not appear in the list") { hasTag("habit_item_$id") }
        showInList("habit_item_$id").assertIsDisplayed()
        compose.onAllNodesWithTag("habit_item_$id").assertCountEquals(1)
        node("habit_empty").assertDoesNotExist()

        submit("Прогулка")
        await("The second creation did not enter the saving state") { hasTag("habit_create_saving") }
        signOutBeforeReply(origin, id)
        node(name).assertDoesNotExist()
    }

    @Test
    fun createsCompoundHabitAndMarksOnePart() = withDemo { origin ->
        val open = "habit_create_compound_open"
        val name = "habit_create_compound_name"
        val add = "habit_create_compound_add_part"
        val save = "habit_create_save"
        val fields = (0..2).map { "habit_create_compound_part_$it" }

        await("The compound creation action did not appear") { hasTag(open) }
        showInList(open).performClick()
        showInList(save).assertIsNotEnabled()
        showInList(name).performTextInput("Зубы")
        showInList(fields[0]).performTextInput("Утро")
        showInList(fields[1]).performTextInput(" Утро ")
        showInList(add).assertIsEnabled().performClick()
        showInList(save).assertIsNotEnabled()
        showInList(fields[2]).performTextInput("После обеда")
        showInList(save).assertIsEnabled().performClick()

        await("The server did not reject duplicate part names") { hasTag("habit_create_invalid") }
        showInList(fields[2]).assertTextContains("После обеда")
        val duplicateField = showInList(fields[1])
        duplicateField.performTextClearance()
        duplicateField.performTextInput("Вечер")
        showInList(save).assertIsEnabled().performClick()
        await("The lost reply did not leave a pending compound habit") { hasTag("habit_create_unconfirmed") }
        showInList(name).assertIsNotEnabled()
        showInList(fields[1]).assertIsNotEnabled()
        showInList(add).assertIsNotEnabled()
        node(save).assertDoesNotExist()
        val receipt = request(origin, "created", "GET") { connection ->
            check(connection.responseCode == 200) { "Could not read the recorded compound habit" }
            JSONObject(connection.inputStream.bufferedReader().use { it.readText() })
        }
        val id = receipt.getString("id")
        val parts = receipt.getJSONArray("parts")
        check(parts.length() == 3) { "Expected three parts in the receipt" }
        val partIds = (0 until parts.length()).map { parts.getJSONObject(it).getString("id") }
        node("habit_week_$id").assertDoesNotExist()
        post(origin, "allow_retry")
        showInList("habit_create_retry").assertIsEnabled().performClick()

        await("The new compound habit week did not open") { hasTag("habit_week_$id") }
        verifyToday(id, "0")
        showInWeek(id, "habit_goal_2025-01-01").assertTextEquals("3")
        showInWeek(id, NEIGHBOR_COUNT).assertTextEquals("0")
        node("habit_goal_2024-12-31").assertDoesNotExist()
        showInWeek(id, "habit_parts_open").performClick()
        await("The new parts did not load") { hasTag("habit_part_mark_${partIds.first()}") }
        val labels = partIds.map { "habit_part_$it" }
        labels.zip(listOf("Утро", "Вечер", "После обеда")).forEach { (tag, text) ->
            showInWeek(id, tag).assertTextEquals(text)
        }
        val positions = labels.map { node(it).fetchSemanticsNode().boundsInRoot.top }
        check(positions.zipWithNext().all { (first, next) -> first < next }) { "Habit parts are out of order" }

        showInWeek(id, "habit_part_mark_${partIds.first()}").assertIsEnabled().performClick()
        await("The recorded part did not refresh") { hasTag("habit_part_completed_${partIds.first()}") }
        partIds.drop(1).forEach { showInWeek(id, "habit_part_mark_$it").assertIsEnabled() }
        verifyCount(id, TODAY_COUNT, "1")
        showInWeek(id, "habit_goal_2025-01-01").assertTextEquals("3")
        node("habit_back").performClick()
        await("The created habit did not appear in the list") { hasTag("habit_item_$id") }
        showInList("habit_item_$id").assertIsDisplayed()
        compose.onAllNodesWithTag("habit_item_$id").assertCountEquals(1)

        node("habit_sign_out").performClick()
        await("Logout did not return to sign-in") { hasTag("sign_in") }
        node("habit_list").assertDoesNotExist()
    }

    @Test
    fun changesHabitGoalAndChecksLostReply() = withDemo { origin ->
        fun goal(tag: String) = showInWeek(SIMPLE_ID, "habit_goal_$tag")

        fun typeGoal(value: String) {
            val field = goal("count")
            field.performTextClearance()
            field.performTextInput(value)
        }

        fun awaitGoalFeedback(tag: String, failure: String) {
            // Bring the editor back onscreen after the keyboard changes the lazy list's viewport.
            goal("date")
            try {
                await(failure) { hasTag("habit_goal_$tag") }
            } catch (error: AssertionError) {
                val states = listOf("saved", "observed", "check_message", "error", "progress", "save")
                    .map { "habit_goal_$it" }
                    .filter(::hasTag)
                    .joinToString { node(it).fetchSemanticsNode().config.toString() }
                throw AssertionError("$failure. Visible goal states: $states", error)
            }
        }

        fun verifySaved(date: String) {
            awaitGoalFeedback("saved", "The saved goal did not refresh the week for $date")
            goal("saved").assertTextContains(date, substring = true)
        }

        openSecondPage()
        selectHabit(COMPOUND_ID)
        verifyToday(COMPOUND_ID, "1")
        node("habit_goal_open").assertDoesNotExist()
        node("habit_back").performClick()

        selectHabit(SIMPLE_ID)
        verifyToday(SIMPLE_ID, "0")
        goal("open").assertIsEnabled().performClick()
        goal("date").assertTextEquals("2025-01-01")
        node("habit_mark").assertDoesNotExist()
        typeGoal("0")
        goal("save").assertIsNotEnabled()
        typeGoal("2")
        goal("save").assertIsEnabled().performClick()
        verifySaved("2025-01-01")
        goal("2025-01-01").assertTextEquals("2")

        goal("next_day").performClick()
        goal("date").assertTextEquals("2025-01-02")
        typeGoal("3")
        goal("save").performClick()
        verifySaved("2025-01-02")
        goal("2025-01-01").assertTextEquals("2")
        goal("2025-01-02").assertTextEquals("3")
        showInWeek(SIMPLE_ID, NEIGHBOR_COUNT).assertTextEquals("2")

        repeat(4) { goal("next_day").performClick() }
        goal("date").assertTextEquals("2025-01-06")
        goal("remove").performClick()
        awaitGoalFeedback("check", "The lost response did not offer to check the goal")
        goal("check").assertIsEnabled().performClick()
        awaitGoalFeedback("observed", "The next week date was not checked")
        goal("observed").assertTextEquals("На 2025-01-06 дневная цель выключена.")
        node("habit_goal_saved").assertDoesNotExist()
        goal("2025-01-02").assertTextEquals("3")

        goal("next_day").performClick()
        goal("date").assertTextEquals("2025-01-07")
        typeGoal("4")
        goal("save").performClick()
        awaitGoalFeedback("progress", "The pending goal was not shown")
        signOutBeforeReply(origin, SIMPLE_ID)
        node("habit_goal_saved").assertDoesNotExist()
    }

    private fun showInList(tag: String) = node(tag).also {
        node("habit_list").performScrollToNode(hasTestTag(tag))
        it.performScrollTo()
    }

    private fun withDemo(today: String = "2025-01-01", test: (String) -> Unit) {
        val args = InstrumentationRegistry.getArguments()
        val suppliedOrigin = args.getString("habit_origin")
        assumeTrue("Live demo requires habit_origin", suppliedOrigin != null)
        val origin = checkNotNull(suppliedOrigin)
        val port = Regex("""http://10\.0\.2\.2:([1-9][0-9]{0,4})""").matchEntire(origin)
            ?.groupValues?.get(1)?.toIntOrNull()
        check(port != null && port in 1..65535) { "Invalid habit demo address" }
        val credential = args.getString("habit_credential").orEmpty()
        check(Regex("[A-Za-z0-9_-]{24,128}").matches(credential)) { "Missing or invalid habit demo key" }

        val context = InstrumentationRegistry.getInstrumentation().targetContext
        val intent = Intent(context, MainActivity::class.java)
            .putExtra("app.history.android.HABIT_DEMO_TODAY", today)
        ActivityScenario.launch<MainActivity>(intent).use {
            signIn(origin, credential)
            openHabits()
            test(origin)
        }
    }

    private fun openSecondPage() {
        await("The first page of habits did not load") { hasTag("habit_more") }
        node("habit_item_$COMPOUND_ID").assertDoesNotExist()
        node("habit_more").performScrollTo().performClick()
        await("The habit cursor did not load the next page") { hasTag("habit_item_$COMPOUND_ID") }
    }

    private fun verifyToday(habitId: String, count: String) {
        await("The day did not load") { hasTag(TODAY_COUNT) }
        verifyCount(habitId, TODAY_COUNT, count)
    }

    private fun verifyCount(habitId: String, tag: String, count: String, timeout: Long = 15_000) {
        showInWeek(habitId, tag)
        val result = hasTestTag(tag) and hasText(count)
        await("The count did not become $count", timeout) {
            compose.onAllNodes(result).fetchSemanticsNodes().isNotEmpty()
        }
    }

    private fun showInWeek(habitId: String, tag: String) = node(tag).also {
        node("habit_week_$habitId").performScrollToNode(hasTestTag(tag))
        it.performScrollTo()
    }

    private fun signOutBeforeReply(origin: String, habitId: String) {
        withHeldReply(origin) {
            node("habit_sign_out").performClick()
            await("The habit UI stayed visible during logout", timeout = 3_000) {
                !hasTag("habit_week_$habitId") && !hasTag("habit_list")
            }
        }
        await("Logout did not return to sign-in") { hasTag("sign_in") }
        node("habit_week_$habitId").assertDoesNotExist()
        node("habit_list").assertDoesNotExist()
    }

    private fun signIn(origin: String, credential: String) {
        await("Fresh sign-in form did not open") { hasTag("sign_in") }
        // Keep the temporary demo key out of Compose error details.
        runCatching {
            for ((tag, value) in listOf("server_address" to origin, "credential" to credential)) {
                val field = node(tag)
                field.performClick()
                field.performTextClearance()
                field.performTextInput(value)
            }
            node("sign_in").performScrollTo().performClick()
        }.getOrElse { throw AssertionError("Could not submit the habit demo key") }
    }

    private fun openHabits() {
        await("The habit demo did not become available") { hasTag("habit_open") }
        node("habit_open").performClick()
        await("The habit list did not open") { hasTag("habit_list") }
    }

    private fun selectHabit(id: String) {
        val tag = "habit_item_$id"
        await("The selected habit is missing from the list") { hasTag(tag) }
        node(tag).performScrollTo().performClick()
        await("The selected habit week did not open") { hasTag("habit_week_$id") }
    }

    private fun verifyWeek(id: String, counts: List<String>, goal: String?) {
        val week = node("habit_week_$id")
        await("The first day of the week did not load") { hasTag("habit_day_${DATES.first()}") }
        for ((date, count) in DATES.zip(counts)) {
            val dateTag = "habit_day_$date"
            week.performScrollToNode(hasTestTag(dateTag))
            node(dateTag).performScrollTo().assertIsDisplayed().assertTextEquals(date)
            node("habit_count_$date").assertTextEquals(count)
            val target = node("habit_goal_$date")
            if (goal == null) target.assertDoesNotExist() else target.assertTextEquals(goal)
        }
    }

    private fun withHeldReply(origin: String, leave: () -> Unit) {
        awaitRelay(origin, "waiting")
        try {
            leave()
            check(!fixtureStatus(origin).getBoolean("completed")) { "The delayed reply arrived before leaving" }
        } finally {
            post(origin, "release")
        }
        awaitRelay(origin, "completed")
    }

    private fun awaitRelay(origin: String, field: String) {
        val deadline = SystemClock.elapsedRealtime() + 8_000
        do {
            if (fixtureStatus(origin).getBoolean(field)) return
            SystemClock.sleep(100)
        } while (SystemClock.elapsedRealtime() < deadline)
        throw AssertionError("The habit relay did not report $field")
    }

    private fun fixtureStatus(origin: String): JSONObject = request(origin, "status", "GET") { connection ->
        check(connection.responseCode == 200) { "Could not read the habit relay status" }
        JSONObject(connection.inputStream.bufferedReader().use { it.readText() })
    }

    private fun post(origin: String, action: String) = request(origin, action, "POST") { connection ->
        check(connection.responseCode == 204) { "Could not update the habit relay" }
    }

    private fun <T> request(origin: String, action: String, method: String, read: (HttpURLConnection) -> T): T {
        val connection = URL("$origin/__habit_smoke/$action").openConnection(Proxy.NO_PROXY) as HttpURLConnection
        connection.requestMethod = method
        connection.instanceFollowRedirects = false
        connection.connectTimeout = 2_000
        connection.readTimeout = 4_000
        try {
            return read(connection)
        } finally {
            connection.disconnect()
        }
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
        const val SIMPLE_ID = "40000000-0000-4000-8000-000000000001"
        const val COMPOUND_ID = "40000000-0000-4000-8000-000000000002"
        const val TODAY_COUNT = "habit_count_2025-01-01"
        const val PART_MARK_DATE = "2025-01-02"
        const val PART_MARK_COUNT = "habit_count_$PART_MARK_DATE"
        const val NEIGHBOR_COUNT = "habit_count_2024-12-31"
        val DATES = listOf("2024-12-30", "2024-12-31", "2025-01-01", "2025-01-02", "2025-01-03", "2025-01-04", "2025-01-05")
    }
}
