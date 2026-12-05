package app.history.android

import android.content.Context
import androidx.health.connect.client.HealthConnectClient
import androidx.health.connect.client.permission.HealthPermission
import androidx.health.connect.client.records.SleepSessionRecord
import androidx.health.connect.client.request.ReadRecordsRequest
import androidx.health.connect.client.time.TimeRangeFilter
import java.time.Duration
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
    data object IncompleteHistory : SleepReadResult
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
        val previousDate = date.minusDays(1)
        val start = previousDate.atTime(LocalTime.NOON).atZone(zone).toInstant()
        val end = date.atTime(LocalTime.NOON).atZone(zone).toInstant()
        val nightStart = previousDate.atTime(22, 0).atZone(zone).toInstant()
        val nightEnd = date.atTime(5, 0).atZone(zone).toInstant()
        if (start >= end || nightStart >= nightEnd) return SleepReadResult.Loaded(emptyList())
        if (!sleepHistoryWindowIsWithinDefaultAccess(start, Instant.now())) return SleepReadResult.IncompleteHistory

        val client = HealthConnectClient.getOrCreate(context)
        if (readPermission !in client.permissionController.getGrantedPermissions()) return SleepReadResult.AccessNeeded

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
                val onset = record.nightSleepOnset(nightStart, nightEnd) ?: continue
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
    }
}

private val defaultHistoryLookback = Duration.ofDays(30)

internal fun sleepHistoryWindowIsWithinDefaultAccess(start: Instant, readAt: Instant): Boolean =
    // The limit is relative to the first grant, whose time isn't exposed by the public API.
    // Read time gives the latest possible cutoff, so a window after it cannot be clipped by that limit.
    start >= readAt.minus(defaultHistoryLookback)

private val asleepStageTypes = setOf(
    SleepSessionRecord.STAGE_TYPE_SLEEPING,
    SleepSessionRecord.STAGE_TYPE_LIGHT,
    SleepSessionRecord.STAGE_TYPE_DEEP,
    SleepSessionRecord.STAGE_TYPE_REM,
)

internal fun SleepSessionRecord.nightSleepOnset(nightStart: Instant, nightEnd: Instant): Instant? {
    if (stages.isEmpty()) {
        return startTime.takeIf { it < nightEnd && endTime > nightStart }
    }

    val sleepStages = stages.filter { it.stage in asleepStageTypes }
    if (sleepStages.none { it.startTime < nightEnd && it.endTime > nightStart }) return null
    // The overlap qualifies the session. Its onset can be earlier than the night window.
    return sleepStages.minOf { it.startTime }
}
