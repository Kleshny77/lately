package app.history.core

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlin.time.Instant

@Serializable
data class FoodDayOverview(val summary: FoodDayOverviewSummary, val meals: List<FoodDayMeal>) {
    internal fun validatedFor(date: String): FoodDayOverview {
        check(summary.date == date && summary.mealCount == meals.size.toLong())
        val ids = mutableSetOf<String>()
        for (meal in meals) {
            check(canonicalUuid(meal.id) == meal.id && ids.add(meal.id))
            check(parseCalendarDate(meal.recordedDate) != null)
            if (meal.consumedAt != null) check(Instant.parseOrNull(meal.consumedAt) != null)
            check(when (meal.basis) {
                FoodDayMealBasis.CONFIRMED_WAKE -> meal.consumedAt != null
                FoodDayMealBasis.RECORDED_DATE -> meal.recordedDate == date
            })
        }
        return this
    }
}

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
}

sealed class FoodDayOverviewResult {
    data class Loaded(val overview: FoodDayOverview) : FoodDayOverviewResult()
    data object AuthRequired : FoodDayOverviewResult()
    data object Offline : FoodDayOverviewResult()
    data object Error : FoodDayOverviewResult()
}
