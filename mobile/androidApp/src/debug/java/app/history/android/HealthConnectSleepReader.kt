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

internal sealed interface MainSleepReadResult {
    data object AccessNeeded : MainSleepReadResult
    data object Unavailable : MainSleepReadResult
    data object ProviderRequired : MainSleepReadResult
    data object Failed : MainSleepReadResult
    data object IncompleteHistory : MainSleepReadResult
    data class Loaded(val candidates: List<MainSleepCandidate>) : MainSleepReadResult
}

internal data class MainSleepCandidate(val recordId: String, val startsAt: Instant, val wakesAt: Instant)

internal sealed interface MainSleepRecordResult {
    data object Ignored : MainSleepRecordResult
    data object IncompleteHistory : MainSleepRecordResult
    data class Candidate(val night: MainSleepCandidate) : MainSleepRecordResult
}

internal class MainSleepWindow(val date: LocalDate, val zone: ZoneId) {
    private val previousDate = date.minusDays(1)
    val start: Instant = previousDate.atTime(LocalTime.NOON).atZone(zone).toInstant()
    val end: Instant = date.atTime(LocalTime.NOON).atZone(zone).toInstant()
    private val nightStart = previousDate.atTime(22, 0).atZone(zone).toInstant()
    private val nightEnd = date.atTime(5, 0).atZone(zone).toInstant()

    fun withinDefaultHistory(now: Instant): Boolean =
        start >= now.minus(Duration.ofDays(30))

    fun overlapsNight(from: Instant, until: Instant): Boolean = from < nightEnd && until > nightStart

    fun crossesReadBoundary(record: SleepSessionRecord): Boolean =
        overlapsNight(record.startTime, record.endTime) && (record.startTime <= start || record.endTime >= end)
}

internal class HealthConnectSleepReader(private val context: Context) {
    suspend fun read(date: LocalDate, zone: ZoneId, now: Instant = Instant.now()): MainSleepReadResult =
        try {
            when (HealthConnectClient.getSdkStatus(context)) {
                HealthConnectClient.SDK_AVAILABLE -> readAvailable(MainSleepWindow(date, zone), now)
                HealthConnectClient.SDK_UNAVAILABLE_PROVIDER_UPDATE_REQUIRED -> MainSleepReadResult.ProviderRequired
                else -> MainSleepReadResult.Unavailable
            }
        } catch (error: CancellationException) {
            throw error
        } catch (_: SecurityException) {
            MainSleepReadResult.AccessNeeded
        } catch (_: Exception) {
            MainSleepReadResult.Failed
        }

    private suspend fun readAvailable(window: MainSleepWindow, now: Instant): MainSleepReadResult {
        // The date of the first grant is unavailable. Reading within 30 days of now keeps
        // the whole requested window on the accessible side of the latest possible cutoff.
        if (!window.withinDefaultHistory(now) || window.start >= window.end) return MainSleepReadResult.IncompleteHistory
        val client = HealthConnectClient.getOrCreate(context)
        if (!client.hasSleepAccess()) return MainSleepReadResult.AccessNeeded

        val candidates = mutableMapOf<String, MainSleepCandidate>()
        val seenPages = mutableSetOf<String>()
        var incomplete = false
        var pageToken: String? = null
        do {
            currentCoroutineContext().ensureActive()
            val page = client.readRecords(
                ReadRecordsRequest(
                    recordType = SleepSessionRecord::class,
                    timeRangeFilter = TimeRangeFilter.between(window.start, window.end),
                    pageToken = pageToken,
                ),
            )
            for (record in page.records) {
                when (val result = record.assessMainSleep(window, now)) {
                    MainSleepRecordResult.Ignored -> Unit
                    MainSleepRecordResult.IncompleteHistory -> incomplete = true
                    is MainSleepRecordResult.Candidate -> {
                        val earlier = candidates.put(result.night.recordId, result.night)
                        if (earlier != null && earlier != result.night) incomplete = true
                    }
                }
            }
            pageToken = page.pageToken?.takeUnless { it.isEmpty() }
            if (pageToken != null && !seenPages.add(pageToken)) {
                incomplete = true
                break
            }
        } while (pageToken != null)

        if (!client.hasSleepAccess()) return MainSleepReadResult.AccessNeeded
        if (incomplete) return MainSleepReadResult.IncompleteHistory
        return MainSleepReadResult.Loaded(candidates.values.sortedWith(
            compareBy<MainSleepCandidate> { it.startsAt }.thenBy { it.wakesAt }.thenBy { it.recordId },
        ))
    }

    private suspend fun HealthConnectClient.hasSleepAccess(): Boolean =
        readPermission in permissionController.getGrantedPermissions()

    companion object {
        val readPermission: String = HealthPermission.getReadPermission(SleepSessionRecord::class)
    }
}

private val asleepStageTypes = setOf(
    SleepSessionRecord.STAGE_TYPE_SLEEPING,
    SleepSessionRecord.STAGE_TYPE_LIGHT,
    SleepSessionRecord.STAGE_TYPE_DEEP,
    SleepSessionRecord.STAGE_TYPE_REM,
)

private val knownStageTypes = asleepStageTypes + setOf(
    SleepSessionRecord.STAGE_TYPE_AWAKE,
    SleepSessionRecord.STAGE_TYPE_AWAKE_IN_BED,
    SleepSessionRecord.STAGE_TYPE_OUT_OF_BED,
)

internal fun SleepSessionRecord.assessMainSleep(window: MainSleepWindow, now: Instant): MainSleepRecordResult {
    if (!window.overlapsNight(startTime, endTime)) return MainSleepRecordResult.Ignored
    if (window.crossesReadBoundary(this)) return MainSleepRecordResult.IncompleteHistory
    if (endTime > now) return MainSleepRecordResult.Ignored

    val startsAt: Instant
    val wakesAt: Instant
    if (stages.isEmpty()) {
        startsAt = startTime
        wakesAt = endTime
    } else {
        val ordered = stages.sortedBy { it.startTime }
        // A stage list can describe only part of the session. Each point must be accounted
        // for by an explicit sleep or awake stage before we use the first and last sleep.
        var coveredUntil = startTime
        for (stage in ordered) {
            if (stage.stage !in knownStageTypes || stage.startTime != coveredUntil || stage.endTime > endTime) {
                return MainSleepRecordResult.IncompleteHistory
            }
            coveredUntil = stage.endTime
        }
        if (coveredUntil != endTime) return MainSleepRecordResult.IncompleteHistory
        val asleep = ordered.filter { it.stage in asleepStageTypes }
        if (asleep.none { window.overlapsNight(it.startTime, it.endTime) }) return MainSleepRecordResult.Ignored
        startsAt = asleep.first().startTime
        wakesAt = asleep.last().endTime
    }
    if (startsAt < startTime || wakesAt > endTime || startsAt >= wakesAt ||
        wakesAt.atZone(window.zone).toLocalDate() != window.date
    ) return MainSleepRecordResult.Ignored
    return MainSleepRecordResult.Candidate(MainSleepCandidate(metadata.id, startsAt, wakesAt))
}
