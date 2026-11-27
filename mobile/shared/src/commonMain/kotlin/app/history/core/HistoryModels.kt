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
    val pendingPortionCorrections: List<PortionCorrectionCommand> = emptyList(),
)

@Serializable
data class VoiceMealCommand(
    val name: String,
    val date: String,
    val grams: Int,
    val transcript: String,
    val idempotencyKey: String,
)

enum class VoiceMealDraftSaveResult {
    SAVED,
    INVALID_REQUEST,
    AUTH_REQUIRED,
    OPERATION_KEY_REUSED,
    STORAGE_ERROR,
}

sealed class VoiceMealDraftsResult {
    data class Loaded(val drafts: List<VoiceMealCommand>) : VoiceMealDraftsResult()
    data object AuthRequired : VoiceMealDraftsResult()
    data object StorageError : VoiceMealDraftsResult()
}

enum class VoiceMealDraftDiscardResult {
    DISCARDED,
    NOT_FOUND,
    AUTH_REQUIRED,
    STORAGE_ERROR,
}

sealed class MealCreationResult {
    data class Accepted(val receipt: MealEntry, val history: HistoryState) : MealCreationResult()
    data class Rejected(val reason: MealCreationRejection) : MealCreationResult()
    data object Unconfirmed : MealCreationResult()
}

sealed class PendingVoiceMealResult {
    data object NoPending : PendingVoiceMealResult()
    data object AuthRequired : PendingVoiceMealResult()
    data object StorageError : PendingVoiceMealResult()

    /**
     * [removedFromQueue] confirms that the original draft is absent after an accepted write.
     * A replacement stays queued. A storage failure leaves the accepted receipt available.
     */
    data class Attempted(
        val command: VoiceMealCommand,
        val result: MealCreationResult,
        val removedFromQueue: Boolean,
    ) : PendingVoiceMealResult()
}

enum class MealCreationRejection {
    INVALID_REQUEST,
    AUTH_REQUIRED,
    OPERATION_KEY_REUSED,
}

data class PortionCorrectionCommand(
    val mealId: String,
    val grams: Int,
    val expectedRevision: Long,
    val idempotencyKey: String,
)

enum class PortionCorrectionEnqueueResult {
    SAVED,
    INVALID_REQUEST,
    AUTH_REQUIRED,
    OPERATION_KEY_REUSED,
    STORAGE_ERROR,
}

sealed class PortionCorrectionResult {
    // A replay can return an earlier receipt than the version in the synchronized history.
    data class Accepted(val receipt: MealEntry, val history: HistoryState) : PortionCorrectionResult()
    data class RevisionConflict(val current: MealEntry) : PortionCorrectionResult()
    data class Rejected(val reason: PortionCorrectionRejection) : PortionCorrectionResult()

    // Reuse the same command and key when the server might already have applied it.
    data object Unconfirmed : PortionCorrectionResult()
}

sealed class PendingPortionCorrectionResult {
    data object NoPending : PendingPortionCorrectionResult()
    data object AuthRequired : PendingPortionCorrectionResult()
    data object StorageError : PendingPortionCorrectionResult()

    /**
     * [removedFromQueue] confirms that the original draft is absent, even if another client already
     * removed it. Replacements stay queued. An accepted receipt still confirms the write when queue
     * storage is unavailable. [conflict] carries the draft and the newer server record when this
     * attempt can be resolved by a user choice.
     */
    data class Attempted(
        val command: PortionCorrectionCommand,
        val result: PortionCorrectionResult,
        val removedFromQueue: Boolean,
        val conflict: PendingPortionConflict? = null,
    ) : PendingPortionCorrectionResult()
}

class PendingPortionConflict internal constructor(
    internal val scope: CacheScope,
    internal val queued: QueuedPortionCorrection,
    val current: MealEntry,
) {
    val command: PortionCorrectionCommand get() = queued.command
}

enum class PendingPortionConflictChoice {
    KEEP_SERVER,
    KEEP_DRAFT,
}

sealed class PendingPortionConflictResolution {
    /**
     * The draft was discarded. If journal refresh fails, [history] can still contain cached data;
     * its status describes the refresh. The observed server record remains in [PendingPortionConflict.current].
     */
    data class KeptServer(val history: HistoryState) : PendingPortionConflictResolution()
    data class Retried(val attempt: PendingPortionCorrectionResult.Attempted) : PendingPortionConflictResolution()
    data object StaleConflict : PendingPortionConflictResolution()
    data object AuthRequired : PendingPortionConflictResolution()
    data object StorageError : PendingPortionConflictResolution()
}

enum class PortionCorrectionRejection {
    INVALID_REQUEST,
    AUTH_REQUIRED,
    MEAL_NOT_FOUND,
    OPERATION_KEY_REUSED,
    PREPARED_PORTION_REQUIRES_FRACTION,
}

internal fun canonicalMealId(mealId: String): String? = mealId.lowercase().takeIf(mealIdFormat::matches)

internal fun isValidOperationKey(key: String): Boolean = operationKeyFormat.matches(key)

private val mealIdFormat = Regex("[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}")
private val operationKeyFormat = Regex("[A-Za-z0-9._-]{1,100}")

@Serializable
data class MealEntry(
    val id: String,
    val name: String,
    val date: String,
    @SerialName("recorded_at") val recordedAt: String,
    val grams: Int? = null,
    @SerialName("protein_mg_per_100g") val proteinMgPer100g: Int?,
    @SerialName("protein_mg") val proteinMg: Int?,
    val revision: Long,
    @SerialName("prepared_portion") val preparedPortion: PreparedPortion? = null,
    @SerialName("household_portion") val householdPortion: HouseholdPortion? = null,
    @SerialName("product_id") val productId: String? = null,
    @SerialName("composition_version_id") val compositionVersionId: String? = null,
    @SerialName("protein_estimate") val proteinEstimate: ProteinEstimate? = null,
    @SerialName("estimated_protein_mg") val estimatedProteinMg: AmountRange? = null,
)

@Serializable
data class ProteinEstimate(
    @SerialName("protein_mg_per_100g") val proteinMgPer100g: Int,
    @SerialName("source_url") val sourceUrl: String,
)

@Serializable
data class PreparedPortion(
    @SerialName("batch_id") val batchId: String,
    val fraction: BatchFraction,
)

@Serializable
data class BatchFraction(val numerator: Long, val denominator: Long)

@Serializable
data class HouseholdPortion(
    val unit: String,
    @SerialName("quantity_min_milli") val quantityMinMilli: Long,
    @SerialName("quantity_max_milli") val quantityMaxMilli: Long,
    @SerialName("source_text") val sourceText: String,
    @SerialName("mass_status") val massStatus: String,
    val evidence: HouseholdMeasureEvidence? = null,
    @SerialName("mass_milli_grams") val massMilliGrams: AmountRange? = null,
    @SerialName("estimated_protein_mg") val estimatedProteinMg: AmountRange? = null,
)

@Serializable
data class HouseholdMeasureEvidence(
    val kind: String,
    val description: String,
    @SerialName("mass_per_unit_milli_grams") val massPerUnitMilliGrams: AmountRange,
)

@Serializable
data class AmountRange(val min: Long, val max: Long)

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
