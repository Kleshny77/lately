package app.history.core

import io.ktor.client.HttpClient
import io.ktor.client.HttpClientConfig
import io.ktor.client.plugins.HttpTimeout
import io.ktor.client.request.bearerAuth
import io.ktor.client.request.delete
import io.ktor.client.request.get
import io.ktor.client.request.header
import io.ktor.client.request.parameter
import io.ktor.client.request.patch
import io.ktor.client.request.post
import io.ktor.client.request.put
import io.ktor.client.request.setBody
import io.ktor.client.statement.HttpResponse
import io.ktor.client.statement.bodyAsText
import io.ktor.http.ContentType
import io.ktor.http.HttpHeaders
import io.ktor.http.HttpMethod
import io.ktor.http.HttpStatusCode
import io.ktor.http.URLBuilder
import io.ktor.http.URLProtocol
import io.ktor.http.Url
import io.ktor.http.content.OutgoingContent
import io.ktor.http.content.TextContent
import io.ktor.http.contentType
import io.ktor.http.encodedPath
import io.ktor.utils.io.ByteWriteChannel
import io.ktor.utils.io.writeFully
import kotlinx.io.IOException
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.doubleOrNull
import kotlin.time.Instant

private val localHosts = setOf("127.0.0.1", "localhost", "10.0.2.2")
private const val habitApiPath = "/v1/habits"
private const val habitGoalSegment = "goals"
private val habitGoalRoute = Regex("$habitApiPath/[^/]+/$habitGoalSegment/[^/]+")

internal fun isHabitGoalWrite(method: String, path: String): Boolean =
    method == HttpMethod.Put.value && habitGoalRoute.matches(path)

internal fun originFor(input: String, allowLocalHttp: Boolean): String {
    val address = input.trim()
    require(address.startsWith("https://", ignoreCase = true) ||
        address.startsWith("http://", ignoreCase = true))
    require(address.none { it.isWhitespace() || it.isISOControl() || it in "\\?#" })

    val url = Url(address)
    require(url.host.isNotEmpty() && url.user == null && url.password == null)
    require(url.encodedPath.isEmpty() || url.encodedPath == "/")
    val host = url.host.lowercase()
    require(url.protocol == URLProtocol.HTTPS ||
        (url.protocol == URLProtocol.HTTP && allowLocalHttp && host in localHosts))
    require(url.port in 1..65535)

    return URLBuilder().apply {
        protocol = url.protocol
        this.host = host
        port = url.port
    }.buildString().removeSuffix("/")
}

internal fun HttpClientConfig<*>.configureHistoryHttp() {
    followRedirects = false
    expectSuccess = false
    install(HttpTimeout) {
        requestTimeoutMillis = 15_000
        connectTimeoutMillis = 5_000
        socketTimeoutMillis = 10_000
    }
}

internal class AuthenticationRequired : Exception()
internal class SnapshotRequired : Exception()
internal class MealCreationRejected(val reason: MealCreationRejection) : Exception()
internal class CorrectionRejected(val reason: PortionCorrectionRejection) : Exception()
internal class CorrectionRevisionConflict(val current: MealEntry) : Exception()

internal class HistoryApi(private val http: HttpClient, private val streamHabitGoalBody: Boolean) {
    suspend fun signIn(origin: String, credential: String): IssuedSession {
        val response = http.post("$origin/v1/auth/sessions") {
            contentType(ContentType.Application.Json)
            setBody(historyJson.encodeToString(LoginRequest(credential)))
        }
        response.requireStatus(HttpStatusCode.Created)
        return historyJson.decodeFromString(response.bodyAsText())
    }

    suspend fun snapshot(session: StoredSession): Snapshot {
        val response = http.get("${session.origin}/v1/sync/snapshot") {
            bearerAuth(session.token)
        }
        response.requireStatus(HttpStatusCode.OK)
        return historyJson.decodeFromString(response.bodyAsText())
    }

    suspend fun changes(session: StoredSession, cursor: String): ChangePage {
        val response = http.get("${session.origin}/v1/sync/changes") {
            bearerAuth(session.token)
            parameter("after", cursor)
        }
        if (response.status == HttpStatusCode.Gone) throw SnapshotRequired()
        response.requireStatus(HttpStatusCode.OK)
        return historyJson.decodeFromString(response.bodyAsText())
    }

