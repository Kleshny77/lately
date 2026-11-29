package app.history.core

import kotlinx.datetime.DateTimeUnit
import kotlinx.datetime.DayOfWeek
import kotlinx.datetime.LocalDate
import kotlinx.datetime.parseOrNull
import kotlinx.datetime.plus
import kotlinx.datetime.previousOrSame
import kotlinx.datetime.yearMonth

enum class HabitCalendarScale(internal val grouping: HabitHistoryGrouping) {
    YEAR(HabitHistoryGrouping.MONTH),
    MONTH(HabitHistoryGrouping.WEEK),
    WEEK(HabitHistoryGrouping.DAY),
}

data class HabitCalendarWindow(
    val scale: HabitCalendarScale,
    val from: String,
    val to: String,
) {
    val grouping: HabitHistoryGrouping get() = scale.grouping
}

object HabitCalendar {
    /** Uses a selected cell's calendar date to compute an inclusive request range. */
    fun window(scale: HabitCalendarScale, anchor: String): HabitCalendarWindow? {
        val date = parseHabitCalendarDate(anchor) ?: return null

        val (first, last) = when (scale) {
            HabitCalendarScale.YEAR -> LocalDate(date.year, 1, 1) to LocalDate(date.year, 12, 31)
            HabitCalendarScale.MONTH -> {
                val month = date.yearMonth
                month.firstDay to month.lastDay
            }
            HabitCalendarScale.WEEK -> {
                val monday = date.previousOrSame(DayOfWeek.MONDAY)
                monday to minOf(monday.plus(6, DateTimeUnit.DAY), lastApiDate)
            }
        }
        return HabitCalendarWindow(scale, first.toString(), last.toString())
    }

    /** The caller supplies today's date in its chosen time zone. */
    fun currentWeek(today: String): HabitCalendarWindow? = window(HabitCalendarScale.WEEK, today)
}

internal fun parseHabitCalendarDate(input: String): LocalDate? {
    if (input.length != 10) return null
    return LocalDate.parseOrNull(input)?.takeIf { it.year in 1..9999 && it.toString() == input }
}

private val lastApiDate = LocalDate(9999, 12, 31)
