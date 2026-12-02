package app.history.android

import android.content.Context
import androidx.health.connect.client.HealthConnectClient
import androidx.health.connect.client.permission.HealthPermission
import androidx.health.connect.client.records.WeightRecord
import androidx.health.connect.client.request.ReadRecordsRequest
import androidx.health.connect.client.time.TimeRangeFilter
import java.time.DayOfWeek
import java.time.Instant
import java.time.ZoneId
import java.time.temporal.TemporalAdjusters
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive

internal data class WeightMeasurement(
    val id: String,
    val time: Instant,
    val kilograms: Double,
)

internal sealed interface WeightDemoState {
    data object Loading : WeightDemoState
    data object AccessNeeded : WeightDemoState
    data object Unavailable : WeightDemoState
    data object ProviderRequired : WeightDemoState
    data object Failed : WeightDemoState
    data class Loaded(
        val latest: WeightMeasurement?,
        val history: List<WeightMeasurement>,
    ) : WeightDemoState
}

internal class HealthConnectWeightReader(private val context: Context) {
    suspend fun load(now: Instant = Instant.now(), zone: ZoneId = ZoneId.systemDefault()): WeightDemoState =
        try {
            when (HealthConnectClient.getSdkStatus(context)) {
                HealthConnectClient.SDK_AVAILABLE -> loadAvailable(now, zone)
                HealthConnectClient.SDK_UNAVAILABLE_PROVIDER_UPDATE_REQUIRED -> WeightDemoState.ProviderRequired
                else -> WeightDemoState.Unavailable
            }
        } catch (error: CancellationException) {
            throw error
        } catch (_: SecurityException) {
            WeightDemoState.AccessNeeded
        } catch (_: Exception) {
            WeightDemoState.Failed
        }

    private suspend fun loadAvailable(now: Instant, zone: ZoneId): WeightDemoState {
        val client = HealthConnectClient.getOrCreate(context)
        if (!client.hasWeightAccess()) return WeightDemoState.AccessNeeded

        val previousMonday = now.atZone(zone).toLocalDate()
            .with(TemporalAdjusters.previousOrSame(DayOfWeek.MONDAY))
            .minusWeeks(1)
            .atStartOfDay(zone)
            .toInstant()
        val history = client.readWeights(TimeRangeFilter.between(previousMonday, now))
            .sortedWith(compareByDescending<WeightMeasurement> { it.time }.thenBy { it.id })
        // Health Connect limits this fallback to the records the current grant lets us read.
        val latest = history.firstOrNull() ?: client.readWeights(TimeRangeFilter.before(previousMonday), limit = 1)
            .firstOrNull()
        if (!client.hasWeightAccess()) return WeightDemoState.AccessNeeded
        return WeightDemoState.Loaded(latest, history)
    }

    private suspend fun HealthConnectClient.hasWeightAccess(): Boolean =
        readPermission in permissionController.getGrantedPermissions()

    private suspend fun HealthConnectClient.readWeights(
        range: TimeRangeFilter,
        limit: Int? = null,
    ): List<WeightMeasurement> {
        val measurements = linkedMapOf<String, WeightMeasurement>()
        var pageToken: String? = null
        do {
            currentCoroutineContext().ensureActive()
            val page = readRecords(
                ReadRecordsRequest(
                    recordType = WeightRecord::class,
                    timeRangeFilter = range,
                    ascendingOrder = false,
                    pageSize = limit ?: 1000,
                    pageToken = pageToken,
                ),
            )
            for (record in page.records) {
                val id = record.metadata.id
                measurements[id] = WeightMeasurement(id, record.time, record.weight.inKilograms)
            }
            val nextPage = page.pageToken?.takeUnless { it.isEmpty() }
            check(nextPage == null || nextPage != pageToken) { "Health Connect repeated a page token" }
            pageToken = nextPage
        } while (pageToken != null && (limit == null || measurements.size < limit))
        return measurements.values.toList()
    }

    companion object {
        val readPermission: String = HealthPermission.getReadPermission(WeightRecord::class)
    }
}