    suspend fun diaryDays(session: StoredSession, before: String?, limit: Int): DiaryDaysResult {
        val response = http.get("${session.origin}/v1/diary/days") {
            bearerAuth(session.token)
            parameter("limit", limit)
            if (before != null) parameter("before", before)
        }
        if (response.status == HttpStatusCode.BadRequest) return DiaryDaysResult.InvalidRequest
        response.requireStatus(HttpStatusCode.OK)
        val page = historyJson.decodeFromString<DiaryDaysPage>(response.bodyAsText())
        check(page.days.size <= limit)
        var previous = before
        for (day in page.days) {
            check(parseCalendarDate(day.date) != null && (previous == null || day.date < previous))
            previous = day.date
        }
        if (page.nextBefore != null) {
            check(page.days.size == limit && page.nextBefore == previous)
        }
        return DiaryDaysResult.Loaded(page)
    }

    suspend fun diaryDay(session: StoredSession, date: String, after: String?, limit: Int): DiaryDayResult {
        val response = http.get("${session.origin}/v1/diary/days/$date") {
            bearerAuth(session.token)
            parameter("limit", limit)
            if (after != null) parameter("after", after)
        }
        if (response.status == HttpStatusCode.BadRequest) return DiaryDayResult.InvalidRequest
        response.requireStatus(HttpStatusCode.OK)
        val page = historyJson.decodeFromString<DiaryDayPage>(response.bodyAsText())
        check(page.date == date && page.entries.size <= limit)
        var previous = after
        for (entry in page.entries) {
            check(canonicalUuid(entry.id) == entry.id && (previous == null || entry.id > previous))
            previous = entry.id
        }
        if (page.nextAfter != null) {
            check(page.entries.size == limit && page.nextAfter == previous)
        }
        return DiaryDayResult.Loaded(page)
    }

    suspend fun sendDiaryDayTitle(session: StoredSession, command: DiaryDayTitleCommand): DiaryDayTitleWriteResult {
        val response = http.put(session.origin + command.path) {
            bearerAuth(session.token)
            contentType(ContentType.Application.Json)
            setBody(command.body)
        }
        return when (response.status) {
            HttpStatusCode.OK -> {
                val title = historyJson.decodeFromString<DiaryDayTitlePayload>(response.bodyAsText()).title
                if (command.matches(title)) DiaryDayTitleWriteResult.Accepted(title) else DiaryDayTitleWriteResult.Unconfirmed
            }
            HttpStatusCode.BadRequest -> DiaryDayTitleWriteResult.InvalidRequest
            HttpStatusCode.Unauthorized -> DiaryDayTitleWriteResult.AuthRequired
            HttpStatusCode.NotFound -> if (response.errorCode() == "diary_day_not_found") {
                DiaryDayTitleWriteResult.Unavailable
            } else {
                DiaryDayTitleWriteResult.Unconfirmed
            }
            else -> DiaryDayTitleWriteResult.Unconfirmed
        }
    }

    suspend fun sendDiaryEntry(session: StoredSession, command: DiaryEntryCommand): DiaryEntryWriteResult {
        val response = http.put(session.origin + command.path) {
            bearerAuth(session.token)
            contentType(ContentType.Application.Json)
            setBody(command.body)
        }
        return when (response.status) {
            HttpStatusCode.Created, HttpStatusCode.OK -> {
                val entry = historyJson.decodeFromString<DiaryDayEntry>(response.bodyAsText())
                if (command.matches(entry)) DiaryEntryWriteResult.Accepted(entry) else DiaryEntryWriteResult.Unconfirmed
            }
            HttpStatusCode.BadRequest -> DiaryEntryWriteResult.InvalidRequest
            HttpStatusCode.Unauthorized -> DiaryEntryWriteResult.AuthRequired
            HttpStatusCode.Conflict -> if (response.errorCode() == "diary_entry_id_reused") {
                DiaryEntryWriteResult.IdReused
            } else {
                DiaryEntryWriteResult.Unconfirmed
            }
            else -> DiaryEntryWriteResult.Unconfirmed
        }
    }

