package app.history.android

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyListScope
import androidx.compose.foundation.lazy.grid.GridCells
import androidx.compose.foundation.lazy.grid.LazyVerticalGrid
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.ListItem
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedCard
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringArrayResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.unit.dp
import app.history.core.HabitCalendarScale
import app.history.core.HabitKind

@Composable
internal fun HabitDemoScreen(modifier: Modifier, habits: HabitDemoState, presenter: HistoryViewModel) {
    val week = habits.week
    val summary = habits.summary
    when {
        week != null -> HabitWeek(modifier, week, presenter)
        summary?.window?.scale == HabitCalendarScale.MONTH ->
            HabitMonth(modifier, summary, showYearButton = habits.summaries.size == 1, presenter)
        summary?.window?.scale == HabitCalendarScale.YEAR -> HabitYear(modifier, summary, presenter)
        else -> HabitList(modifier, habits, presenter)
    }
}

@Composable
private fun HabitList(modifier: Modifier, habits: HabitDemoState, presenter: HistoryViewModel) {
    LazyColumn(modifier.testTag("habit_list")) {
        val creation = habits.creation
        if (creation != null) {
            habitCreationEditor(creation, presenter)
        } else if (habits.canStartCreation) {
            item {
                TextButton(
                    onClick = { presenter.openHabitCreation(HabitKind.SIMPLE) },
                    modifier = Modifier.padding(horizontal = 16.dp).testTag("habit_create_open"),
                ) {
                    Text(stringResource(R.string.habit_create_open))
                }
            }
            item {
                TextButton(
                    onClick = { presenter.openHabitCreation(HabitKind.COMPOUND) },
                    modifier = Modifier.padding(horizontal = 16.dp).testTag("habit_create_compound_open"),
                ) {
                    Text(stringResource(R.string.habit_create_compound_open))
                }
            }
        }
        items(habits.items, key = { it.id }) { habit ->
            ListItem(
                modifier = Modifier.testTag("habit_item_${habit.id}")
                    .clickable(enabled = !habits.loading && creation == null) { presenter.openHabitWeek(habit.id) },
                headlineContent = { Text(habit.name) },
            )
            HorizontalDivider()
        }
        item {
            val error = habits.error
            when {
                habits.loading -> LinearProgressIndicator(Modifier.fillMaxWidth().testTag("habit_list_loading"))
                error != null -> HabitReadError(
                    error, "habit_list_error", "habit_list_retry",
                    retry = if (creation == null) presenter::loadHabitList else null,
                )
                habits.nextAfter != null -> TextButton(
                    onClick = presenter::loadHabitList,
                    enabled = habits.canLoad,
                    modifier = Modifier.fillMaxWidth().testTag("habit_more"),
                ) {
                    Text(stringResource(R.string.habit_more))
                }
                habits.loaded && habits.items.isEmpty() && creation == null ->
                    Text(stringResource(R.string.habit_empty), Modifier.padding(16.dp).testTag("habit_empty"))
            }
        }
    }
}

private fun LazyListScope.habitCreationEditor(draft: HabitCreationDraft, presenter: HistoryViewModel) {
    val compound = draft.kind == HabitKind.COMPOUND
    item {
        val tag = if (compound) "habit_create_compound_name" else "habit_create_name"
        OutlinedTextField(
            value = draft.name,
            onValueChange = presenter::changeHabitCreationName,
            modifier = Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 8.dp).testTag(tag),
            label = { Text(stringResource(R.string.habit_create_name)) },
            enabled = draft.canEdit,
            singleLine = true,
        )
    }
    if (compound) {
        itemsIndexed(draft.parts, key = { _, part -> "creation-part-${part.id}" }) { index, part ->
            Row(Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 4.dp)) {
                OutlinedTextField(
                    value = part.name,
                    onValueChange = { presenter.changeHabitCreationPart(part.id, it) },
                    modifier = Modifier.weight(1f).testTag("habit_create_compound_part_$index"),
                    label = { Text(stringResource(R.string.habit_create_compound_part, index + 1)) },
                    enabled = draft.canEdit,
                    singleLine = true,
                )
                TextButton(
                    onClick = { presenter.removeHabitCreationPart(part.id) },
                    enabled = draft.canEdit && draft.parts.size > 2,
                    modifier = Modifier.testTag("habit_create_compound_remove_part_$index"),
                ) {
                    Text(stringResource(R.string.habit_create_compound_remove_part))
                }
            }
        }
        item {
            TextButton(
                onClick = presenter::addHabitCreationPart,
                enabled = draft.canEdit,
                modifier = Modifier.padding(horizontal = 16.dp).testTag("habit_create_compound_add_part"),
            ) {
                Text(stringResource(R.string.habit_create_compound_add_part))
            }
        }
    }
    item { HabitCreationActions(draft, presenter) }
}

