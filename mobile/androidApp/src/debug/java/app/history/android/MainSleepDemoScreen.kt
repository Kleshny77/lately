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
import app.history.core.FoodDayMealBasis
import app.history.core.FoodDayNightCommand
import app.history.core.FoodDayNightInterval
import app.history.core.FoodDayNightPreparationResult
import app.history.core.FoodDayNightReadResult
import app.history.core.FoodDayNightSnapshot
import app.history.core.FoodDayNightWriteResult
import app.history.core.FoodDayOverviewResult
import app.history.core.HistoryClient
import java.math.BigDecimal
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
    var overview by remember { mutableStateOf<FoodDayOverviewResult?>(null) }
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

    suspend fun loadOverview(day: String) {
        val result = client.loadFoodDayOverview(day)
        currentCoroutineContext().ensureActive()
        if (date.toString() != day) return
        if (result == FoodDayOverviewResult.AuthRequired) onAuthRequired() else overview = result
    }

    suspend fun refreshServer(message: Int? = null) {
        val day = date.toString()
        snapshot = null
        overview = null
        local = null
        action = null
        pending = null
        val result = client.loadFoodDayNight(day)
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
        if (result != FoodDayNightReadResult.AuthRequired) loadOverview(day)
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
        val day = date.toString()
        overview = null
        val result = client.sendFoodDayNight(command)
        currentCoroutineContext().ensureActive()
        if (result != FoodDayNightWriteResult.Unconfirmed) pending = null
        when (result) {
            is FoodDayNightWriteResult.Accepted -> {
                snapshot = result.snapshot
                local = null
                feedback = if (result.snapshot.interval == null) R.string.main_sleep_revoked else R.string.main_sleep_saved
                loadOverview(day)
            }
            FoodDayNightWriteResult.Conflict,
            FoodDayNightWriteResult.StaleCommand -> refreshServer(R.string.main_sleep_refresh_after_conflict)
            FoodDayNightWriteResult.AuthRequired -> onAuthRequired()
            FoodDayNightWriteResult.InvalidRequest -> {
                feedback = R.string.main_sleep_invalid
                loadOverview(day)
            }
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
                    overview = null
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
        TextButton(onClick = { runOperation { refreshServer() } }, enabled = !working) {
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

        HorizontalDivider()
        FoodDayOverviewSection(date, overview, pending != null && !working, zone)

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
private fun FoodDayOverviewSection(
    date: LocalDate,
    result: FoodDayOverviewResult?,
    awaitingWriteCheck: Boolean,
    zone: ZoneId,
) {
    Text(stringResource(R.string.food_day_overview_title, date.toString()), style = MaterialTheme.typography.titleMedium)
    when (result) {
        is FoodDayOverviewResult.Loaded -> {
            val overview = result.overview
            val summary = overview.summary
            val unknown = stringResource(R.string.food_day_overview_unknown)
            val energy = summary.knownEnergyKcal?.let {
                foodDayCoverage(stringResource(R.string.food_day_overview_energy, it), summary.mealsWithEnergy, summary.mealCount)
            } ?: unknown
            val protein = summary.totalProteinMg?.let {
                foodDayCoverage(foodDayProtein(it.min, it.max, estimated = summary.estimatedProteinMg != null),
                    summary.mealsWithProtein + summary.mealsWithEstimatedProtein, summary.mealCount)
            } ?: unknown
            Text(stringResource(R.string.food_day_overview_totals, summary.mealCount, energy, protein),
                modifier = Modifier.testTag("food_day_overview_totals"))
            if (overview.preferences.timeZone == null &&
                overview.meals.any { it.basis == FoodDayMealBasis.RECORDED_DATE && it.consumedAt != null }
            ) {
                Text(
                    stringResource(R.string.food_day_overview_time_zone_needed),
                    modifier = Modifier.testTag("food_day_overview_time_zone_needed"),
                    style = MaterialTheme.typography.bodySmall,
                )
            }
            val timeFormat = DateTimeFormatter.ofLocalizedDateTime(FormatStyle.SHORT).withZone(zone)
            for (meal in overview.meals) {
                Text(meal.name, Modifier.testTag("food_day_overview_meal_${meal.id}"))
                val mealEnergy = meal.energyKcal?.let { stringResource(R.string.food_day_overview_energy, it) }
                    ?: stringResource(R.string.food_day_overview_unknown_energy)
                val mealProtein = meal.proteinMg?.let { foodDayProtein(it, it) }
                    ?: meal.estimatedProteinMg?.let { foodDayProtein(it.min, it.max, estimated = true) }
                val proteinContribution = if (mealProtein != null) {
                    stringResource(R.string.food_day_overview_protein_contribution, mealProtein)
                } else {
                    stringResource(R.string.food_day_overview_unknown_protein)
                }
                Text("$mealEnergy · $proteinContribution", style = MaterialTheme.typography.bodySmall)
                val basis = when (meal.basis) {
                    FoodDayMealBasis.CONFIRMED_WAKE -> stringResource(R.string.food_day_overview_confirmed)
                    FoodDayMealBasis.RECORDED_DATE -> stringResource(R.string.food_day_overview_recorded)
                    FoodDayMealBasis.CONFIGURED_BEDTIME -> {
                        val bedtime = overview.preferences.bedtime
                        if (bedtime == null) {
                            stringResource(R.string.food_day_overview_configured)
                        } else {
                            stringResource(R.string.food_day_overview_configured_time, bedtime)
                        }
                    }
                    FoodDayMealBasis.DEFAULT_BOUNDARY -> stringResource(R.string.food_day_overview_default)
                }
                val time = meal.consumedAt?.let { " · ${timeFormat.format(Instant.parse(it))}" }.orEmpty()
                Text("$basis · ${meal.recordedDate}$time", style = MaterialTheme.typography.bodySmall)
            }
        }
        FoodDayOverviewResult.Offline -> Text(stringResource(R.string.main_sleep_server_offline))
        FoodDayOverviewResult.Error -> Text(stringResource(R.string.food_day_overview_error))
        FoodDayOverviewResult.AuthRequired -> Unit // The caller has already returned to sign-in.
        null -> Text(stringResource(if (awaitingWriteCheck) R.string.food_day_overview_check_write else R.string.food_day_overview_loading))
    }
}

@Composable
private fun foodDayCoverage(value: String, known: Long, total: Long): String =
    if (known < total) stringResource(R.string.food_day_overview_coverage, value, known, total) else value

@Composable
private fun foodDayProtein(min: Long, max: Long, estimated: Boolean = false): String {
    fun grams(amount: Long) = BigDecimal.valueOf(amount, 3).stripTrailingZeros().toPlainString().replace('.', ',')
    val value = if (min == max) grams(min) else "${grams(min)}–${grams(max)}"
    val prefix = if (estimated) "≈ " else ""
    return stringResource(R.string.food_day_overview_protein, "$prefix$value")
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
