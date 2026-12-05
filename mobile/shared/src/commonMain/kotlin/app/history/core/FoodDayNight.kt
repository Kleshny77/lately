package app.history.core

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlin.time.Instant

data class FoodDayNightInterval(val startsAt: String, val wakesAt: String, val timeZone: String)

class FoodDayNightSnapshot internal constructor(
    val date: String,
    val revision: Long,
    val interval: FoodDayNightInterval?,
    internal val scope: CacheScope,
)

sealed class FoodDayNightReadResult {
    data class Loaded(val snapshot: FoodDayNightSnapshot) : FoodDayNightReadResult()
    data object AuthRequired : FoodDayNightReadResult()
    data object Offline : FoodDayNightReadResult()
    data object Error : FoodDayNightReadResult()
}

/** One confirmed command for a single account and server, including for an explicit retry. */
class FoodDayNightCommand internal constructor(
    internal val scope: CacheScope,
    internal val date: String,
    internal val body: String,
    internal val acceptedRevision: Long,
    internal val interval: FoodDayNightInterval?,
)

sealed class FoodDayNightPreparationResult {
    data class Ready(val command: FoodDayNightCommand) : FoodDayNightPreparationResult()
    data object AuthRequired : FoodDayNightPreparationResult()
    data object StaleCommand : FoodDayNightPreparationResult()
    data object InvalidRequest : FoodDayNightPreparationResult()
    data object Error : FoodDayNightPreparationResult()
}

sealed class FoodDayNightWriteResult {
    data class Accepted(val snapshot: FoodDayNightSnapshot) : FoodDayNightWriteResult()
    data object Conflict : FoodDayNightWriteResult()
    data object Unconfirmed : FoodDayNightWriteResult()
    data object AuthRequired : FoodDayNightWriteResult()
    data object StaleCommand : FoodDayNightWriteResult()
    data object InvalidRequest : FoodDayNightWriteResult()
}

internal const val foodDayNightsPath = "/v1/nutrition/food-day-nights"
private const val maxNightRevision = 9_007_199_254_740_991L
private val nightTimePattern = Regex(
    "[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\\.[0-9]+)?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])",
)
private val nightZonePattern = Regex("[A-Z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*")
private val zeroNightTime = Instant.parse("0001-01-01T00:00:00Z")
private val lastNightTime = Instant.parse("9999-12-31T23:59:59.999999Z")

@Serializable
internal data class FoodDayNightResponse(
    val date: String,
    val revision: Long,
    @SerialName("starts_at") val startsAt: String?,
    @SerialName("wakes_at") val wakesAt: String?,
    @SerialName("time_zone") val timeZone: String?,
) {
    fun snapshot(expectedDate: String, scope: CacheScope): FoodDayNightSnapshot {
        check(date == expectedDate && revision in 0..maxNightRevision)
        val interval = if (startsAt == null && wakesAt == null && timeZone == null) {
            null
        } else {
            check(revision > 0 && startsAt != null && wakesAt != null && timeZone != null)
            checkNotNull(normalizeFoodDayNightInterval(FoodDayNightInterval(startsAt, wakesAt, timeZone), canonical = true))
        }
        return FoodDayNightSnapshot(date, revision, interval, scope)
    }
}

@Serializable
internal data class FoodDayNightRequest(
    val revision: Long,
    @SerialName("starts_at") val startsAt: String?,
    @SerialName("wakes_at") val wakesAt: String?,
    @SerialName("time_zone") val timeZone: String?,
)

internal fun normalizeFoodDayNightInterval(interval: FoodDayNightInterval, canonical: Boolean = false): FoodDayNightInterval? {
    val start = foodDayNightInstant(interval.startsAt, canonical) ?: return null
    val wake = foodDayNightInstant(interval.wakesAt, canonical) ?: return null
    val zone = interval.timeZone
    if (start >= wake || !validFoodDayTimeZone(zone)) return null
    return FoodDayNightInterval(start.toString(), wake.toString(), zone)
}

internal fun validFoodDayTimeZone(zone: String): Boolean =
    zone.length <= 128 && zone != "Local" && nightZonePattern.matches(zone)

private fun foodDayNightInstant(value: String, canonical: Boolean): Instant? {
    if (!nightTimePattern.matches(value)) return null
    val instant = Instant.parseOrNull(value) ?: return null
    val nanos = instant.nanosecondsOfSecond
    if (canonical && (!value.endsWith("Z") || nanos % 1_000 != 0)) return null
    val stored = Instant.fromEpochSeconds(instant.epochSeconds, (nanos / 1_000 * 1_000).toLong())
    return stored.takeIf { it > zeroNightTime && it <= lastNightTime }
}
