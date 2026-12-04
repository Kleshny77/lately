package app.history.core

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.SerializationException
import kotlinx.serialization.builtins.serializer
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.JsonTransformingSerializer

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
data class NutritionDaySummary(
    val date: String,
    @SerialName("meal_count") val mealCount: Long,
    @SerialName("meals_with_protein") val mealsWithProtein: Long,
    @SerialName("known_protein_mg") val knownProteinMg: Long?,
    @SerialName("estimated_protein_mg") val estimatedProteinMg: AmountRange? = null,
    @SerialName("total_protein_mg") val totalProteinMg: AmountRange? = null,
)

sealed class NutritionDaySummaryResult {
    data class Loaded(val summary: NutritionDaySummary) : NutritionDaySummaryResult()
    data object AuthRequired : NutritionDaySummaryResult()
    data object InvalidRequest : NutritionDaySummaryResult()
    data object Offline : NutritionDaySummaryResult()
    data object Error : NutritionDaySummaryResult()
}

@Serializable
data class DiaryDayListItem(val date: String, val title: String? = null)

@Serializable
data class DiaryDaysPage(
    val days: List<DiaryDayListItem>,
    @SerialName("next_before") val nextBefore: String?,
)

sealed class DiaryDaysResult {
    data class Loaded(val page: DiaryDaysPage) : DiaryDaysResult()
    data object AuthRequired : DiaryDaysResult()
    data object InvalidRequest : DiaryDaysResult()
    data object Offline : DiaryDaysResult()
    data object Error : DiaryDaysResult()
}

@Serializable
data class DiaryDayEntry(val id: String, val transcript: String, val events: List<String>)

@Serializable
data class DiaryDayPage(
    val date: String,
    val entries: List<DiaryDayEntry>,
    @SerialName("next_after") val nextAfter: String?,
    val title: String? = null,
)

sealed class DiaryDayResult {
    data class Loaded(val page: DiaryDayPage) : DiaryDayResult()
    data object AuthRequired : DiaryDayResult()
    data object InvalidRequest : DiaryDayResult()
    data object Offline : DiaryDayResult()
    data object Error : DiaryDayResult()
}

/** A prepared manual day title bound to the current server and account. */
class DiaryDayTitleCommand internal constructor(
    internal val scope: CacheScope,
    internal val path: String,
    internal val body: String,
    private val expectedTitle: String,
) {
    internal fun matches(title: String): Boolean = title == expectedTitle
}

sealed class DiaryDayTitlePreparationResult {
    data class Ready(val command: DiaryDayTitleCommand) : DiaryDayTitlePreparationResult()
    data object AuthRequired : DiaryDayTitlePreparationResult()
    data object InvalidRequest : DiaryDayTitlePreparationResult()
    data object Error : DiaryDayTitlePreparationResult()
}

sealed class DiaryDayTitleWriteResult {
    data class Accepted(val title: String) : DiaryDayTitleWriteResult()
    data object InvalidRequest : DiaryDayTitleWriteResult()
    data object AuthRequired : DiaryDayTitleWriteResult()
    data object Unavailable : DiaryDayTitleWriteResult()
    data object StaleCommand : DiaryDayTitleWriteResult()
    data object Unconfirmed : DiaryDayTitleWriteResult()
}

/** A confirmed diary entry retained by the caller for an explicit retry. */
class DiaryEntryCommand internal constructor(
    internal val scope: CacheScope,
    internal val path: String,
    internal val body: String,
    private val expectedEntry: DiaryDayEntry,
) {
    internal fun matches(receipt: DiaryDayEntry): Boolean = receipt == expectedEntry
}

sealed class DiaryEntryPreparationResult {
    data class Ready(val command: DiaryEntryCommand) : DiaryEntryPreparationResult()
    data object AuthRequired : DiaryEntryPreparationResult()
    data object InvalidRequest : DiaryEntryPreparationResult()
    data object Error : DiaryEntryPreparationResult()
}

sealed class DiaryEntryWriteResult {
    data class Accepted(val entry: DiaryDayEntry) : DiaryEntryWriteResult()
    data object AuthRequired : DiaryEntryWriteResult()
    data object InvalidRequest : DiaryEntryWriteResult()
    data object IdReused : DiaryEntryWriteResult()
    data object StaleCommand : DiaryEntryWriteResult()
    data object Unconfirmed : DiaryEntryWriteResult()
}

/** A confirmed clarification retained by the caller for an explicit retry. */
class DiaryClarificationCommand internal constructor(
    internal val scope: CacheScope,
    internal val path: String,
    internal val body: String,
)

