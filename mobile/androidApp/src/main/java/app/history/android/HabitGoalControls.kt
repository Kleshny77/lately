package app.history.android

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.DatePicker
import androidx.compose.material3.DatePickerDialog
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.rememberDatePickerState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneOffset

@Composable
internal fun HabitGoalControls(editor: HabitGoalEditor, canWrite: Boolean, presenter: HistoryViewModel) {
    val focus = LocalFocusManager.current
    val canEdit = editor.canEdit && canWrite
    Column(
        Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 8.dp),
        verticalArrangement = Arrangement.spacedBy(4.dp),
    ) {
        Text(stringResource(R.string.habit_goal_effective_date))
        HabitGoalDate(editor.date, canEdit, presenter::selectHabitGoalDate)
        OutlinedTextField(
            value = editor.count,
            onValueChange = presenter::changeHabitGoalCount,
            modifier = Modifier.fillMaxWidth().testTag("habit_goal_count"),
            label = { Text(stringResource(R.string.habit_goal_times_per_day)) },
            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number),
            singleLine = true,
            enabled = canEdit,
        )
        HabitGoalFeedback(editor, canWrite, presenter::checkHabitGoal)
        if (editor.canEdit) {
            Row {
                TextButton(
                    onClick = {
                        focus.clearFocus()
                        presenter.updateHabitGoal(clear = false)
                    },
                    enabled = canEdit && editor.timesPerDay != null,
                    modifier = Modifier.testTag("habit_goal_save"),
                ) { Text(stringResource(R.string.habit_goal_save)) }
                TextButton(
                    onClick = {
                        focus.clearFocus()
                        presenter.updateHabitGoal(clear = true)
                    },
                    enabled = canEdit,
                    modifier = Modifier.testTag("habit_goal_remove"),
                ) { Text(stringResource(R.string.habit_goal_remove)) }
            }
        }
        TextButton(
            onClick = presenter::closeHabitGoal,
            enabled = !editor.requestRunning,
            modifier = Modifier.testTag("habit_goal_close"),
        ) { Text(stringResource(R.string.habit_goal_close)) }
    }
}

@Composable
private fun HabitGoalFeedback(editor: HabitGoalEditor, canRead: Boolean, checkGoal: () -> Unit) {
    when (val phase = editor.phase) {
        HabitGoalPhase.Editing -> Unit
        HabitGoalPhase.Saving, HabitGoalPhase.Reading ->
            LinearProgressIndicator(Modifier.fillMaxWidth().testTag("habit_goal_progress"))
        HabitGoalPhase.Saved -> Text(
            stringResource(R.string.habit_goal_saved, editor.date.toString()),
            Modifier.testTag("habit_goal_saved"),
        )
        is HabitGoalPhase.Observed -> {
            val date = editor.date.toString()
            Text(
                if (phase.count == null) stringResource(R.string.habit_goal_observed_none, date)
                else stringResource(R.string.habit_goal_observed_value, date, phase.count),
                Modifier.testTag("habit_goal_observed"),
            )
        }
        is HabitGoalPhase.Rejected -> Text(stringResource(phase.message), Modifier.testTag("habit_goal_error"))
        HabitGoalPhase.Unconfirmed, is HabitGoalPhase.ReadFailed -> {
            val message = when {
                phase == HabitGoalPhase.Unconfirmed -> stringResource(R.string.habit_goal_unconfirmed)
                phase is HabitGoalPhase.ReadFailed && phase.writeConfirmed ->
                    stringResource(R.string.habit_goal_saved_refresh_failed, editor.date.toString())
                else -> stringResource(R.string.habit_goal_check_failed)
            }
            Text(message, Modifier.testTag("habit_goal_check_message"))
            TextButton(
                onClick = checkGoal,
                enabled = canRead,
                modifier = Modifier.testTag("habit_goal_check"),
            ) { Text(stringResource(R.string.habit_goal_check)) }
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun HabitGoalDate(date: LocalDate, enabled: Boolean, onSelect: (LocalDate) -> Unit) {
    var pickerOpen by remember { mutableStateOf(false) }
    val previousLabel = stringResource(R.string.wellbeing_previous_day)
    val nextLabel = stringResource(R.string.wellbeing_next_day)
    Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
        TextButton(
            onClick = { onSelect(date.minusDays(1)) },
            enabled = enabled && date != LocalDate.of(1, 1, 1),
            modifier = Modifier.testTag("habit_goal_previous_day").semantics { contentDescription = previousLabel },
        ) { Text("‹") }
        TextButton(
            onClick = { pickerOpen = true },
            enabled = enabled,
            modifier = Modifier.weight(1f).testTag("habit_goal_date"),
        ) { Text(date.toString()) }
        TextButton(
            onClick = { onSelect(date.plusDays(1)) },
            enabled = enabled && date != LocalDate.of(9999, 12, 31),
            modifier = Modifier.testTag("habit_goal_next_day").semantics { contentDescription = nextLabel },
        ) { Text("›") }
    }

    if (pickerOpen && enabled) {
        val picker = rememberDatePickerState(
            initialSelectedDateMillis = date.atStartOfDay(ZoneOffset.UTC).toInstant().toEpochMilli(),
            yearRange = 1..9999,
        )
        DatePickerDialog(
            onDismissRequest = { pickerOpen = false },
            confirmButton = {
                TextButton(
                    onClick = {
                        val millis = picker.selectedDateMillis ?: return@TextButton
                        pickerOpen = false
                        onSelect(Instant.ofEpochMilli(millis).atOffset(ZoneOffset.UTC).toLocalDate())
                    },
                    enabled = picker.selectedDateMillis != null,
                ) { Text(stringResource(R.string.wellbeing_date_select)) }
            },
            dismissButton = {
                TextButton(onClick = { pickerOpen = false }) { Text(stringResource(R.string.wellbeing_cancel)) }
            },
        ) { DatePicker(picker) }
    }
}
