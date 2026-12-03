package app.history.core

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlin.time.Instant

/** Identifies the account and server that may use a locally saved import. */
data class WeightSyncScope(val origin: String, val accountID: String)

@Serializable
data class AccountWeightSyncState(
    val enabled: Boolean,
    @SerialName("source_id") val sourceID: String?,
    val revision: Long,
    @SerialName("last_synced_at") val lastSyncedAt: String?,
)

@Serializable
data class AccountWeightSample(
    val id: String,
    @SerialName("measured_at") val measuredAt: String,
    val kilograms: Double,
)

enum class WeightSyncStatus {
    READY,
    AUTH_REQUIRED,
    STALE_SCOPE,
    CONFLICT,
    OFFLINE,
    UNAVAILABLE,
    INVALID_REQUEST,
    ERROR,
}

data class WeightSyncResult(val status: WeightSyncStatus, val state: AccountWeightSyncState? = null)

@Serializable
internal data class WeightSyncEnvelope(val sync: AccountWeightSyncState)

@Serializable
internal data class WeightSyncSettingsRequest(
    val enabled: Boolean,
    @SerialName("base_revision") val baseRevision: Long,
    @SerialName("source_id") val sourceID: String? = null,
)

@Serializable
internal data class WeightSyncBatchRequest(
    @SerialName("source_id") val sourceID: String,
    @SerialName("base_revision") val baseRevision: Long,
    val upserts: List<AccountWeightSample>,
    val deletes: List<String>,
)

private const val MAX_WEIGHT_BATCH_CHANGES = 100
private val weightTimestampFormat = Regex(
    """[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2})""",
)

internal fun StoredSession.weightSyncScope(): WeightSyncScope = WeightSyncScope(origin, accountID)

internal fun isWeightWriteRevision(revision: Long): Boolean = revision in 0 until Long.MAX_VALUE

internal fun AccountWeightSyncState.isValid(): Boolean =
    revision >= 0 &&
        (sourceID == null || canonicalUuid(sourceID) == sourceID) &&
        (!enabled || sourceID != null) &&
        (lastSyncedAt == null || (sourceID != null && isWeightTimestamp(lastSyncedAt))) &&
        (revision != 0L || sourceID == null)

internal fun weightSyncBatch(
    sourceID: String,
    baseRevision: Long,
    upserts: List<AccountWeightSample>,
    deletes: List<String>,
): WeightSyncBatchRequest? {
    val source = canonicalUuid(sourceID) ?: return null
    if (!isWeightWriteRevision(baseRevision) || upserts.size > MAX_WEIGHT_BATCH_CHANGES - deletes.size) return null

    val ids = HashSet<String>()
    val samples = upserts.map { sample ->
        val id = canonicalUuid(sample.id) ?: return null
        if (!ids.add(id) || !isWeightTimestamp(sample.measuredAt) ||
            !sample.kilograms.isFinite() || sample.kilograms <= 0
        ) return null
        sample.copy(id = id)
    }
    val removed = deletes.map { input ->
        val id = canonicalUuid(input) ?: return null
        if (!ids.add(id)) return null
        id
    }
    return WeightSyncBatchRequest(source, baseRevision, samples, removed)
}

private fun isWeightTimestamp(value: String): Boolean {
    if (!weightTimestampFormat.matches(value) || value.startsWith("0000")) return false
    return try {
        Instant.parse(value)
        true
    } catch (_: IllegalArgumentException) {
        false
    }
}