@Composable
private fun HabitCreationActions(draft: HabitCreationDraft, presenter: HistoryViewModel) {
    val focus = LocalFocusManager.current
    Column(Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 8.dp)) {
        when {
            draft.saving ->
                LinearProgressIndicator(Modifier.fillMaxWidth().testTag("habit_create_saving"))
            draft.pending != null -> {
                Text(stringResource(R.string.habit_create_unconfirmed), Modifier.testTag("habit_create_unconfirmed"))
                TextButton(onClick = presenter::retryHabitCreation, modifier = Modifier.testTag("habit_create_retry")) {
                    Text(stringResource(R.string.habit_create_retry))
                }
            }
            else -> {
                draft.error?.let { error ->
                    val tag = if (error == R.string.habit_create_id_reused) "habit_create_id_reused" else "habit_create_invalid"
                    Text(stringResource(error), Modifier.testTag(tag))
                }
                Row {
                    TextButton(
                        onClick = {
                            focus.clearFocus()
                            presenter.saveHabitCreation()
                        },
                        enabled = draft.canSave,
                        modifier = Modifier.testTag("habit_create_save"),
                    ) {
                        Text(stringResource(R.string.habit_create_save))
                    }
                    TextButton(
                        onClick = {
                            focus.clearFocus()
                            presenter.cancelHabitCreation()
                        },
                        modifier = Modifier.testTag("habit_create_cancel"),
                    ) {
                        Text(stringResource(R.string.diary_entry_cancel))
                    }
                }
            }
        }
    }
}

@Composable
private fun HabitWeek(modifier: Modifier, week: HabitWeekState, presenter: HistoryViewModel) {
    Column(modifier) {
        if (week.isCurrent) {
            TextButton(
                onClick = presenter::openHabitMonth,
                enabled = week.canOpenMonth,
                modifier = Modifier.padding(horizontal = 16.dp).testTag("habit_month_open"),
            ) {
                Text(stringResource(R.string.habit_month_open))
            }
        } else {
            CurrentHabitWeekButton("habit_selected_week_current", presenter::returnToCurrentHabitWeek)
            week.window?.let {
                HabitRange(
                    it.from, it.to,
                    Modifier.padding(horizontal = 16.dp, vertical = 8.dp).testTag("habit_selected_week_range"),
                )
            }
        }
        HabitWeekDays(Modifier.weight(1f).fillMaxWidth(), week, presenter)
    }
}

@Composable
private fun HabitWeekDays(modifier: Modifier, week: HabitWeekState, presenter: HistoryViewModel) {
    LazyColumn(modifier.testTag("habit_week_${week.habit.id}")) {
        val error = week.error
        if (week.habit.kind == HabitKind.SIMPLE && (week.canMark || week.mark != null)) {
            item { HabitMarkControls(week, presenter) }
        }
        val goalEditor = week.goalEditor
        if (goalEditor != null) {
            item { HabitGoalControls(goalEditor, week.canUseGoalEditor, presenter) }
        } else if (week.canOpenGoal) {
            item {
                TextButton(
                    onClick = presenter::openHabitGoal,
                    modifier = Modifier.padding(horizontal = 16.dp).testTag("habit_goal_open"),
                ) {
                    Text(stringResource(R.string.habit_goal_open))
                }
            }
        }
        val parts = week.parts
        if (parts != null) {
            habitParts(week.habit.id, parts, presenter)
        } else if (week.canOpenParts) {
            item {
                TextButton(
                    onClick = { presenter.openHabitParts(week.habit.id) },
                    modifier = Modifier.padding(horizontal = 16.dp).testTag("habit_parts_open"),
                ) {
                    Text(stringResource(R.string.habit_parts_open))
                }
            }
        }
        when {
            week.loading -> item {
                LinearProgressIndicator(Modifier.fillMaxWidth().testTag("habit_week_loading"))
            }
            error == R.string.habit_week_unavailable -> item {
                Text(
                    stringResource(R.string.habit_week_unavailable),
                    Modifier.padding(16.dp).testTag("habit_week_unavailable"),
                )
            }
            error != null -> item {
                HabitReadError(
                    error, "habit_week_error", "habit_week_retry",
                    retry = if (week.window == null) null else presenter::loadHabitWeek,
                )
            }
            else -> items(week.days, key = { it.firstDay }) { day ->
                val date = day.firstDay
                Column(Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 10.dp)) {
                    Text(date, Modifier.testTag("habit_day_$date"), style = MaterialTheme.typography.titleSmall)
                    HabitDayValue(R.string.habit_count, day.completedCount.toString(), "habit_count_$date")
                    day.goalTotal?.let { goal ->
                        HabitDayValue(R.string.habit_goal, goal, "habit_goal_$date")
                    }
                }
                HorizontalDivider()
            }
        }
    }
}