    suspend fun sendDiaryClarification(
        session: StoredSession,
        command: DiaryClarificationCommand,
    ): DiaryClarificationResult {
        val response = http.put(session.origin + command.path) {
            bearerAuth(session.token)
            contentType(ContentType.Application.Json)
            setBody(command.body)
        }
        return when (response.status) {
            HttpStatusCode.Created, HttpStatusCode.NoContent -> DiaryClarificationResult.Accepted
            HttpStatusCode.BadRequest -> DiaryClarificationResult.InvalidRequest
            HttpStatusCode.Unauthorized -> DiaryClarificationResult.AuthRequired
            HttpStatusCode.NotFound -> DiaryClarificationResult.Unavailable
            HttpStatusCode.Conflict -> if (response.errorCode() == "clarification_id_reused") {
                DiaryClarificationResult.IdReused
            } else {
                DiaryClarificationResult.Unconfirmed
            }
            else -> DiaryClarificationResult.Unconfirmed
        }
    }

    suspend fun latestAccountWeight(session: StoredSession): AccountWeightMeasurement? {
        val response = http.get("${session.origin}/v1/health/weight") {
            bearerAuth(session.token)
            parameter("limit", 1)
        }
        response.requireStatus(HttpStatusCode.OK)
        val measurement = historyJson.decodeFromString<AccountWeightResponse>(response.bodyAsText()).latest
            ?: return null
        val kilograms = checkNotNull(measurement.kilograms.doubleOrNull)
        check(!measurement.kilograms.isString && kilograms.isFinite() && kilograms > 0)
        return AccountWeightMeasurement(kilograms, Instant.parse(measurement.measuredAt).toEpochMilliseconds())
    }

    suspend fun loadFoodDayNight(session: StoredSession, date: String): FoodDayNightSnapshot {
        val response = http.get("${session.origin}$foodDayNightsPath/$date") {
            bearerAuth(session.token)
        }
        response.requireStatus(HttpStatusCode.OK)
        return historyJson.decodeFromString<FoodDayNightResponse>(response.bodyAsText()).snapshot(date, session.scope())
    }

    suspend fun loadFoodDayOverview(session: StoredSession, date: String): FoodDayOverview {
        val response = http.get("${session.origin}/v1/nutrition/food-days/$date/overview") {
            bearerAuth(session.token)
            header(HttpHeaders.CacheControl, "no-cache, no-store")
        }
        response.requireStatus(HttpStatusCode.OK)
        return historyJson.decodeFromString<FoodDayOverview>(response.bodyAsText()).validatedFor(date)
    }

    suspend fun sendFoodDayNight(session: StoredSession, command: FoodDayNightCommand): FoodDayNightWriteResult {
        val response = http.put("${session.origin}$foodDayNightsPath/${command.date}") {
            bearerAuth(session.token)
            contentType(ContentType.Application.Json)
            setBody(command.body)
        }
        return when (response.status) {
            HttpStatusCode.OK -> {
                val snapshot = historyJson.decodeFromString<FoodDayNightResponse>(response.bodyAsText())
                    .snapshot(command.date, session.scope())
                check(snapshot.revision == command.acceptedRevision && snapshot.interval == command.interval)
                FoodDayNightWriteResult.Accepted(snapshot)
            }
            HttpStatusCode.Conflict -> if (response.errorCode() == "revision_conflict") {
                FoodDayNightWriteResult.Conflict
            } else {
                FoodDayNightWriteResult.Unconfirmed
            }
            HttpStatusCode.Unauthorized -> FoodDayNightWriteResult.AuthRequired
            HttpStatusCode.BadRequest -> FoodDayNightWriteResult.InvalidRequest
            else -> FoodDayNightWriteResult.Unconfirmed
        }
    }