sealed class DiaryClarificationPreparationResult {
    data class Ready(val command: DiaryClarificationCommand) : DiaryClarificationPreparationResult()
    data object AuthRequired : DiaryClarificationPreparationResult()
    data object InvalidRequest : DiaryClarificationPreparationResult()
    data object Error : DiaryClarificationPreparationResult()
}

sealed class DiaryClarificationResult {
    data object Accepted : DiaryClarificationResult()
    data object InvalidRequest : DiaryClarificationResult()
    data object AuthRequired : DiaryClarificationResult()
    data object Unavailable : DiaryClarificationResult()
    data object IdReused : DiaryClarificationResult()
    data object StaleCommand : DiaryClarificationResult()
    data object Unconfirmed : DiaryClarificationResult()
}

@Serializable
data class WellbeingEntry(
    val id: String,
    @Serializable(with = WellbeingRatingSerializer::class) val mood: Int?,
    @Serializable(with = WellbeingRatingSerializer::class) val energy: Int?,
)

@Serializable
data class WellbeingDayPage(
    val date: String,
    val entries: List<WellbeingEntry>,
    @SerialName("next_after") val nextAfter: String?,
)

data class AccountWeightMeasurement(val kilograms: Double, val measuredAtEpochMilliseconds: Long)

sealed class AccountWeightResult {
    data class Loaded(val latest: AccountWeightMeasurement?) : AccountWeightResult()
    data object AuthRequired : AccountWeightResult()
    data object Offline : AccountWeightResult()
    data object Error : AccountWeightResult()
}

sealed class WellbeingDayResult {
    data class Loaded(val page: WellbeingDayPage) : WellbeingDayResult()
    data object AuthRequired : WellbeingDayResult()
    data object InvalidRequest : WellbeingDayResult()
    data object Offline : WellbeingDayResult()
    data object Error : WellbeingDayResult()
}

/** A prepared wellbeing entry retained by the caller for an explicit retry. */
class WellbeingEntryCommand internal constructor(
    internal val scope: CacheScope,
    internal val path: String,
    internal val body: String,
    private val expectedEntry: WellbeingEntry,
) {
    internal fun matches(receipt: WellbeingEntry): Boolean = receipt == expectedEntry
}

sealed class WellbeingEntryPreparationResult {
    data class Ready(val command: WellbeingEntryCommand) : WellbeingEntryPreparationResult()
    data object AuthRequired : WellbeingEntryPreparationResult()
    data object InvalidRequest : WellbeingEntryPreparationResult()
    data object Error : WellbeingEntryPreparationResult()
}

sealed class WellbeingEntryWriteResult {
    data class Accepted(val entry: WellbeingEntry) : WellbeingEntryWriteResult()
    data object AuthRequired : WellbeingEntryWriteResult()
    data object InvalidRequest : WellbeingEntryWriteResult()
    data object IdReused : WellbeingEntryWriteResult()
    data object StaleCommand : WellbeingEntryWriteResult()
    data object Unconfirmed : WellbeingEntryWriteResult()
}

internal fun validWellbeingRatings(mood: Int?, energy: Int?): Boolean =
    (mood != null || energy != null) &&
        (mood == null || mood in wellbeingRatingRange) &&
        (energy == null || energy in wellbeingRatingRange)

private val wellbeingRatingRange = 1..10

private object WellbeingRatingSerializer : JsonTransformingSerializer<Int>(Int.serializer()) {
    override fun transformDeserialize(element: JsonElement): JsonElement {
        // The default Int decoder also accepts quoted numbers.
        if (element is JsonPrimitive && element.isString) {
            throw SerializationException("Wellbeing rating must be a JSON number")
        }
        return element
    }
}

@Serializable
enum class HabitKind {
    @SerialName("simple") SIMPLE,
    @SerialName("compound") COMPOUND,
}

@Serializable
data class HabitListEntry(val id: String, val name: String, val kind: HabitKind)

@Serializable
data class HabitListPage(
    val habits: List<HabitListEntry>,
    @SerialName("next_after") val nextAfter: String?,
)

sealed class HabitListResult {
    data class Loaded(val page: HabitListPage) : HabitListResult()
    data object AuthRequired : HabitListResult()
    data object InvalidRequest : HabitListResult()
    data object Offline : HabitListResult()
    data object Error : HabitListResult()
}

@Serializable
enum class HabitHistoryGrouping(internal val queryValue: String) {
    @SerialName("day") DAY("day"),
    @SerialName("week") WEEK("week"),
    @SerialName("month") MONTH("month"),
}

