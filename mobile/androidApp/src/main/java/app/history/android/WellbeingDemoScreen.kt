package app.history.android

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.Button
import androidx.compose.material3.DatePicker
import androidx.compose.material3.DatePickerDialog
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.SelectableDates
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
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.unit.dp
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneOffset

@Composable
internal fun WellbeingDemoScreen(modifier: Modifier, day: WellbeingDemoState, presenter: HistoryViewModel) {
    val entries = day.visibleEntries
    LazyColumn(
        modifier.testTag("wellbeing_list"),
        contentPadding = PaddingValues(16.dp),
        verticalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        item {
            WellbeingDate(day, onSelect = presenter::selectWellbeingDate)
        }
        item {
            Text(stringResource(R.string.wellbeing_new_entry), style = MaterialTheme.typography.titleMedium)
            WellbeingRating(
                title = stringResource(R.string.wellbeing_mood),
                tag = "wellbeing_mood",
                value = day.mood,
                enabled = day.canEdit,
                onSelect = presenter::selectWellbeingMood,
            )
            WellbeingRating(
                title = stringResource(R.string.wellbeing_energy),
                tag = "wellbeing_energy",
                value = day.energy,
                enabled = day.canEdit,
                onSelect = presenter::selectWellbeingEnergy,
            )
        }
        item {
            WellbeingSave(day, onSave = presenter::saveWellbeing, onRetry = presenter::retryWellbeing)
        }
        item {
            Text(stringResource(R.string.wellbeing_entries), style = MaterialTheme.typography.titleMedium)
        }
        items(entries, key = { it.id }) { entry ->
            Column(
                Modifier.fillMaxWidth().testTag("wellbeing_entry_${entry.id}"),
                verticalArrangement = Arrangement.spacedBy(4.dp),
            ) {
                entry.mood?.let {
                    Text(
                        stringResource(R.string.wellbeing_mood_value, it),
                        Modifier.testTag("wellbeing_mood_${entry.id}"),
                    )
                }
                entry.energy?.let {
                    Text(
                        stringResource(R.string.wellbeing_energy_value, it),
                        Modifier.testTag("wellbeing_energy_${entry.id}"),
                    )
                }
                HorizontalDivider()
            }
        }
        item {
            val error = day.readError
            when {
                day.loading -> LinearProgressIndicator(Modifier.fillMaxWidth().testTag("wellbeing_loading"))
                error != null -> Column {
                    Text(stringResource(error), Modifier.testTag("wellbeing_read_error"))
                    TextButton(
                        onClick = presenter::loadWellbeing,
                        enabled = !day.saving,
                        modifier = Modifier.testTag("wellbeing_read_retry"),
                    ) {
                        Text(stringResource(R.string.wellbeing_read_retry))
                    }
                }
                day.nextAfter != null -> TextButton(
                    onClick = presenter::loadWellbeing,
                    enabled = !day.saving,
                    modifier = Modifier.testTag("wellbeing_more"),
                ) {
                    Text(stringResource(R.string.wellbeing_more))
                }
                day.loaded && entries.isEmpty() -> Text(
                    stringResource(R.string.wellbeing_empty),
                    Modifier.testTag("wellbeing_empty"),
                )
            }
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun WellbeingDate(day: WellbeingDemoState, onSelect: (LocalDate) -> Unit) {
    val today = LocalDate.now()
    var pickerOpen by remember { mutableStateOf(false) }
    val previousLabel = stringResource(R.string.wellbeing_previous_day)
    val nextLabel = stringResource(R.string.wellbeing_next_day)
    Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
        TextButton(
            onClick = { onSelect(day.date.minusDays(1)) },
            enabled = day.canEdit && day.date != LocalDate.of(1, 1, 1),
            modifier = Modifier.testTag("wellbeing_previous_day").semantics { contentDescription = previousLabel },
        ) { Text("‹") }
        TextButton(
            onClick = { pickerOpen = true },
            enabled = day.canEdit,
            modifier = Modifier.weight(1f).testTag("wellbeing_day"),
        ) { Text(day.date.toString()) }
        TextButton(
            onClick = { onSelect(day.date.plusDays(1)) },
            enabled = day.canEdit && day.date.isBefore(today),
            modifier = Modifier.testTag("wellbeing_next_day").semantics { contentDescription = nextLabel },
        ) { Text("›") }
    }

    if (pickerOpen && day.canEdit) {
        val lastDateMillis = today.atStartOfDay(ZoneOffset.UTC).toInstant().toEpochMilli()
        val selectableDays = remember(lastDateMillis) {
            object : SelectableDates {
                override fun isSelectableDate(utcTimeMillis: Long): Boolean = utcTimeMillis <= lastDateMillis
            }
        }
        val picker = rememberDatePickerState(
            initialSelectedDateMillis = day.date.atStartOfDay(ZoneOffset.UTC).toInstant().toEpochMilli(),
            yearRange = 1..today.year,
            selectableDates = selectableDays,
        )
        DatePickerDialog(
            onDismissRequest = { pickerOpen = false },
            confirmButton = {
                TextButton(
                    onClick = {
                        pickerOpen = false
                        val millis = picker.selectedDateMillis ?: return@TextButton
                        onSelect(Instant.ofEpochMilli(millis).atOffset(ZoneOffset.UTC).toLocalDate())
                    },
                    enabled = picker.selectedDateMillis != null,
                ) {
                    Text(stringResource(R.string.wellbeing_date_select))
                }
            },
            dismissButton = {
                TextButton(onClick = { pickerOpen = false }) {
                    Text(stringResource(R.string.wellbeing_cancel))
                }
            },
        ) { DatePicker(picker) }
    }
}

@Composable
private fun WellbeingRating(title: String, tag: String, value: Int?, enabled: Boolean, onSelect: (Int?) -> Unit) {
    var expanded by remember { mutableStateOf(false) }
    Box {
        TextButton(
            onClick = { expanded = true },
            enabled = enabled,
            modifier = Modifier.fillMaxWidth().testTag(tag),
        ) {
            Text(title, Modifier.weight(1f))
            Text(value?.toString() ?: stringResource(R.string.wellbeing_not_set))
        }
        DropdownMenu(expanded = expanded && enabled, onDismissRequest = { expanded = false }) {
            if (value != null) {
                DropdownMenuItem(
                    text = { Text(stringResource(R.string.wellbeing_clear)) },
                    onClick = {
                        expanded = false
                        onSelect(null)
                    },
                    modifier = Modifier.testTag("${tag}_clear"),
                )
            }
            for (score in 1..10) {
                DropdownMenuItem(
                    text = { Text(score.toString()) },
                    onClick = {
                        expanded = false
                        onSelect(score)
                    },
                    modifier = Modifier.testTag("${tag}_$score"),
                )
            }
        }
    }
}

@Composable
private fun WellbeingSave(day: WellbeingDemoState, onSave: () -> Unit, onRetry: () -> Unit) {
    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
        if (day.phase is WellbeingSavePhase.Unconfirmed) {
            Text(stringResource(R.string.wellbeing_unconfirmed), Modifier.testTag("wellbeing_unconfirmed"))
            Button(onClick = onRetry, enabled = !day.loading, modifier = Modifier.testTag("wellbeing_retry")) {
                Text(stringResource(R.string.wellbeing_retry))
            }
        } else {
            Button(onClick = onSave, enabled = day.canSave, modifier = Modifier.testTag("wellbeing_save")) {
                Text(stringResource(R.string.wellbeing_save))
            }
        }
        if (day.saving) {
            Text(stringResource(R.string.wellbeing_saving), Modifier.testTag("wellbeing_saving"))
        }
        val feedback = day.feedback
        if (feedback != null) {
            Text(
                stringResource(feedback),
                if (feedback == R.string.wellbeing_saved) Modifier.testTag("wellbeing_saved") else Modifier,
            )
        }
    }
}