    suspend fun wellbeingDay(session: StoredSession, date: String, after: String?, limit: Int): WellbeingDayResult {
        val response = http.get("${session.origin}/v1/wellbeing/days/$date") {
            bearerAuth(session.token)
            parameter("limit", limit)
            if (after != null) parameter("after", after)
        }
        if (response.status == HttpStatusCode.BadRequest) return WellbeingDayResult.InvalidRequest
        response.requireStatus(HttpStatusCode.OK)
        val page = historyJson.decodeFromString<WellbeingDayPage>(response.bodyAsText())
        check(page.date == date && page.entries.size <= limit)
        // The server paginates by insertion order. UUIDs only identify entries.
        val ids = mutableSetOf<String>()
        for (entry in page.entries) {
            check(canonicalUuid(entry.id) == entry.id && entry.id != after && ids.add(entry.id))
            check(validWellbeingRatings(entry.mood, entry.energy))
        }
        if (page.nextAfter != null) {
            check(page.entries.size == limit && page.nextAfter == page.entries.last().id)
        }
        return WellbeingDayResult.Loaded(page)
    }

    suspend fun sendWellbeingEntry(
        session: StoredSession,
        command: WellbeingEntryCommand,
    ): WellbeingEntryWriteResult {
        val response = http.put(session.origin + command.path) {
            bearerAuth(session.token)
            contentType(ContentType.Application.Json)
            setBody(command.body)
        }
        return when (response.status) {
            HttpStatusCode.OK, HttpStatusCode.Created -> {
                val entry = historyJson.decodeFromString<WellbeingEntry>(response.bodyAsText())
                if (command.matches(entry)) {
                    WellbeingEntryWriteResult.Accepted(entry)
                } else {
                    WellbeingEntryWriteResult.Unconfirmed
                }
            }
            HttpStatusCode.BadRequest -> WellbeingEntryWriteResult.InvalidRequest
            HttpStatusCode.Unauthorized -> WellbeingEntryWriteResult.AuthRequired
            HttpStatusCode.Conflict -> if (response.errorCode() == "wellbeing_entry_id_reused") {
                WellbeingEntryWriteResult.IdReused
            } else {
                WellbeingEntryWriteResult.Unconfirmed
            }
            else -> WellbeingEntryWriteResult.Unconfirmed
        }
    }

    suspend fun habitList(session: StoredSession, after: String?, limit: Int): HabitListResult {
        val response = http.get("${session.origin}/v1/habits") {
            bearerAuth(session.token)
            parameter("limit", limit)
            if (after != null) parameter("after", after)
        }
        if (response.status == HttpStatusCode.BadRequest) return HabitListResult.InvalidRequest
        response.requireStatus(HttpStatusCode.OK)
        val page = historyJson.decodeFromString<HabitListPage>(response.bodyAsText())
        check(page.habits.size <= limit)
        var previous = after
        for (habit in page.habits) {
            // Canonical UUID text has the same order as the underlying UUID bytes.
            check(canonicalUuid(habit.id) == habit.id && (previous == null || habit.id > previous))
            previous = habit.id
        }
        if (page.nextAfter != null) {
            check(page.habits.size == limit && page.nextAfter == previous)
        }
        return HabitListResult.Loaded(page)
    }

    suspend fun habitHistory(
        session: StoredSession,
        habitId: String,
        from: String,
        to: String,
        grouping: HabitHistoryGrouping,
    ): HabitHistoryResult {
        val response = http.get("${session.origin}/v1/habits/$habitId/history") {
            bearerAuth(session.token)
            parameter("from", from)
            parameter("to", to)
            parameter("group_by", grouping.queryValue)
        }
        when (response.status) {
            HttpStatusCode.BadRequest -> return HabitHistoryResult.InvalidRequest
            HttpStatusCode.NotFound -> return HabitHistoryResult.Unavailable
        }
        response.requireStatus(HttpStatusCode.OK)
        val history = historyJson.decodeFromString<HabitHistory>(response.bodyAsText())
        check(history.grouping == grouping && history.periods.isNotEmpty())
        check(history.periods.all { it.goalTotal == null || goalTotalFormat.matches(it.goalTotal) })
        return HabitHistoryResult.Loaded(history)
    }

    suspend fun habitDayParts(session: StoredSession, habitId: String, date: String): HabitDayPartsResult {
        val response = http.get("${session.origin}/v1/habits/$habitId/parts") {
            bearerAuth(session.token)
            parameter("date", date)
        }
        when (response.status) {
            HttpStatusCode.BadRequest -> return HabitDayPartsResult.InvalidRequest
            HttpStatusCode.NotFound -> return HabitDayPartsResult.Unavailable
            HttpStatusCode.Conflict -> {
                if (response.errorCode() == "habit_has_no_parts") return HabitDayPartsResult.NoParts
            }
        }
        response.requireStatus(HttpStatusCode.OK)
        val day = historyJson.decodeFromString<HabitDayParts>(response.bodyAsText())
        check(day.date == date)
        return HabitDayPartsResult.Loaded(day)
    }

