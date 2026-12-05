package app.history.android

import android.content.ActivityNotFoundException
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.selection.selectableGroup
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.RadioButton
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.unit.dp
import androidx.health.connect.client.PermissionController
import androidx.lifecycle.compose.LifecycleResumeEffect
import app.history.core.FoodDayContext
import app.history.core.FoodDayContextResult
import java.time.Instant
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import kotlinx.coroutines.Job
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.launch

private val bedtimePattern = Regex("(?:[01][0-9]|2[0-3]):[0-5][0-9]")

@Composable
internal fun FoodDaySleepControls(
    day: FoodDayDemoState,
    saveSettings: (FoodDayContext, String, String?) -> Unit,
    saveBoundary: (FoodDayContext, String?) -> Unit,
) {
    day.feedback?.let { feedback ->
        Text(stringResource(feedback), modifier = Modifier.testTag("food_day_save_status"))
    }

    val context = (day.contextResult as? FoodDayContextResult.Loaded)?.context
    if (context == null) {
        if (day.contextResult != null) {
            Text(stringResource(R.string.food_day_settings_error))
        }
        return
    }

    key(context) {
        var timeZone by remember { mutableStateOf(context.settings?.timeZone ?: ZoneId.systemDefault().id) }
        var bedtime by remember { mutableStateOf(context.settings?.bedtime.orEmpty()) }
        val zoneInput = timeZone.trim()
        val bedtimeInput = bedtime.trim().ifEmpty { null }
        val zoneValid = zoneInput in ZoneId.getAvailableZoneIds()
        val bedtimeValid = bedtimeInput == null || bedtimePattern.matches(bedtimeInput)
        val settingsChanged = zoneInput != context.settings?.timeZone || bedtimeInput != context.settings?.bedtime

        HorizontalDivider()
        Text(stringResource(R.string.food_day_settings_title), style = MaterialTheme.typography.titleMedium)
        OutlinedTextField(
            value = timeZone,
            onValueChange = { timeZone = it },
            label = { Text(stringResource(R.string.food_day_settings_time_zone)) },
            placeholder = { Text("Europe/Moscow") },
            singleLine = true,
            enabled = !day.saving,
            isError = zoneInput.isNotEmpty() && !zoneValid,
            modifier = Modifier.fillMaxWidth().testTag("food_day_time_zone"),
        )
        OutlinedTextField(
            value = bedtime,
            onValueChange = { bedtime = it },
            label = { Text(stringResource(R.string.food_day_settings_bedtime)) },
            supportingText = { Text(stringResource(R.string.food_day_settings_bedtime_hint)) },
            singleLine = true,
            enabled = !day.saving,
            isError = !bedtimeValid,
            modifier = Modifier.fillMaxWidth().testTag("food_day_bedtime"),
        )
        Button(
            onClick = { saveSettings(context, zoneInput, bedtimeInput) },
            enabled = !day.saving && zoneValid && bedtimeValid && settingsChanged,
            modifier = Modifier.testTag("food_day_save_settings"),
        ) { Text(stringResource(R.string.food_day_settings_save)) }

        val configuredZone = context.settings?.timeZone
        if (configuredZone != null) {
            val zone = runCatching { ZoneId.of(configuredZone) }.getOrNull()
            if (zone != null) {
                FoodDaySleepChoice(day, context, zone) { start -> saveBoundary(context, start) }
            } else {
                Text(stringResource(R.string.food_day_settings_zone_unavailable))
            }
        }
    }
}