@Composable
private fun HabitMonth(
    modifier: Modifier,
    month: HabitSummaryState,
    showYearButton: Boolean,
    presenter: HistoryViewModel,
) {
    Column(modifier) {
        Row {
            CurrentHabitWeekButton("habit_month_current", presenter::returnToCurrentHabitWeek)
            if (showYearButton) {
                TextButton(
                    onClick = presenter::openHabitYear,
                    enabled = !month.loading,
                    modifier = Modifier.testTag("habit_year_open"),
                ) {
                    Text(stringResource(R.string.habit_year_open))
                }
            }
        }
        HabitRange(
            month.window.from, month.window.to,
            Modifier.padding(horizontal = 16.dp, vertical = 8.dp).testTag("habit_month_range"),
        )
        LazyColumn(Modifier.weight(1f).fillMaxWidth().testTag("habit_month")) {
            val error = month.error
            when {
                month.loading -> item {
                    LinearProgressIndicator(Modifier.fillMaxWidth().testTag("habit_month_loading"))
                }
                error == R.string.habit_week_unavailable -> item {
                    Text(
                        stringResource(R.string.habit_week_unavailable),
                        Modifier.padding(16.dp).testTag("habit_month_unavailable"),
                    )
                }
                error != null -> item {
                    HabitReadError(error, "habit_month_error", "habit_month_retry", presenter::loadHabitSummary)
                }
                else -> items(month.periods, key = { it.firstDay }) { week ->
                    val firstDay = week.firstDay
                    Column(
                        Modifier.fillMaxWidth().testTag("habit_month_week_$firstDay")
                            .clickable(role = Role.Button) { presenter.openHabitMonthWeek(firstDay) }
                            .padding(horizontal = 16.dp, vertical = 10.dp),
                    ) {
                        HabitRange(firstDay, week.lastDay, Modifier.testTag("habit_month_week_range_$firstDay"))
                        HabitDayValue(R.string.habit_count, week.completedCount.toString(), "habit_month_week_count_$firstDay")
                        week.goalTotal?.let { goal ->
                            HabitDayValue(R.string.habit_goal, goal, "habit_month_week_goal_$firstDay")
                        }
                    }
                    HorizontalDivider()
                }
            }
        }
    }
}

