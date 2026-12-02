package app.history.android

import android.content.Context
import androidx.health.connect.client.HealthConnectClient
import androidx.health.connect.client.permission.HealthPermission
import androidx.health.connect.client.records.SleepSessionRecord
import androidx.health.connect.client.request.ReadRecordsRequest
import androidx.health.connect.client.time.TimeRangeFilter
import java.time.Instant
import java.time.LocalDate
import java.time.LocalTime
import java.time.ZoneId
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive

internal sealed interface SleepReadResult {
    data object Loading : SleepReadResult
    data object AccessNeeded : SleepReadResult
    data object Unavailable : SleepReadResult
    data object ProviderRequired : SleepReadResult
    data object Failed : SleepReadResult
    data class Loaded(val starts: List<Instant>) : SleepReadResult
}

internal class HealthConnectSleepReader(private val context: Context) {
    suspend fun read(date: LocalDate, zone: ZoneId): SleepReadResult =
        try {
            when (HealthConnectClient.getSdkStatus(context)) {
                HealthConnectClient.SDK_AVAILABLE -> readAvailable(date, zone)
                HealthConnectClient.SDK_UNAVAILABLE_PROVIDER_UPDATE_REQUIRED -> SleepReadResult.ProviderRequired
                else -> SleepReadResult.Unavailable
            }
        } catch (error: CancellationException) {
            throw error
        } catch (_: SecurityException) {
            SleepReadResult.AccessNeeded
        } catch (_: Exception) {
            SleepReadResult.Failed
        }

    private suspend fun readAvailable(date: LocalDate, zone: ZoneId): SleepReadResult {
        val client = HealthConnectClient.getOrCreate(context)
        if (readPermission !in client.permissionController.getGrantedPermissions()) return SleepReadResult.AccessNeeded

        val start = date.minusDays(1).atTime(LocalTime.NOON).atZone(zone).toInstant()
        val end = date.atTime(LocalTime.NOON).atZone(zone).toInstant()
        if (start >= end) return SleepReadResult.Loaded(emptyList())

        val starts = sortedSetOf<Instant>()
        val seenPages = mutableSetOf<String>()
        var pageToken: String? = null
        do {
            currentCoroutineContext().ensureActive()
            val page = client.readRecords(
                ReadRecordsRequest(
                    recordType = SleepSessionRecord::class,
                    timeRangeFilter = TimeRangeFilter.between(start, end),
                    pageToken = pageToken,
                ),
            )
            for (record in page.records) {
                val onset = if (record.stages.isEmpty()) {
                    record.startTime
                } else {
                    // A tracked session can start before the first actual sleep stage.
                    record.stages.asSequence().filter { it.stage in asleepStages }.minOfOrNull { it.startTime }
                        ?: continue
                }
                if (onset >= start && onset < end && onset < record.endTime) starts.add(onset)
            }
            pageToken = page.pageToken?.takeUnless { it.isEmpty() }
            check(pageToken == null || seenPages.add(pageToken)) { "Health Connect repeated a page token" }
        } while (pageToken != null)

        if (readPermission !in client.permissionController.getGrantedPermissions()) return SleepReadResult.AccessNeeded
        return SleepReadResult.Loaded(starts.toList())
    }

    companion object {
        val readPermission: String = HealthPermission.getReadPermission(SleepSessionRecord::class)
        private val asleepStages = setOf(
            SleepSessionRecord.STAGE_TYPE_SLEEPING,
            SleepSessionRecord.STAGE_TYPE_LIGHT,
            SleepSessionRecord.STAGE_TYPE_DEEP,
            SleepSessionRecord.STAGE_TYPE_REM,
        )
    }
}
