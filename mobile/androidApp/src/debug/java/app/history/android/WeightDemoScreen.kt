package app.history.android

import android.content.ActivityNotFoundException
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.Button
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import androidx.health.connect.client.PermissionController
import androidx.lifecycle.compose.LifecycleResumeEffect
import java.text.NumberFormat
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import java.time.format.FormatStyle
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.launch

@Composable
internal fun WeightDemoScreen(modifier: Modifier) {
    val context = LocalContext.current.applicationContext
    val reader = remember(context) { HealthConnectWeightReader(context) }
    val scope = rememberCoroutineScope()
    var state by remember { mutableStateOf<WeightDemoState>(WeightDemoState.Loading) }
    var permissionResult by remember { mutableIntStateOf(0) }
    val contract = remember { PermissionController.createRequestPermissionResultContract() }
    val launcher = rememberLauncherForActivityResult(contract) { permissionResult += 1 }

    LifecycleResumeEffect(reader, permissionResult) {
        state = WeightDemoState.Loading
        val request = scope.launch {
            val loaded = reader.load()
            ensureActive()
            state = loaded
        }
        onPauseOrDispose {
            request.cancel()
            state = WeightDemoState.Loading
        }
    }

    when (val current = state) {
        WeightDemoState.Loading -> WeightMessage(modifier, R.string.weight_loading, "weight_loading")
        WeightDemoState.Unavailable -> WeightMessage(modifier, R.string.weight_unavailable, "weight_unavailable")
        WeightDemoState.ProviderRequired -> WeightMessage(modifier, R.string.weight_provider_required, "weight_unavailable")
        WeightDemoState.Failed -> WeightMessage(modifier, R.string.weight_error, "weight_error")
        WeightDemoState.AccessNeeded -> Column(
            modifier.padding(24.dp).testTag("weight_access_needed"),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            Text(stringResource(R.string.weight_access_title), style = MaterialTheme.typography.titleMedium)
            Text(stringResource(R.string.weight_access_explanation))
            Button(
                onClick = {
                    state = WeightDemoState.Loading
                    try {
                        launcher.launch(setOf(HealthConnectWeightReader.readPermission))
                    } catch (_: ActivityNotFoundException) {
                        state = WeightDemoState.Failed
                    }
                },
                modifier = Modifier.testTag("weight_access"),
            ) {
                Text(stringResource(R.string.weight_access_grant))
            }
        }
        is WeightDemoState.Loaded -> WeightMeasurements(modifier, current)
    }
}

@Composable
private fun WeightMessage(modifier: Modifier, message: Int, tag: String) {
    Text(stringResource(message), modifier.padding(24.dp).testTag(tag))
}

@Composable
private fun WeightMeasurements(modifier: Modifier, snapshot: WeightDemoState.Loaded) {
    val latest = snapshot.latest
    if (latest == null) {
        WeightMessage(modifier, R.string.weight_empty, "weight_empty")
        return
    }
    val locale = LocalConfiguration.current.locales[0]
    val zone = ZoneId.systemDefault()
    val number = remember(locale) { NumberFormat.getNumberInstance(locale).apply { maximumFractionDigits = 3 } }
    val date = remember(locale, zone) {
        DateTimeFormatter.ofLocalizedDateTime(FormatStyle.LONG, FormatStyle.SHORT).withLocale(locale).withZone(zone)
    }
    LazyColumn(
        modifier,
        contentPadding = PaddingValues(24.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        item {
            Text(stringResource(R.string.weight_latest), style = MaterialTheme.typography.titleMedium)
            Text(
                stringResource(R.string.weight_kilograms, number.format(latest.kilograms)),
                modifier = Modifier.testTag("weight_latest"),
                style = MaterialTheme.typography.headlineSmall,
            )
            Text(date.format(latest.time), modifier = Modifier.testTag("weight_latest_date"))
        }
        item {
            Text(
                stringResource(R.string.weight_history),
                modifier = Modifier.testTag("weight_history"),
                style = MaterialTheme.typography.titleMedium,
            )
        }
        if (snapshot.history.isEmpty()) {
            item {
                Text(stringResource(R.string.weight_history_empty), modifier = Modifier.testTag("weight_history_empty"))
            }
        }
        items(snapshot.history, key = { it.id }) { measurement ->
            Column(Modifier.testTag("weight_measurement_${measurement.id}")) {
                Text(stringResource(R.string.weight_kilograms, number.format(measurement.kilograms)))
                Text(date.format(measurement.time), style = MaterialTheme.typography.bodyMedium)
            }
        }
    }
}