@Composable
private fun HabitYear(modifier: Modifier, year: HabitSummaryState, presenter: HistoryViewModel) {
    val monthNames = stringArrayResource(R.array.habit_month_names)
    Column(modifier) {
        CurrentHabitWeekButton("habit_year_current", presenter::returnToCurrentHabitWeek)
        HabitRange(
            year.window.from, year.window.to,
            Modifier.padding(horizontal = 16.dp, vertical = 8.dp).testTag("habit_year_range"),
        )
        val error = year.error
        when {
            year.loading -> LinearProgressIndicator(Modifier.fillMaxWidth().testTag("habit_year_loading"))
            error == R.string.habit_week_unavailable -> Text(
                stringResource(R.string.habit_week_unavailable),
                Modifier.padding(16.dp).testTag("habit_year_unavailable"),
            )
            error != null -> HabitReadError(error, "habit_year_error", "habit_year_retry", presenter::loadHabitSummary)
            else -> LazyVerticalGrid(
                columns = GridCells.Fixed(2),
                modifier = Modifier.weight(1f).fillMaxWidth().testTag("habit_year_grid"),
                contentPadding = PaddingValues(horizontal = 16.dp, vertical = 8.dp),
                horizontalArrangement = Arrangement.spacedBy(8.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                items(year.periods.size, key = { year.periods[it].firstDay }) { index ->
                    val month = year.periods[index]
                    val firstDay = month.firstDay
                    OutlinedCard(
                        onClick = { presenter.openHabitYearMonth(firstDay) },
                        modifier = Modifier.fillMaxWidth().heightIn(min = 96.dp)
                            .testTag("habit_year_month_$firstDay").semantics { role = Role.Button },
                    ) {
                        Column(Modifier.padding(12.dp)) {
                            Text(
                                monthNames[index],
                                Modifier.testTag("habit_year_month_name_$firstDay"),
                                style = MaterialTheme.typography.titleSmall,
                            )
                            HabitDayValue(R.string.habit_count, month.completedCount.toString(), "habit_year_month_count_$firstDay")
                            month.goalTotal?.let { goal ->
                                HabitDayValue(R.string.habit_goal, goal, "habit_year_month_goal_$firstDay")
                            }
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun CurrentHabitWeekButton(tag: String, onClick: () -> Unit) {
    TextButton(onClick = onClick, modifier = Modifier.padding(horizontal = 16.dp).testTag(tag)) {
        Text(stringResource(R.string.habit_week_current))
    }
}

@Composable
private fun HabitRange(firstDay: String, lastDay: String, modifier: Modifier) {
    Text(stringResource(R.string.habit_range, firstDay, lastDay), modifier, style = MaterialTheme.typography.titleSmall)
}

private fun LazyListScope.habitParts(habitId: String, parts: HabitPartsState, presenter: HistoryViewModel) {
    item {
        Column(Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 8.dp)) {
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(
                    stringResource(R.string.habit_parts),
                    modifier = Modifier.testTag("habit_parts"),
                    style = MaterialTheme.typography.titleSmall,
                )
                Text(parts.date, Modifier.testTag("habit_parts_date"))
            }
            TextButton(
                onClick = { presenter.closeHabitParts(habitId) },
                modifier = Modifier.testTag("habit_parts_close"),
            ) {
                Text(stringResource(R.string.habit_parts_close))
            }
        }
    }
    val mark = parts.mark
    if (mark != null) {
        item { HabitPartMarkControls(habitId, mark, presenter) }
    }
    val day = parts.day
    val error = parts.error
    when {
        parts.loading -> item {
            LinearProgressIndicator(Modifier.fillMaxWidth().testTag("habit_parts_loading"))
        }
        error == R.string.habit_parts_unavailable -> item {
            Text(
                stringResource(R.string.habit_parts_unavailable),
                Modifier.padding(16.dp).testTag("habit_parts_unavailable"),
            )
        }
        error != null -> item {
            val errorTag = if (error == R.string.habit_parts_offline) "habit_parts_offline" else "habit_parts_error"
            HabitReadError(error, errorTag, "habit_parts_reload") { presenter.reloadHabitParts(habitId) }
        }
        day != null -> {
            if (day.goal == null) {
                item {
                    Text(
                        stringResource(R.string.habit_parts_not_started),
                        Modifier.padding(16.dp).testTag("habit_parts_not_started"),
                    )
                }
            }
            items(day.parts, key = { "part_${it.id}" }) { part ->
                Column(Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 8.dp)) {
                    Text(part.name, Modifier.testTag("habit_part_${part.id}"))
                    if (part.completed) {
                        Text(
                            stringResource(R.string.habit_part_completed),
                            Modifier.testTag("habit_part_completed_${part.id}"),
                        )
                    } else if (parts.canMark) {
                        TextButton(
                            onClick = { presenter.markHabitPart(habitId, part.id) },
                            modifier = Modifier.testTag("habit_part_mark_${part.id}"),
                        ) {
                            Text(stringResource(R.string.habit_part_mark))
                        }
                    }
                }
                HorizontalDivider()
            }
        }
    }
}

@Composable
private fun HabitPartMarkControls(habitId: String, mark: HabitPartMarkState, presenter: HistoryViewModel) {
    Column(Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 8.dp)) {
        when (mark) {
            is HabitPartMarkState.Saving ->
                LinearProgressIndicator(Modifier.fillMaxWidth().testTag("habit_part_mark_saving"))
            is HabitPartMarkState.Unconfirmed -> {
                Text(stringResource(R.string.habit_mark_unconfirmed), Modifier.testTag("habit_part_mark_unconfirmed"))
                TextButton(
                    onClick = { presenter.retryHabitPartMark(habitId) },
                    modifier = Modifier.testTag("habit_part_mark_retry"),
                ) {
                    Text(stringResource(R.string.habit_mark_retry))
                }
            }
            is HabitPartMarkState.Refreshing, is HabitPartMarkState.RefreshFailed, HabitPartMarkState.Saved -> {
                Text(stringResource(R.string.habit_mark_saved), Modifier.testTag("habit_part_mark_saved"))
                when (mark) {
                    is HabitPartMarkState.Refreshing ->
                        LinearProgressIndicator(Modifier.fillMaxWidth().testTag("habit_part_mark_refreshing"))
                    is HabitPartMarkState.RefreshFailed -> {
                        Text(
                            stringResource(R.string.habit_part_mark_refresh_failed),
                            Modifier.testTag("habit_part_mark_refresh_failed"),
                        )
                        TextButton(
                            onClick = { presenter.reloadAfterHabitPartMark(habitId) },
                            modifier = Modifier.testTag("habit_part_mark_reload"),
                        ) {
                            Text(stringResource(R.string.habit_part_mark_reload))
                        }
                    }
                    else -> Unit
                }
            }
            is HabitPartMarkState.Rejected -> Text(stringResource(mark.message), Modifier.testTag("habit_part_mark_error"))
        }
    }
}

@Composable
private fun HabitMarkControls(week: HabitWeekState, presenter: HistoryViewModel) {
    Column(Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 8.dp)) {
        when (val mark = week.mark) {
            is HabitMarkState.Saving ->
                LinearProgressIndicator(Modifier.fillMaxWidth().testTag("habit_mark_saving"))
            is HabitMarkState.Unconfirmed -> {
                Text(stringResource(R.string.habit_mark_unconfirmed), Modifier.testTag("habit_mark_unconfirmed"))
                TextButton(
                    onClick = { presenter.retryHabitMark(week.habit.id) },
                    modifier = Modifier.testTag("habit_mark_retry"),
                ) {
                    Text(stringResource(R.string.habit_mark_retry))
                }
            }
            HabitMarkState.Refreshing, HabitMarkState.RefreshFailed, HabitMarkState.Saved -> {
                Text(stringResource(R.string.habit_mark_saved), Modifier.testTag("habit_mark_saved"))
                when (mark) {
                    HabitMarkState.Refreshing ->
                        LinearProgressIndicator(Modifier.fillMaxWidth().testTag("habit_mark_refreshing"))
                    HabitMarkState.RefreshFailed -> {
                        Text(
                            stringResource(R.string.habit_mark_refresh_failed),
                            Modifier.testTag("habit_mark_refresh_failed"),
                        )
                        TextButton(
                            onClick = { presenter.reloadAfterHabitMark(week.habit.id) },
                            modifier = Modifier.testTag("habit_mark_reload"),
                        ) {
                            Text(stringResource(R.string.habit_mark_reload))
                        }
                    }
                    else -> Unit
                }
            }
            is HabitMarkState.Rejected -> Text(stringResource(mark.message), Modifier.testTag("habit_mark_error"))
            null -> Unit
        }
        if (week.canMark) {
            TextButton(
                onClick = { presenter.markHabitToday(week.habit.id) },
                modifier = Modifier.testTag("habit_mark"),
            ) {
                Text(stringResource(R.string.habit_mark))
            }
        }
    }
}

@Composable
private fun HabitDayValue(label: Int, value: String, tag: String) {
    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        Text(stringResource(label))
        Text(value, Modifier.testTag(tag))
    }
}

@Composable
private fun HabitReadError(error: Int, errorTag: String, retryTag: String, retry: (() -> Unit)?) {
    Column(Modifier.padding(16.dp)) {
        val tag = if (error == R.string.habit_offline) "habit_offline" else errorTag
        Text(stringResource(error), Modifier.testTag(tag))
        if (retry != null) {
            TextButton(onClick = retry, modifier = Modifier.testTag(retryTag)) {
                Text(stringResource(R.string.habit_retry))
            }
        }
    }
}
