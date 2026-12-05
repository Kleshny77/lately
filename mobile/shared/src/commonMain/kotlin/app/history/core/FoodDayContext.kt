package app.history.core

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** Server settings and boundary, tied to the account that displayed them. */
class FoodDayContext internal constructor(
    internal val scope: CacheScope,
    val settings: FoodDaySettings?,
    val boundary: FoodDayBoundary,
)

@Serializable
data class FoodDaySettings(
    @SerialName("time_zone") val timeZone: String,
    val bedtime: String?,
)

@Serializable
data class FoodDayBoundary(
    val date: String,
    val revision: Long,
    @SerialName("starts_at") val startsAt: String?,
    @SerialName("time_zone") val timeZone: String?,
)

sealed class FoodDayContextResult {
    data class Loaded(val context: FoodDayContext) : FoodDayContextResult()
    data object AuthRequired : FoodDayContextResult()
    data object Offline : FoodDayContextResult()
    data object InvalidRequest : FoodDayContextResult()
    data object TimeZoneRequired : FoodDayContextResult()
    data object Conflict : FoodDayContextResult()
    data object BoundaryOrder : FoodDayContextResult()
    data object StaleSession : FoodDayContextResult()
    data object Error : FoodDayContextResult()
}

internal const val maxFoodDayRevision = 9_007_199_254_740_991L
internal val foodDayBedtimeFormat = Regex("([01][0-9]|2[0-3]):[0-5][0-9]")
internal val foodDayTimeZoneFormat = Regex("[A-Z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*")

internal fun FoodDaySettings.isWellFormed(): Boolean =
    timeZone != "Local" && timeZone.length <= 128 && foodDayTimeZoneFormat.matches(timeZone) &&
        (bedtime == null || foodDayBedtimeFormat.matches(bedtime))