@Composable
private fun FoodDaySleepChoice(
    day: FoodDayDemoState,
    context: FoodDayContext,
    zone: ZoneId,
    saveBoundary: (String?) -> Unit,
) {
    val application = LocalContext.current.applicationContext
    val reader = remember(application) { HealthConnectSleepReader(application) }
    val scope = rememberCoroutineScope()
    var readJob by remember { mutableStateOf<Job?>(null) }
    var readResult by remember { mutableStateOf<SleepReadResult?>(null) }
    var selected by remember { mutableStateOf<Instant?>(null) }
    var withdrawing by remember { mutableStateOf(false) }

    fun read() {
        readJob?.cancel()
        selected = null
        readResult = SleepReadResult.Loading
        readJob = scope.launch {
            val result = reader.read(day.date, zone)
            ensureActive()
            readResult = result
        }
    }

    val permission = HealthConnectSleepReader.readPermission
    val contract = remember { PermissionController.createRequestPermissionResultContract() }
    val launcher = rememberLauncherForActivityResult(contract) { granted ->
        if (permission in granted) read() else readResult = SleepReadResult.AccessNeeded
    }
    LifecycleResumeEffect(reader) {
        onPauseOrDispose {
            readJob?.cancel()
            readResult = null
            selected = null
        }
    }

    val locale = LocalConfiguration.current.locales[0]
    val timeLabel = remember(locale, zone) { DateTimeFormatter.ofPattern("d MMM, HH:mm XXX", locale).withZone(zone) }
    val savedStart = context.boundary.startsAt?.let { Instant.parse(it) }
    HorizontalDivider()
    Text(stringResource(R.string.food_day_sleep_title), style = MaterialTheme.typography.titleMedium)
    if (savedStart != null) {
        Text(
            stringResource(R.string.food_day_sleep_saved, timeLabel.format(savedStart)),
            modifier = Modifier.testTag("food_day_sleep_saved"),
        )
    }
    Text(stringResource(R.string.food_day_sleep_explanation))
    TextButton(
        onClick = ::read,
        enabled = !day.saving && readResult != SleepReadResult.Loading,
        modifier = Modifier.testTag("food_day_sleep_read"),
    ) { Text(stringResource(R.string.food_day_sleep_read)) }

    when (val result = readResult) {
        null -> Unit
        SleepReadResult.Loading -> SleepMessage(R.string.food_day_sleep_loading)
        SleepReadResult.Unavailable -> SleepMessage(R.string.food_day_sleep_unavailable)
        SleepReadResult.ProviderRequired -> SleepMessage(R.string.food_day_sleep_provider_required)
        SleepReadResult.Failed -> SleepMessage(R.string.food_day_sleep_error)
        SleepReadResult.IncompleteHistory -> SleepMessage(R.string.food_day_sleep_incomplete_history)
        SleepReadResult.AccessNeeded -> {
            SleepMessage(R.string.food_day_sleep_access_needed)
            TextButton(
                onClick = {
                    try {
                        launcher.launch(setOf(permission))
                    } catch (_: ActivityNotFoundException) {
                        readResult = SleepReadResult.Failed
                    }
                },
                enabled = !day.saving,
                modifier = Modifier.testTag("food_day_sleep_grant"),
            ) { Text(stringResource(R.string.food_day_sleep_grant)) }
        }
        is SleepReadResult.Loaded -> {
            if (result.starts.isEmpty()) {
                SleepMessage(R.string.food_day_sleep_empty)
            } else {
                Column(Modifier.selectableGroup(), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                    result.starts.forEachIndexed { index, start ->
                        Row(
                            modifier = Modifier.fillMaxWidth()
                                .testTag("food_day_sleep_candidate_$index")
                                .selectable(
                                    selected = selected == start,
                                    enabled = !day.saving,
                                    role = Role.RadioButton,
                                    onClick = { selected = start },
                                )
                                .padding(vertical = 8.dp),
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(12.dp),
                        ) {
                            RadioButton(selected = selected == start, onClick = null, enabled = !day.saving)
                            Text(timeLabel.format(start))
                        }
                    }
                }
                Button(
                    onClick = { selected?.let { saveBoundary(it.toString()) } },
                    enabled = !day.saving && selected != null && selected != savedStart,
                    modifier = Modifier.testTag("food_day_sleep_confirm"),
                ) {
                    Text(stringResource(
                        if (savedStart == null) R.string.food_day_sleep_confirm else R.string.food_day_sleep_correct,
                    ))
                }
            }
        }
    }

    if (savedStart != null) {
        TextButton(
            onClick = { withdrawing = true },
            enabled = !day.saving,
            modifier = Modifier.testTag("food_day_sleep_revoke"),
        ) { Text(stringResource(R.string.food_day_sleep_revoke)) }
    }
    if (withdrawing) {
        AlertDialog(
            onDismissRequest = { withdrawing = false },
            title = { Text(stringResource(R.string.food_day_sleep_revoke)) },
            text = { Text(stringResource(R.string.food_day_sleep_revoke_detail)) },
            confirmButton = {
                TextButton(
                    onClick = {
                        withdrawing = false
                        saveBoundary(null)
                    },
                    modifier = Modifier.testTag("food_day_sleep_revoke_confirm"),
                ) { Text(stringResource(R.string.food_day_sleep_revoke_action)) }
            },
            dismissButton = {
                TextButton(onClick = { withdrawing = false }) {
                    Text(stringResource(R.string.wellbeing_cancel))
                }
            },
        )
    }
}

@Composable
private fun SleepMessage(message: Int) {
    Text(stringResource(message), modifier = Modifier.testTag("food_day_sleep_status"))
}
