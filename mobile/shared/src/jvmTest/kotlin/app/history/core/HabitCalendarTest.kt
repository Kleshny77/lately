package app.history.core

import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNotNull
import kotlin.test.assertNull

class HabitCalendarTest {
    @Test
    fun selectedCellsOpenTheLeapYearMonthAndWeek() {
        expectWindow(HabitCalendarScale.YEAR, "2024-08-11", "2024-01-01", "2024-12-31", HabitHistoryGrouping.MONTH)
        expectWindow(HabitCalendarScale.MONTH, "2024-02-01", "2024-02-01", "2024-02-29", HabitHistoryGrouping.WEEK)
        expectWindow(HabitCalendarScale.WEEK, "2024-02-29", "2024-02-26", "2024-03-03", HabitHistoryGrouping.DAY)
        expectWindow(HabitCalendarScale.MONTH, "2025-02-16", "2025-02-01", "2025-02-28", HabitHistoryGrouping.WEEK)
        expectWindow(HabitCalendarScale.MONTH, "2000-02-29", "2000-02-01", "2000-02-29", HabitHistoryGrouping.WEEK)
    }

    @Test
    fun sundayAndMondayBelongToDifferentWeeks() {
        expectWindow(HabitCalendarScale.WEEK, "2024-03-03", "2024-02-26", "2024-03-03", HabitHistoryGrouping.DAY)
        expectWindow(HabitCalendarScale.WEEK, "2024-03-04", "2024-03-04", "2024-03-10", HabitHistoryGrouping.DAY)
    }

    @Test
    fun currentWeekUsesTheSuppliedDateAcrossTheNewYear() {
        expectWindow(HabitCalendarScale.WEEK, "2020-02-29", "2020-02-24", "2020-03-01", HabitHistoryGrouping.DAY)
        val current = assertNotNull(HabitCalendar.currentWeek("2025-01-01"))
        assertEquals(HabitCalendarWindow(HabitCalendarScale.WEEK, "2024-12-30", "2025-01-05"), current)
        assertEquals(HabitHistoryGrouping.DAY, current.grouping)
        assertEquals(
            HabitCalendarWindow(HabitCalendarScale.WEEK, "2025-01-06", "2025-01-12"),
            HabitCalendar.currentWeek("2025-01-06"),
        )
    }

    @Test
    fun supportsTheFirstAndLastApiYearsAndCapsTheFinalWeek() {
        expectWindow(HabitCalendarScale.YEAR, "0001-01-01", "0001-01-01", "0001-12-31", HabitHistoryGrouping.MONTH)
        expectWindow(HabitCalendarScale.MONTH, "0001-02-28", "0001-02-01", "0001-02-28", HabitHistoryGrouping.WEEK)
        expectWindow(HabitCalendarScale.WEEK, "0001-01-01", "0001-01-01", "0001-01-07", HabitHistoryGrouping.DAY)
        expectWindow(HabitCalendarScale.YEAR, "9999-12-31", "9999-01-01", "9999-12-31", HabitHistoryGrouping.MONTH)
        expectWindow(HabitCalendarScale.MONTH, "9999-12-31", "9999-12-01", "9999-12-31", HabitHistoryGrouping.WEEK)
        expectWindow(HabitCalendarScale.WEEK, "9999-12-31", "9999-12-27", "9999-12-31", HabitHistoryGrouping.DAY)
    }

    @Test
    fun rejectsImpossibleDatesAndNoncanonicalFormats() {
        for (invalid in listOf(
            "1900-02-29", "2025-02-29", "2024-02-30", "2024-00-01", "2024-01-00",
            "2024-2-29", "2024-02-9", " 2024-02-29", "2024-02-29\n", "2024-02-29T00:00:00",
            "２０２４-０２-２９", "2024/02/29", "0000-12-31", "-0001-01-01", "10000-01-01", "+10000-01-01",
        )) {
            for (scale in HabitCalendarScale.entries) {
                assertNull(HabitCalendar.window(scale, invalid), "accepted $invalid for $scale")
            }
        }
        assertNull(HabitCalendar.currentWeek("2024-02-30"))
    }

    private fun expectWindow(
        scale: HabitCalendarScale,
        anchor: String,
        from: String,
        to: String,
        grouping: HabitHistoryGrouping,
    ) {
        val window = assertNotNull(HabitCalendar.window(scale, anchor))
        assertEquals(HabitCalendarWindow(scale, from, to), window)
        assertEquals(grouping, window.grouping)
    }
}