    suspend fun setHabitGoal(session: StoredSession, habitId: String, date: String, timesPerDay: Long?): HabitGoalUpdateResult {
        val payload = historyJson.encodeToString(HabitGoalRequest(timesPerDay))
        val response = http.put("${session.origin}$habitApiPath/$habitId/$habitGoalSegment/$date") {
            bearerAuth(session.token)
            setBody(if (streamHabitGoalBody) streamedHabitGoalBody(payload) else TextContent(payload, ContentType.Application.Json))
        }
        when (response.status) {
            HttpStatusCode.BadRequest -> return HabitGoalUpdateResult.InvalidRequest
            HttpStatusCode.NotFound -> return HabitGoalUpdateResult.Unavailable
            HttpStatusCode.Conflict -> {
                when (response.errorCode()) {
                    "habit_goal_date_conflict" -> return HabitGoalUpdateResult.DateConflict
                    "habit_uses_parts" -> return HabitGoalUpdateResult.UsesParts
                }
            }
        }
        response.requireStatus(HttpStatusCode.NoContent)
        return HabitGoalUpdateResult.Accepted
    }

    suspend fun markHabitCompletion(
        session: StoredSession,
        habitId: String,
        completionId: String,
        date: String,
    ): HabitCompletionMarkResult {
        val response = http.put("${session.origin}/v1/habits/$habitId/completions/$completionId") {
            bearerAuth(session.token)
            contentType(ContentType.Application.Json)
            setBody(historyJson.encodeToString(HabitCompletionRequest(date)))
        }
        when (response.status) {
            HttpStatusCode.BadRequest -> return HabitCompletionMarkResult.InvalidRequest
            HttpStatusCode.NotFound -> return HabitCompletionMarkResult.Unavailable
            HttpStatusCode.Conflict -> {
                when (response.errorCode()) {
                    "completion_id_reused" -> return HabitCompletionMarkResult.CompletionIdReused
                    "habit_uses_parts" -> return HabitCompletionMarkResult.UsesParts
                }
            }
        }
        response.requireStatus(HttpStatusCode.NoContent)
        return HabitCompletionMarkResult.Accepted
    }

    suspend fun markHabitPart(session: StoredSession, habitId: String, partId: String, date: String): HabitPartMarkResult {
        val response = http.put("${session.origin}/v1/habits/$habitId/parts/$partId/completions/$date") {
            bearerAuth(session.token)
        }
        when (response.status) {
            HttpStatusCode.BadRequest -> return HabitPartMarkResult.InvalidRequest
            HttpStatusCode.NotFound -> return HabitPartMarkResult.Unavailable
            HttpStatusCode.Conflict -> {
                if (response.errorCode() == "habit_not_started") return HabitPartMarkResult.NotStarted
            }
        }
        response.requireStatus(HttpStatusCode.NoContent)
        return HabitPartMarkResult.Accepted
    }

    suspend fun createSimpleHabit(session: StoredSession, habitId: String, name: String): SimpleHabitCreationResult {
        val response = http.put("${session.origin}/v1/habits/$habitId") {
            bearerAuth(session.token)
            contentType(ContentType.Application.Json)
            setBody(historyJson.encodeToString(CreateSimpleHabitRequest(name)))
        }
        when (response.status) {
            HttpStatusCode.BadRequest -> return SimpleHabitCreationResult.InvalidRequest
            HttpStatusCode.Conflict -> {
                if (response.errorCode() == "habit_id_reused") return SimpleHabitCreationResult.IdReused
            }
        }
        if (response.status != HttpStatusCode.OK) response.requireStatus(HttpStatusCode.Created)
        val habit = historyJson.decodeFromString<SimpleHabit>(response.bodyAsText())
        check(habit.id == habitId && habit.name.isNotEmpty() && habit.name == name.trim { it.isGoWhitespace() })
        return SimpleHabitCreationResult.Accepted(habit)
    }

