package app.history.core

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlin.time.Instant

private val foodDayBedtimePattern = Regex("^([01][0-9]|2[0-3]):[0-5][0-9]$")

@Serializable
data class FoodDayOverview(
    val summary: FoodDayOverviewSummary,
    val meals: List<FoodDayMeal>,
    val preferences: FoodDayPreferences = FoodDayPreferences(),
) {
    internal fun validatedFor(date: String): FoodDayOverview {
        check(summary.date == date && summary.mealCount == meals.size.toLong())
        val zone = preferences.timeZone
        val bedtime = preferences.bedtime
        check(zone == null || validFoodDayTimeZone(zone))
        check(bedtime == null || zone != null && foodDayBedtimePattern.matches(bedtime))
        val ids = mutableSetOf<String>()
        for (meal in meals) {
            check(canonicalUuid(meal.id) == meal.id && ids.add(meal.id))
            check(parseCalendarDate(meal.recordedDate) != null)
            if (meal.consumedAt != null) check(Instant.parseOrNull(meal.consumedAt) != null)
            check(when (meal.basis) {
                FoodDayMealBasis.CONFIRMED_WAKE -> meal.consumedAt != null
                FoodDayMealBasis.RECORDED_DATE -> meal.recordedDate == date
                FoodDayMealBasis.CONFIGURED_BEDTIME ->
                    meal.consumedAt != null && zone != null && bedtime != null
                FoodDayMealBasis.DEFAULT_BOUNDARY ->
                    meal.consumedAt != null && zone != null && bedtime == null
            })
        }
        return this
    }
}

@Serializable
data class FoodDayPreferences(
    @SerialName("time_zone") val timeZone: String? = null,
    val bedtime: String? = null,
)

@Serializable
data class FoodDayOverviewSummary(
    val date: String,
    @SerialName("meal_count") val mealCount: Long,
    @SerialName("meals_with_energy") val mealsWithEnergy: Long,
    @SerialName("known_energy_kcal") val knownEnergyKcal: String?,
    @SerialName("meals_with_protein") val mealsWithProtein: Long,
    @SerialName("meals_with_estimated_protein") val mealsWithEstimatedProtein: Long,
    @SerialName("known_protein_mg") val knownProteinMg: Long?,
    @SerialName("estimated_protein_mg") val estimatedProteinMg: AmountRange? = null,
    @SerialName("total_protein_mg") val totalProteinMg: AmountRange? = null,
)

@Serializable
data class FoodDayMeal(
    val id: String,
    val name: String,
    @SerialName("energy_kcal") val energyKcal: String?,
    @SerialName("protein_mg") val proteinMg: Long?,
    @SerialName("estimated_protein_mg") val estimatedProteinMg: AmountRange?,
    @SerialName("recorded_date") val recordedDate: String,
    @SerialName("consumed_at") val consumedAt: String?,
    val basis: FoodDayMealBasis,
)

@Serializable
enum class FoodDayMealBasis {
    @SerialName("confirmed_wake") CONFIRMED_WAKE,
    @SerialName("recorded_date") RECORDED_DATE,
    @SerialName("configured_bedtime") CONFIGURED_BEDTIME,
    @SerialName("default_boundary") DEFAULT_BOUNDARY,
}

sealed class FoodDayOverviewResult {
    data class Loaded(val overview: FoodDayOverview) : FoodDayOverviewResult()
    data object AuthRequired : FoodDayOverviewResult()
    data object Offline : FoodDayOverviewResult()
    data object Error : FoodDayOverviewResult()
}
