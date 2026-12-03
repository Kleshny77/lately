package app.history.android

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.padding
import androidx.compose.material3.Button
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.remember
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import app.history.core.AccountWeightMeasurement
import java.math.BigDecimal
import java.math.RoundingMode
import java.text.NumberFormat
import java.time.Instant
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import java.time.format.FormatStyle

@Composable
internal fun AccountWeightDemoScreen(modifier: Modifier, state: AccountWeightState, onRetry: () -> Unit) {
    Column(modifier.padding(24.dp), verticalArrangement = Arrangement.spacedBy(12.dp)) {
        when (state) {
            AccountWeightState.Loading ->
                Text(stringResource(R.string.account_weight_loading), Modifier.testTag("account_weight_loading"))
            is AccountWeightState.Loaded -> {
                val latest = state.latest
                if (latest == null) {
                    Text(stringResource(R.string.account_weight_empty), Modifier.testTag("account_weight_empty"))
                } else {
                    LatestAccountWeight(latest)
                }
            }
            AccountWeightState.Offline, AccountWeightState.Failed -> {
                val message = if (state == AccountWeightState.Offline) {
                    R.string.account_weight_offline
                } else {
                    R.string.account_weight_error
                }
                Text(stringResource(message), Modifier.testTag("account_weight_error"))
                Button(onClick = onRetry, modifier = Modifier.testTag("account_weight_retry")) {
                    Text(stringResource(R.string.account_weight_retry))
                }
            }
        }
    }
}

@Composable
private fun LatestAccountWeight(measurement: AccountWeightMeasurement) {
    val locale = LocalConfiguration.current.locales[0]
    val zone = ZoneId.systemDefault()
    val kilograms = remember(measurement.kilograms, locale) {
        NumberFormat.getNumberInstance(locale).apply {
            maximumFractionDigits = 3
            roundingMode = RoundingMode.HALF_UP
        }.format(BigDecimal.valueOf(measurement.kilograms))
    }
    val measuredAt = remember(measurement.measuredAtEpochMilliseconds, locale, zone) {
        DateTimeFormatter.ofLocalizedDateTime(FormatStyle.MEDIUM, FormatStyle.SHORT)
            .withLocale(locale)
            .withZone(zone)
            .format(Instant.ofEpochMilli(measurement.measuredAtEpochMilliseconds))
    }
    Text(stringResource(R.string.weight_latest), style = MaterialTheme.typography.titleMedium)
    Text(
        stringResource(R.string.weight_kilograms, kilograms),
        modifier = Modifier.testTag("account_weight_latest"),
        style = MaterialTheme.typography.headlineSmall,
    )
    Text(measuredAt, Modifier.testTag("account_weight_date"))
}