    suspend fun createCompoundHabit(
        session: StoredSession,
        habitId: String,
        command: CompoundHabitCreationCommand,
    ): CompoundHabitCreationResult {
        val request = CreateCompoundHabitRequest(command.name, command.startDate, command.parts.toList())
        val response = http.put("${session.origin}/v1/habits/$habitId/compound") {
            bearerAuth(session.token)
            contentType(ContentType.Application.Json)
            setBody(historyJson.encodeToString(request))
        }
        when (response.status) {
            HttpStatusCode.BadRequest -> return CompoundHabitCreationResult.InvalidRequest
            HttpStatusCode.Conflict -> {
                if (response.errorCode() == "habit_id_reused") return CompoundHabitCreationResult.IdReused
            }
        }
        if (response.status != HttpStatusCode.OK) response.requireStatus(HttpStatusCode.Created)
        val habit = historyJson.decodeFromString<CompoundHabit>(response.bodyAsText())
        check(habit.id == habitId && habit.startDate == request.startDate && habit.parts.size == request.parts.size)
        check(habit.name == request.name.trim { it.isGoWhitespace() } && habit.parts.size >= 2)
        val partIds = mutableSetOf<String>()
        check(habit.parts.indices.all { index ->
            val part = habit.parts[index]
            canonicalUuid(part.id) == part.id && partIds.add(part.id) &&
                part.name == request.parts[index].trim { it.isGoWhitespace() }
        })
        return CompoundHabitCreationResult.Accepted(habit)
    }

    suspend fun createMealFromVoice(session: StoredSession, command: VoiceMealCommand): MealEntry {
        if (!isValidOperationKey(command.idempotencyKey)) {
            throw MealCreationRejected(MealCreationRejection.INVALID_REQUEST)
        }

        val response = http.post("${session.origin}/v1/meals") {
            bearerAuth(session.token)
            header("Idempotency-Key", command.idempotencyKey)
            contentType(ContentType.Application.Json)
            setBody(encodeVoiceMealRequest(command))
        }
        when (response.status) {
            HttpStatusCode.BadRequest -> throw MealCreationRejected(MealCreationRejection.INVALID_REQUEST)
            HttpStatusCode.Conflict -> {
                val conflict = historyJson.decodeFromString<MealConflict>(response.bodyAsText())
                if (conflict.code == "operation_id_reused") {
                    throw MealCreationRejected(MealCreationRejection.OPERATION_KEY_REUSED)
                }
            }
        }
        response.requireStatus(HttpStatusCode.Created)
        return historyJson.decodeFromString<MealEntry>(response.bodyAsText()).also { receipt ->
            check(
                canonicalUuid(receipt.id) == receipt.id && receipt.revision == 1L &&
                    receipt.grams == command.grams && receipt.date == command.date,
            )
        }
    }

    suspend fun correctPortion(
        session: StoredSession,
        command: PortionCorrectionCommand,
        transcript: String?,
    ): MealEntry {
        val id = canonicalUuid(command.mealId) ?: throw CorrectionRejected(PortionCorrectionRejection.MEAL_NOT_FOUND)
        if (!isValidOperationKey(command.idempotencyKey)) {
            throw CorrectionRejected(PortionCorrectionRejection.INVALID_REQUEST)
        }

        val response = http.patch("${session.origin}/v1/meals/$id/portion") {
            bearerAuth(session.token)
            header("Idempotency-Key", command.idempotencyKey)
            contentType(ContentType.Application.Json)
            setBody(historyJson.encodeToString(CorrectionRequest(command.grams, command.expectedRevision, transcript)))
        }
        when (response.status) {
            HttpStatusCode.BadRequest -> throw CorrectionRejected(PortionCorrectionRejection.INVALID_REQUEST)
            HttpStatusCode.NotFound -> throw CorrectionRejected(PortionCorrectionRejection.MEAL_NOT_FOUND)
            HttpStatusCode.Conflict -> {
                val conflict = historyJson.decodeFromString<MealConflict>(response.bodyAsText())
                when (conflict.code) {
                    "revision_conflict" -> {
                        val current = checkNotNull(conflict.current)
                        check(current.id == id)
                        throw CorrectionRevisionConflict(current)
                    }
                    "operation_id_reused" -> throw CorrectionRejected(PortionCorrectionRejection.OPERATION_KEY_REUSED)
                    "prepared_portion_requires_fraction" ->
                        throw CorrectionRejected(PortionCorrectionRejection.PREPARED_PORTION_REQUIRES_FRACTION)
                }
            }
        }
        response.requireStatus(HttpStatusCode.OK)
        return historyJson.decodeFromString<MealEntry>(response.bodyAsText()).also { receipt ->
            check(receipt.id == id)
        }
    }

