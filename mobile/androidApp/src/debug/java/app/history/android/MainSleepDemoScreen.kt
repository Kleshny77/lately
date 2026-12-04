package app.history.android

import android.content.ActivityNotFoundException
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import androidx.health.connect.client.PermissionController
import app.history.core.FoodDayNightCommand
import app.history.core.FoodDayNightInterval
import app.history.core.FoodDayNightPreparationResult
import app.history.core.FoodDayNightReadResult
import app.history.core.FoodDayNightSnapshot
import app.history.core.FoodDayNightWriteResult
import app.history.core.HistoryClient
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import java.time.format.FormatStyle
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.launch

private sealed interface MainSleepAction {
    data class Confirm(val candidate: MainSleepCandidate) : MainSleepAction
    data object Revoke : MainSleepAction
}

@Composable
internal fun MainSleepDemoScreen(modifier: Modifier, client: HistoryClient, onAuthRequired: () -> Unit) {
    val context = LocalContext.current
    val zone = remember { ZoneId.systemDefault() }
    val reader = remember(context) { HealthConnectSleepReader(context) }
    val scope = rememberCoroutineScope()
    var date by remember { mutableStateOf(LocalDate.now(zone)) }
    var dateInput by remember { mutableStateOf(date.toString()) }
    var snapshot by remember { mutableStateOf<FoodDayNightSnapshot?>(null) }
    var local by remember { mutableStateOf<MainSleepReadResult?>(null) }
    var action by remember { mutableStateOf<MainSleepAction?>(null) }
    var pending by remember { mutableStateOf<FoodDayNightCommand?>(null) }
    var permissionDate by remember { mutableStateOf<LocalDate?>(null) }
    var feedback by remember { mutableStateOf<Int?>(null) }
    var working by remember { mutableStateOf(true) }

    fun runOperation(operation: suspend () -> Unit) {
        if (working) return
        working = true
        scope.launch {
            try {
                operation()
            } finally {
                working = false
            }
        }
    }

    suspend fun refreshServer(message: Int? = null) {
        snapshot = null
        local = null
        action = null
        val result = client.loadFoodDayNight(date.toString())
        currentCoroutineContext().ensureActive()
        feedback = when (result) {
            is FoodDayNightReadResult.Loaded -> {
                snapshot = result.snapshot
                message
            }
            FoodDayNightReadResult.AuthRequired -> {
                onAuthRequired()
                null
            }
            FoodDayNightReadResult.Offline -> R.string.main_sleep_server_offline
            FoodDayNightReadResult.Error -> R.string.main_sleep_server_failed
        }
    }

    fun readLocal() = runOperation {
        if (pending == null) {
            feedback = null
            val result = reader.read(date, zone)
            currentCoroutineContext().ensureActive()
            local = result
        }
    }

    val requestSleepPermission = rememberLauncherForActivityResult(
        PermissionController.createRequestPermissionResultContract(),
    ) { permissions ->
        val requestedDate = permissionDate
        permissionDate = null
        if (requestedDate == date && HealthConnectSleepReader.readPermission in permissions) readLocal()
    }

    suspend fun send(command: FoodDayNightCommand) {
        val result = client.sendFoodDayNight(command)
        currentCoroutineContext().ensureActive()
        if (result != FoodDayNightWriteResult.Unconfirmed) pending = null
        when (result) {
            is FoodDayNightWriteResult.Accepted -> {
                snapshot = result.snapshot
                local = null
                feedback = if (result.snapshot.interval == null) R.string.main_sleep_revoked else R.string.main_sleep_saved
            }
            FoodDayNightWriteResult.Conflict,
            FoodDayNightWriteResult.StaleCommand -> refreshServer(R.string.main_sleep_refresh_after_conflict)
            FoodDayNightWriteResult.AuthRequired -> onAuthRequired()
            FoodDayNightWriteResult.InvalidRequest -> feedback = R.string.main_sleep_invalid
            FoodDayNightWriteResult.Unconfirmed -> feedback = R.string.main_sleep_unconfirmed
        }
    }

    suspend fun submit(selected: MainSleepAction, current: FoodDayNightSnapshot) {
        val interval = when (selected) {
            is MainSleepAction.Confirm -> {
                val fresh = reader.read(date, zone)
                currentCoroutineContext().ensureActive()
                local = fresh
                val candidate = selected.candidate
                if (fresh !is MainSleepReadResult.Loaded || candidate !in fresh.candidates) {
                    if (fresh is MainSleepReadResult.Loaded) feedback = R.string.main_sleep_changed
                    return
                }
                FoodDayNightInterval(candidate.startsAt.toString(), candidate.wakesAt.toString(), zone.id)
            }
            MainSleepAction.Revoke -> null
        }
        val preparation = client.prepareFoodDayNight(current, interval)
        currentCoroutineContext().ensureActive()
        when (preparation) {
            is FoodDayNightPreparationResult.Ready -> {
                pending = preparation.command
                send(preparation.command)
            }
            FoodDayNightPreparationResult.AuthRequired -> onAuthRequired()
            FoodDayNightPreparationResult.StaleCommand -> refreshServer(R.string.main_sleep_refresh_after_conflict)
            FoodDayNightPreparationResult.InvalidRequest -> feedback = R.string.main_sleep_invalid
            FoodDayNightPreparationResult.Error -> feedback = R.string.main_sleep_server_failed
        }
    }

    LaunchedEffect(date) {
        try {
            refreshServer()
        } finally {
            working = false
        }
    }

    val editable = !working && pending == null
    val requestedDate = remember(dateInput) {
        runCatching { LocalDate.parse(dateInput) }.getOrNull()?.takeIf {
            it.year in 1..9999 && !it.isAfter(LocalDate.now(zone))
        }
    }
    Column(
        modifier = modifier.verticalScroll(rememberScrollState()).padding(16.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        OutlinedTextField(
            value = dateInput,
            onValueChange = { dateInput = it },
            label = { Text(stringResource(R.string.main_sleep_date)) },
            placeholder = { Text("YYYY-MM-DD") },
            enabled = editable,
            singleLine = true,
            modifier = Modifier.fillMaxWidth().testTag("main_sleep_date"),
        )
        TextButton(
            onClick = {
                if (requestedDate != null) {
                    working = true
                    snapshot = null
                    local = null
                    feedback = null
                    date = requestedDate
                }
            },
            enabled = editable && requestedDate != null && requestedDate != date,
            modifier = Modifier.testTag("main_sleep_load_date"),
        ) { Text(stringResource(R.string.main_sleep_load_date)) }
        if (working) LinearProgressIndicator(Modifier.fillMaxWidth())
        val current = snapshot
        if (current != null) {
            Text(stringResource(R.string.main_sleep_server_revision, date.toString(), current.revision), style = MaterialTheme.typography.titleMedium)
            val savedInterval = current.interval
            if (savedInterval == null) {
                Text(stringResource(R.string.main_sleep_empty_server), Modifier.testTag("main_sleep_server_interval"))
            } else {
                SleepInterval(savedInterval)
            }
        }
        feedback?.let { Text(stringResource(it), Modifier.testTag("main_sleep_status")) }
        TextButton(onClick = { runOperation { refreshServer() } }, enabled = editable) {
            Text(stringResource(R.string.main_sleep_refresh_server))
        }
        pending?.let { command ->
            Button(onClick = { runOperation { send(command) } }, enabled = !working, modifier = Modifier.testTag("main_sleep_retry")) {
                Text(stringResource(R.string.main_sleep_retry))
            }
        }
        HorizontalDivider()
        Text(stringResource(R.string.main_sleep_phone_zone, zone.id))
        Button(onClick = ::readLocal, enabled = editable && current != null, modifier = Modifier.testTag("main_sleep_read_local")) {
            Text(stringResource(R.string.main_sleep_read_local))
        }
        when (val result = local) {
            MainSleepReadResult.AccessNeeded -> {
                Text(stringResource(R.string.main_sleep_access_explanation))
                TextButton(
                    onClick = {
                        permissionDate = date
                        try {
                            requestSleepPermission.launch(setOf(HealthConnectSleepReader.readPermission))
                        } catch (_: ActivityNotFoundException) {
                            permissionDate = null
                            local = MainSleepReadResult.Failed
                        }
                    },
                    enabled = editable && permissionDate == null,
                ) { Text(stringResource(R.string.main_sleep_grant)) }
            }
            MainSleepReadResult.IncompleteHistory -> Text(
                stringResource(R.string.main_sleep_incomplete),
                Modifier.testTag("main_sleep_incomplete"),
            )
            MainSleepReadResult.ProviderRequired -> Text(stringResource(R.string.main_sleep_provider))
            MainSleepReadResult.Unavailable -> Text(stringResource(R.string.main_sleep_unavailable))
            MainSleepReadResult.Failed -> Text(stringResource(R.string.main_sleep_read_failed))
            is MainSleepReadResult.Loaded -> {
                if (result.candidates.isEmpty()) Text(stringResource(R.string.main_sleep_no_candidates), Modifier.testTag("main_sleep_no_candidates"))
                for ((index, candidate) in result.candidates.withIndex()) {
                    TextButton(
                        onClick = { action = MainSleepAction.Confirm(candidate) },
                        enabled = editable && current != null,
                        modifier = Modifier.testTag("main_sleep_candidate_" + index),
                    ) {
                        Text(intervalText(candidate.startsAt, candidate.wakesAt, zone))
                    }
                }
            }
            null -> Unit
        }
        if (current?.interval != null) {
            TextButton(
                onClick = { action = MainSleepAction.Revoke },
                enabled = editable,
                modifier = Modifier.testTag("main_sleep_revoke"),
            ) { Text(stringResource(R.string.main_sleep_revoke)) }
        }

        val selected = action
        if (selected != null && current != null) {
            val confirming = selected is MainSleepAction.Confirm
            AlertDialog(
                onDismissRequest = { action = null },
                title = { Text(stringResource(if (confirming) R.string.main_sleep_confirm_title else R.string.main_sleep_revoke)) },
                text = {
                    when (selected) {
                        is MainSleepAction.Confirm -> Text(intervalText(selected.candidate.startsAt, selected.candidate.wakesAt, zone) + "\n" + zone.id)
                        MainSleepAction.Revoke -> Text(stringResource(R.string.main_sleep_confirm_revoke))
                    }
                },
                confirmButton = {
                    TextButton(
                        onClick = {
                            action = null
                            feedback = null
                            runOperation { submit(selected, current) }
                        },
                        modifier = Modifier.testTag("main_sleep_confirm"),
                    ) { Text(stringResource(R.string.main_sleep_confirm)) }
                },
                dismissButton = {
                    TextButton(onClick = { action = null }) { Text(stringResource(R.string.main_sleep_cancel)) }
                },
            )
        }
    }
}

@Composable
private fun SleepInterval(interval: FoodDayNightInterval) {
    val zone = runCatching { ZoneId.of(interval.timeZone) }.getOrNull()
    val range = if (zone != null) {
        intervalText(Instant.parse(interval.startsAt), Instant.parse(interval.wakesAt), zone)
    } else {
        "${interval.startsAt} – ${interval.wakesAt}"
    }
    Text(
        range + "\n" + interval.timeZone,
        Modifier.testTag("main_sleep_server_interval"),
    )
}

private fun intervalText(startsAt: Instant, wakesAt: Instant, zone: ZoneId): String {
    val format = DateTimeFormatter.ofLocalizedDateTime(FormatStyle.SHORT).withZone(zone)
    return "${format.format(startsAt)} – ${format.format(wakesAt)}"
}
