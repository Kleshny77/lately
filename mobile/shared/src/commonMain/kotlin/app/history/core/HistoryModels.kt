package app.history.core

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json

interface SessionVault {
    fun read(): String?
    fun write(value: String): Boolean
    fun remove(): Boolean
}

enum class HistoryStatus {
    SIGNED_OUT,
    CACHED,
    READY,
    OFFLINE,
    AUTH_REQUIRED,
    ERROR,
}

data class HistoryState(
    val signedIn: Boolean,
    val meals: List<MealEntry>,
    val status: HistoryStatus,
)

@Serializable
data class MealEntry(
    val id: String,
    val name: String,
    val date: String,
    @SerialName("recorded_at") val recordedAt: String,
    val grams: Int,
    @SerialName("protein_mg_per_100g") val proteinMgPer100g: Int?,
    @SerialName("protein_mg") val proteinMg: Int?,
    val revision: Long,
)

internal val historyJson = Json { ignoreUnknownKeys = true }

@Serializable
internal data class StoredSession(
    val origin: String,
    val accountID: String,
    val token: String,
) {
    fun scope(): CacheScope = CacheScope(origin, accountID)
}

internal data class CacheScope(val origin: String, val accountID: String)

@Serializable
internal data class IssuedSession(
    @SerialName("account_id") val accountID: String,
    @SerialName("access_token") val token: String,
)

@Serializable
internal data class Snapshot(val cursor: String, val meals: List<MealEntry>)

@Serializable
internal data class Change(
    val cursor: String,
    val kind: String,
    @SerialName("meal_id") val mealID: String,
    val meal: MealEntry? = null,
)

@Serializable
internal data class ChangePage(
    val cursor: String,
    val changes: List<Change>,
    @SerialName("has_more") val hasMore: Boolean,
)