    suspend fun revoke(session: StoredSession) {
        val response = http.delete("${session.origin}/v1/auth/session") {
            bearerAuth(session.token)
        }
        response.requireStatus(HttpStatusCode.NoContent)
    }
}

private fun streamedHabitGoalBody(payload: String): OutgoingContent.WriteChannelContent {
    val bytes = payload.encodeToByteArray()
    // Darwin hands URLSession a body stream without providing a replacement stream on recovery.
    return object : OutgoingContent.WriteChannelContent() {
        override val contentType = ContentType.Application.Json
        override val contentLength = bytes.size.toLong()

        override suspend fun writeTo(channel: ByteWriteChannel) {
            channel.writeFully(bytes)
        }
    }
}

private val goalTotalFormat = Regex("0|[1-9][0-9]*")

private suspend fun HttpResponse.errorCode(): String =
    historyJson.decodeFromString<HistoryApiError>(bodyAsText()).code

@Serializable
private data class HistoryApiError(val code: String)

private fun HttpResponse.requireStatus(expected: HttpStatusCode) {
    if (status == HttpStatusCode.Unauthorized) throw AuthenticationRequired()
    if (status == HttpStatusCode.BadGateway ||
        status == HttpStatusCode.ServiceUnavailable ||
        status == HttpStatusCode.GatewayTimeout
    ) {
        throw IOException("History API is unavailable")
    }
    check(status == expected) { "Unexpected history API response" }
}

@Serializable
private data class AccountWeightResponse(val latest: AccountWeightPayload?)

@Serializable
private data class AccountWeightPayload(
    val kilograms: JsonPrimitive,
    @SerialName("measured_at") val measuredAt: String,
)

@Serializable
private data class LoginRequest(val credential: String)

internal fun encodeDiaryDayTitleRequest(title: String): String = historyJson.encodeToString(DiaryDayTitlePayload(title))

@Serializable
private data class DiaryDayTitlePayload(val title: String)

internal fun encodeDiaryEntryRequest(transcript: String, events: List<String>): String =
    historyJson.encodeToString(DiaryEntryRequest(transcript, events))

@Serializable
private data class DiaryEntryRequest(val transcript: String, val events: List<String>)

internal fun encodeDiaryClarificationRequest(event: String): String =
    historyJson.encodeToString(DiaryClarificationRequest(event))

@Serializable
private data class DiaryClarificationRequest(val event: String)

internal fun encodeWellbeingEntryRequest(mood: Int?, energy: Int?): String =
    historyJson.encodeToString(WellbeingEntryRequest(mood, energy))

@Serializable
private data class WellbeingEntryRequest(val mood: Int?, val energy: Int?)

@Serializable
private data class HabitGoalRequest(@SerialName("times_per_day") val timesPerDay: Long?)

@Serializable
private data class HabitCompletionRequest(val date: String)

@Serializable
private data class CreateSimpleHabitRequest(val name: String)

@Serializable
private data class CreateCompoundHabitRequest(
    val name: String,
    @SerialName("start_date") val startDate: String,
    val parts: List<String>,
)

internal fun encodeVoiceMealRequest(command: VoiceMealCommand): String =
    historyJson.encodeToString(VoiceMealRequest(command.name, command.date, command.grams, command.transcript))

@Serializable
private data class VoiceMealRequest(
    val name: String,
    val date: String,
    val grams: Int,
    @SerialName("voice_transcript") val transcript: String,
)

@Serializable
private data class CorrectionRequest(
    val grams: Int,
    val revision: Long,
    @SerialName("voice_transcript") val transcript: String? = null,
)

@Serializable
private data class MealConflict(val code: String, val current: MealEntry? = null)