@Serializable
data class HabitHistory(
    @SerialName("group_by") val grouping: HabitHistoryGrouping,
    val periods: List<HabitHistoryPeriod>,
)

@Serializable
data class HabitHistoryPeriod(
    @SerialName("period_start") val periodStart: String,
    @SerialName("first_day") val firstDay: String,
    @SerialName("last_day") val lastDay: String,
    @SerialName("completed_count") val completedCount: Long,
    @SerialName("goal_total") val goalTotal: String?,
    @SerialName("days_with_goal") val daysWithGoal: Int,
    @SerialName("days_meeting_goal") val daysMeetingGoal: Int,
)

sealed class HabitHistoryResult {
    data class Loaded(val history: HabitHistory) : HabitHistoryResult()
    data object InvalidRequest : HabitHistoryResult()
    data object AuthRequired : HabitHistoryResult()
    data object Unavailable : HabitHistoryResult()
    data object Offline : HabitHistoryResult()
    data object Error : HabitHistoryResult()
}

@Serializable
data class HabitDayParts(
    val date: String,
    @SerialName("completed_count") val completedCount: Long,
    val goal: Int?,
    val parts: List<HabitDayPart>,
)

@Serializable
data class HabitDayPart(
    val id: String,
    val name: String,
    val completed: Boolean,
)

sealed class HabitDayPartsResult {
    data class Loaded(val day: HabitDayParts) : HabitDayPartsResult()
    data object InvalidRequest : HabitDayPartsResult()
    data object AuthRequired : HabitDayPartsResult()
    data object Unavailable : HabitDayPartsResult()
    data object NoParts : HabitDayPartsResult()
    data object Offline : HabitDayPartsResult()
    data object Error : HabitDayPartsResult()
}

sealed class HabitGoalUpdateResult {
    data object Accepted : HabitGoalUpdateResult()
    data object InvalidRequest : HabitGoalUpdateResult()
    data object AuthRequired : HabitGoalUpdateResult()
    data object Unavailable : HabitGoalUpdateResult()
    data object DateConflict : HabitGoalUpdateResult()
    data object UsesParts : HabitGoalUpdateResult()
    data object Unconfirmed : HabitGoalUpdateResult()
}

sealed class HabitCompletionMarkResult {
    data object Accepted : HabitCompletionMarkResult()
    data object InvalidRequest : HabitCompletionMarkResult()
    data object AuthRequired : HabitCompletionMarkResult()
    data object Unavailable : HabitCompletionMarkResult()
    data object CompletionIdReused : HabitCompletionMarkResult()
    data object UsesParts : HabitCompletionMarkResult()
    data object Unconfirmed : HabitCompletionMarkResult()
}

sealed class HabitPartMarkResult {
    data object Accepted : HabitPartMarkResult()
    data object InvalidRequest : HabitPartMarkResult()
    data object AuthRequired : HabitPartMarkResult()
    data object Unavailable : HabitPartMarkResult()
    data object NotStarted : HabitPartMarkResult()
    data object Unconfirmed : HabitPartMarkResult()
}

data class SimpleHabitCreationCommand(val habitId: String, val name: String)

@Serializable
data class SimpleHabit(val id: String, val name: String)

sealed class SimpleHabitCreationResult {
    data class Accepted(val habit: SimpleHabit) : SimpleHabitCreationResult()
    data object InvalidRequest : SimpleHabitCreationResult()
    data object AuthRequired : SimpleHabitCreationResult()
    data object IdReused : SimpleHabitCreationResult()
    data object Unconfirmed : SimpleHabitCreationResult()
}

data class CompoundHabitCreationCommand(
    val habitId: String,
    val name: String,
    val startDate: String,
    val parts: List<String>,
)

@Serializable
data class CompoundHabit(
    val id: String,
    val name: String,
    @SerialName("start_date") val startDate: String,
    val parts: List<CompoundHabitPart>,
)

@Serializable
data class CompoundHabitPart(val id: String, val name: String)

sealed class CompoundHabitCreationResult {
    data class Accepted(val habit: CompoundHabit) : CompoundHabitCreationResult()
    data object InvalidRequest : CompoundHabitCreationResult()
    data object AuthRequired : CompoundHabitCreationResult()
    data object IdReused : CompoundHabitCreationResult()
    data object Unconfirmed : CompoundHabitCreationResult()
}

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

internal fun canonicalUuid(id: String): String? = id.lowercase().takeIf(uuidFormat::matches)

internal fun isValidOperationKey(key: String): Boolean = operationKeyFormat.matches(key)

private val uuidFormat = Regex("[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}")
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
