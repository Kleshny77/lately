package app.history.core

import io.ktor.client.HttpClient
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import kotlinx.io.IOException
import kotlin.uuid.Uuid

private const val maxHabitTimesPerDay = 9_007_199_254_740_991L

class HistoryClient internal constructor(
    private val api: HistoryApi,
    private val cache: HistoryCache,
    private val vault: SessionVault,
    private val allowLocalHttp: Boolean,
) {
    private val lock = Mutex()

    suspend fun cached(): HistoryState = serialized {
        val session = readSession()
        if (session == null) signedOut() else state(session, HistoryStatus.CACHED)
    }

    suspend fun refresh(): HistoryState = serialized {
        val session = readSession() ?: return@serialized signedOut()
        synchronize(session)
    }

    /** Reads saved diary days newest first. Pass nextBefore to request the next page. */
    suspend fun diaryDays(before: String? = null, limit: Int = 20): DiaryDaysResult =
        serialized(onFailure = { DiaryDaysResult.Error }) {
            val session = readSession() ?: return@serialized DiaryDaysResult.AuthRequired
            if (limit !in 1..100 || (before != null && parseCalendarDate(before) == null)) {
                return@serialized DiaryDaysResult.InvalidRequest
            }
            try {
                api.diaryDays(session, before, limit)
            } catch (_: AuthenticationRequired) {
                DiaryDaysResult.AuthRequired
            } catch (_: IOException) {
                DiaryDaysResult.Offline
            }
        }

    /** Reads one page of the chosen diary day. Pass its nextAfter to request the next page. */
    suspend fun diaryDay(date: String, after: String? = null, limit: Int = 20): DiaryDayResult =
        serialized(onFailure = { DiaryDayResult.Error }) {
            val session = readSession() ?: return@serialized DiaryDayResult.AuthRequired
            if (parseCalendarDate(date) == null || limit !in 1..100) {
                return@serialized DiaryDayResult.InvalidRequest
            }
            val cursor = after?.let { canonicalUuid(it) ?: return@serialized DiaryDayResult.InvalidRequest }
            try {
                api.diaryDay(session, date, cursor, limit)
            } catch (_: AuthenticationRequired) {
                DiaryDayResult.AuthRequired
            } catch (_: IOException) {
                DiaryDayResult.Offline
            }
        }

    /** Prepares a manual day title for the current account and server without sending it. */
    suspend fun prepareDiaryDayTitle(date: String, title: String): DiaryDayTitlePreparationResult =
        serialized(onFailure = { DiaryDayTitlePreparationResult.Error }) {
            val session = readSession() ?: return@serialized DiaryDayTitlePreparationResult.AuthRequired
            if (parseCalendarDate(date) == null || title.length > DIARY_DAY_TITLE_BODY_LIMIT_BYTES ||
                !title.isValidConfirmedText()
            ) {
                return@serialized DiaryDayTitlePreparationResult.InvalidRequest
            }
            val body = encodeDiaryDayTitleRequest(title)
            if (body.encodeToByteArray().size > DIARY_DAY_TITLE_BODY_LIMIT_BYTES) {
                return@serialized DiaryDayTitlePreparationResult.InvalidRequest
            }
            val path = "/v1/diary/days/$date/title"
            DiaryDayTitlePreparationResult.Ready(DiaryDayTitleCommand(session.scope(), path, body, title))
        }

    /**
     * Submits one PUT per call. After an unconfirmed reply, reread the current title with [diaryDay].
     * Only the write acknowledgment confirms manual mode. Resend the same command explicitly
     * only while the replacement still reflects the user's intent.
     */
    suspend fun sendDiaryDayTitle(command: DiaryDayTitleCommand): DiaryDayTitleWriteResult =
        serialized(onFailure = { DiaryDayTitleWriteResult.Unconfirmed }) {
            val session = readSession() ?: return@serialized DiaryDayTitleWriteResult.AuthRequired
            if (session.scope() != command.scope) return@serialized DiaryDayTitleWriteResult.StaleCommand
            api.sendDiaryDayTitle(session, command)
        }

    /** Prepares an entry for the current account and server without sending it. */
    suspend fun prepareDiaryEntry(
        date: String,
        entryId: String,
        transcript: String,
        events: List<String>,
    ): DiaryEntryPreparationResult = serialized(onFailure = { DiaryEntryPreparationResult.Error }) {
        val session = readSession() ?: return@serialized DiaryEntryPreparationResult.AuthRequired
        val id = canonicalUuid(entryId)
        if (parseCalendarDate(date) == null || id == null ||
            transcript.length > DIARY_ENTRY_BODY_LIMIT_BYTES || !transcript.isValidConfirmedText(allowBlank = true)
        ) {
            return@serialized DiaryEntryPreparationResult.InvalidRequest
        }

        // UTF-16 length and the event strings' surrounding quotes bound the JSON size from below.
        var remainingBytes = DIARY_ENTRY_BODY_LIMIT_BYTES - transcript.length
        val snapshot = mutableListOf<String>()
        for (event in events) {
            if (event.length > remainingBytes - 2 || !event.isValidConfirmedText(allowBlank = true)) {
                return@serialized DiaryEntryPreparationResult.InvalidRequest
            }
            remainingBytes -= event.length + 2
            snapshot.add(event)
        }
        val body = encodeDiaryEntryRequest(transcript, snapshot)
        if (body.encodeToByteArray().size > DIARY_ENTRY_BODY_LIMIT_BYTES) {
            return@serialized DiaryEntryPreparationResult.InvalidRequest
        }
        val path = "/v1/diary/days/$date/entries/$id"
        val expected = DiaryDayEntry(id, transcript, snapshot)
        DiaryEntryPreparationResult.Ready(DiaryEntryCommand(session.scope(), path, body, expected))
    }

    /** Sends the prepared entry once. Retry an unconfirmed result with the same command. */
    suspend fun sendDiaryEntry(command: DiaryEntryCommand): DiaryEntryWriteResult =
        serialized(onFailure = { DiaryEntryWriteResult.Unconfirmed }) {
            val session = readSession() ?: return@serialized DiaryEntryWriteResult.AuthRequired
            if (session.scope() != command.scope) return@serialized DiaryEntryWriteResult.StaleCommand
            api.sendDiaryEntry(session, command)
        }

    /** Prepares the confirmed event for the current account and server without sending it. */
    suspend fun prepareDiaryClarification(
        date: String,
        entryId: String,
        clarificationId: String,
        event: String,
    ): DiaryClarificationPreparationResult = serialized(onFailure = { DiaryClarificationPreparationResult.Error }) {
        val session = readSession() ?: return@serialized DiaryClarificationPreparationResult.AuthRequired
        val entry = canonicalUuid(entryId)
        val clarification = canonicalUuid(clarificationId)
        if (parseCalendarDate(date) == null || entry == null || clarification == null ||
            event.length > DIARY_CLARIFICATION_BODY_LIMIT_BYTES || !event.isValidConfirmedText()
        ) {
            return@serialized DiaryClarificationPreparationResult.InvalidRequest
        }
        val body = encodeDiaryClarificationRequest(event)
        if (body.encodeToByteArray().size > DIARY_CLARIFICATION_BODY_LIMIT_BYTES) {
            return@serialized DiaryClarificationPreparationResult.InvalidRequest
        }
        val path = "/v1/diary/days/$date/entries/$entry/clarifications/$clarification"
        DiaryClarificationPreparationResult.Ready(DiaryClarificationCommand(session.scope(), path, body))
    }

    /** Sends the prepared command once. Retry an unconfirmed result with the same command. */
    suspend fun sendDiaryClarification(command: DiaryClarificationCommand): DiaryClarificationResult =
        serialized(onFailure = { DiaryClarificationResult.Unconfirmed }) {
            val session = readSession() ?: return@serialized DiaryClarificationResult.AuthRequired
            if (session.scope() != command.scope) return@serialized DiaryClarificationResult.StaleCommand
            api.sendDiaryClarification(session, command)
        }

    /** Reads the latest weight saved in the active account. */
    suspend fun latestAccountWeight(): AccountWeightResult =
        serialized(onFailure = { AccountWeightResult.Error }) {
            val session = readSession() ?: return@serialized AccountWeightResult.AuthRequired
            try {
                AccountWeightResult.Loaded(api.latestAccountWeight(session))
            } catch (_: AuthenticationRequired) {
                AccountWeightResult.AuthRequired
            } catch (_: IOException) {
                AccountWeightResult.Offline
            }
        }

    /** Reads the account's confirmed main night for the local calendar date of its wake. */
    suspend fun loadFoodDayNight(date: String): FoodDayNightReadResult =
        serialized(onFailure = { FoodDayNightReadResult.Error }) {
            val session = readSession() ?: return@serialized FoodDayNightReadResult.AuthRequired
            if (parseCalendarDate(date) == null) return@serialized FoodDayNightReadResult.Error
            try {
                FoodDayNightReadResult.Loaded(api.loadFoodDayNight(session, date))
            } catch (_: AuthenticationRequired) {
                FoodDayNightReadResult.AuthRequired
            } catch (_: IOException) {
                FoodDayNightReadResult.Offline
            }
        }

    /** Reads the account's current food-day projection without using the calendar history cache. */
    suspend fun loadFoodDayOverview(date: String): FoodDayOverviewResult =
        serialized(onFailure = { FoodDayOverviewResult.Error }) {
            val session = readSession() ?: return@serialized FoodDayOverviewResult.AuthRequired
            if (parseCalendarDate(date) == null) return@serialized FoodDayOverviewResult.Error
            try {
                FoodDayOverviewResult.Loaded(api.loadFoodDayOverview(session, date))
            } catch (_: AuthenticationRequired) {
                FoodDayOverviewResult.AuthRequired
            } catch (_: IOException) {
                FoodDayOverviewResult.Offline
            }
        }

    /** Prepares an explicitly chosen interval, or an explicit withdrawal when interval is null. */
    suspend fun prepareFoodDayNight(
        snapshot: FoodDayNightSnapshot,
        interval: FoodDayNightInterval?,
    ): FoodDayNightPreparationResult = serialized(onFailure = { FoodDayNightPreparationResult.Error }) {
        val session = readSession() ?: return@serialized FoodDayNightPreparationResult.AuthRequired
        if (session.scope() != snapshot.scope) return@serialized FoodDayNightPreparationResult.StaleCommand
        val normalized = interval?.let {
            normalizeFoodDayNightInterval(it) ?: return@serialized FoodDayNightPreparationResult.InvalidRequest
        }
        val body = historyJson.encodeToString(FoodDayNightRequest(
            snapshot.revision, normalized?.startsAt, normalized?.wakesAt, normalized?.timeZone,
        ))
        val acceptedRevision = if (snapshot.revision > 0 && snapshot.interval == normalized) {
            snapshot.revision
        } else {
            snapshot.revision + 1
        }
        FoodDayNightPreparationResult.Ready(FoodDayNightCommand(
            snapshot.scope, snapshot.date, body, acceptedRevision, normalized,
        ))
    }

    /** Sends one PUT. Retry an unconfirmed response with this command. After conflict, reread. */
    suspend fun sendFoodDayNight(command: FoodDayNightCommand): FoodDayNightWriteResult =
        serialized(onFailure = { FoodDayNightWriteResult.Unconfirmed }) {
            val session = readSession() ?: return@serialized FoodDayNightWriteResult.AuthRequired
            if (session.scope() != command.scope) return@serialized FoodDayNightWriteResult.StaleCommand
            api.sendFoodDayNight(session, command)
        }

    /** Reads a day's wellbeing entries in insertion order. Pass nextAfter to continue. */
    suspend fun wellbeingDay(date: String, after: String? = null, limit: Int = 20): WellbeingDayResult =
        serialized(onFailure = { WellbeingDayResult.Error }) {
            val session = readSession() ?: return@serialized WellbeingDayResult.AuthRequired
            if (parseCalendarDate(date) == null || limit !in 1..MAX_WELLBEING_DAY_LIMIT) {
                return@serialized WellbeingDayResult.InvalidRequest
            }
            val cursor = after?.let { canonicalUuid(it) ?: return@serialized WellbeingDayResult.InvalidRequest }
            try {
                api.wellbeingDay(session, date, cursor, limit)
            } catch (_: AuthenticationRequired) {
                WellbeingDayResult.AuthRequired
            } catch (_: IOException) {
                WellbeingDayResult.Offline
            }
        }

    /** Prepares an entry for the current account and server without sending it. */
    suspend fun prepareWellbeingEntry(
        date: String,
        entryId: String,
        mood: Int?,
        energy: Int?,
    ): WellbeingEntryPreparationResult = serialized(onFailure = { WellbeingEntryPreparationResult.Error }) {
        val session = readSession() ?: return@serialized WellbeingEntryPreparationResult.AuthRequired
        val id = canonicalUuid(entryId)
        if (parseCalendarDate(date) == null || id == null || !validWellbeingRatings(mood, energy)) {
            return@serialized WellbeingEntryPreparationResult.InvalidRequest
        }
        val path = "/v1/wellbeing/days/$date/entries/$id"
        val body = encodeWellbeingEntryRequest(mood, energy)
        val expected = WellbeingEntry(id, mood, energy)
        WellbeingEntryPreparationResult.Ready(WellbeingEntryCommand(session.scope(), path, body, expected))
    }

    /** Sends the prepared entry once. Retry an unconfirmed result with the same command. */
    suspend fun sendWellbeingEntry(command: WellbeingEntryCommand): WellbeingEntryWriteResult =
        serialized(onFailure = { WellbeingEntryWriteResult.Unconfirmed }) {
            val session = readSession() ?: return@serialized WellbeingEntryWriteResult.AuthRequired
            if (session.scope() != command.scope) return@serialized WellbeingEntryWriteResult.StaleCommand
            api.sendWellbeingEntry(session, command)
        }

    /** Reads one page of the active account's habits. Pass the returned cursor to continue. */
    suspend fun habitList(after: String? = null, limit: Int = 50): HabitListResult =
        serialized(onFailure = { HabitListResult.Error }) {
            val session = readSession() ?: return@serialized HabitListResult.AuthRequired
            if (limit !in 1..100) return@serialized HabitListResult.InvalidRequest
            val cursor = after?.let { canonicalUuid(it) ?: return@serialized HabitListResult.InvalidRequest }
            try {
                api.habitList(session, cursor, limit)
            } catch (_: AuthenticationRequired) {
                HabitListResult.AuthRequired
            } catch (_: IOException) {
                HabitListResult.Offline
            }
        }

    /** Reads the active account's habit history from the server. */
    suspend fun habitHistory(
        habitId: String,
        from: String,
        to: String,
        grouping: HabitHistoryGrouping,
    ): HabitHistoryResult = serialized(onFailure = { HabitHistoryResult.Error }) {
        val session = readSession() ?: return@serialized HabitHistoryResult.AuthRequired
        val id = canonicalUuid(habitId) ?: return@serialized HabitHistoryResult.Unavailable
        try {
            api.habitHistory(session, id, from, to, grouping)
        } catch (_: AuthenticationRequired) {
            HabitHistoryResult.AuthRequired
        } catch (_: IOException) {
            HabitHistoryResult.Offline
        }
    }

    /** Reads the ordered part states for a single date from the server. */
    suspend fun habitDayParts(habitId: String, date: String): HabitDayPartsResult =
        serialized(onFailure = { HabitDayPartsResult.Error }) {
            val session = readSession() ?: return@serialized HabitDayPartsResult.AuthRequired
            val id = canonicalUuid(habitId) ?: return@serialized HabitDayPartsResult.Unavailable
            if (parseCalendarDate(date) == null) return@serialized HabitDayPartsResult.InvalidRequest
            try {
                api.habitDayParts(session, id, date)
            } catch (_: AuthenticationRequired) {
                HabitDayPartsResult.AuthRequired
            } catch (_: IOException) {
                HabitDayPartsResult.Offline
            }
        }

    /** Saves a simple habit's goal from a civil date. A null count removes the goal. */
    suspend fun setHabitGoal(habitId: String, date: String, timesPerDay: Long?): HabitGoalUpdateResult =
        serialized(onFailure = { HabitGoalUpdateResult.Unconfirmed }) {
            val session = readSession() ?: return@serialized HabitGoalUpdateResult.AuthRequired
            val id = canonicalUuid(habitId) ?: return@serialized HabitGoalUpdateResult.Unavailable
            if (parseCalendarDate(date) == null || (timesPerDay != null && timesPerDay !in 1L..maxHabitTimesPerDay)) {
                return@serialized HabitGoalUpdateResult.InvalidRequest
            }
            try {
                api.setHabitGoal(session, id, date, timesPerDay)
            } catch (_: AuthenticationRequired) {
                HabitGoalUpdateResult.AuthRequired
            }
        }

    /**
     * Marks one completion of a simple habit. Retry a [HabitCompletionMarkResult.Unconfirmed]
     * result with the same habit ID, completion ID and date.
     */
    suspend fun markHabitCompletion(habitId: String, completionId: String, date: String): HabitCompletionMarkResult =
        serialized(onFailure = { HabitCompletionMarkResult.Unconfirmed }) {
            val session = readSession() ?: return@serialized HabitCompletionMarkResult.AuthRequired
            val habit = canonicalUuid(habitId) ?: return@serialized HabitCompletionMarkResult.Unavailable
            val completion = canonicalUuid(completionId) ?: return@serialized HabitCompletionMarkResult.InvalidRequest
            if (parseCalendarDate(date) == null) return@serialized HabitCompletionMarkResult.InvalidRequest
            try {
                api.markHabitCompletion(session, habit, completion, date)
            } catch (_: AuthenticationRequired) {
                HabitCompletionMarkResult.AuthRequired
            }
        }

    /**
     * Marks one part for a civil date. Retry an [HabitPartMarkResult.Unconfirmed] result with
     * the same habit, part and date. Call [habitDayParts] to fetch updated progress.
     */
    suspend fun markHabitPart(habitId: String, partId: String, date: String): HabitPartMarkResult =
        serialized(onFailure = { HabitPartMarkResult.Unconfirmed }) {
            val session = readSession() ?: return@serialized HabitPartMarkResult.AuthRequired
            val habit = canonicalUuid(habitId) ?: return@serialized HabitPartMarkResult.Unavailable
            val part = canonicalUuid(partId) ?: return@serialized HabitPartMarkResult.Unavailable
            if (parseCalendarDate(date) == null) return@serialized HabitPartMarkResult.InvalidRequest
            try {
                api.markHabitPart(session, habit, part, date)
            } catch (_: AuthenticationRequired) {
                HabitPartMarkResult.AuthRequired
            }
        }

    /**
     * Creates a simple habit with the caller's UUID. Retry a
     * [SimpleHabitCreationResult.Unconfirmed] result with the same command.
     */
    suspend fun createSimpleHabit(command: SimpleHabitCreationCommand): SimpleHabitCreationResult =
        serialized(onFailure = { SimpleHabitCreationResult.Unconfirmed }) {
            val session = readSession() ?: return@serialized SimpleHabitCreationResult.AuthRequired
            val id = canonicalUuid(command.habitId) ?: return@serialized SimpleHabitCreationResult.InvalidRequest
            try {
                api.createSimpleHabit(session, id, command.name)
            } catch (_: AuthenticationRequired) {
                SimpleHabitCreationResult.AuthRequired
            }
        }

    /**
     * Creates a compound habit with the caller's UUID. Retry an
     * [CompoundHabitCreationResult.Unconfirmed] result with the same command.
     */
    suspend fun createCompoundHabit(command: CompoundHabitCreationCommand): CompoundHabitCreationResult =
        serialized(onFailure = { CompoundHabitCreationResult.Unconfirmed }) {
            val session = readSession() ?: return@serialized CompoundHabitCreationResult.AuthRequired
            val id = canonicalUuid(command.habitId) ?: return@serialized CompoundHabitCreationResult.InvalidRequest
            if (parseCalendarDate(command.startDate) == null) {
                return@serialized CompoundHabitCreationResult.InvalidRequest
            }
            try {
                api.createCompoundHabit(session, id, command)
            } catch (_: AuthenticationRequired) {
                CompoundHabitCreationResult.AuthRequired
            }
        }

    /**
     * Saves confirmed fields and the original transcript. A caller receiving
     * [MealCreationResult.Unconfirmed] can submit the same command again.
     */
    suspend fun createMealFromVoice(command: VoiceMealCommand): MealCreationResult =
        serialized(onFailure = { MealCreationResult.Unconfirmed }) {
            val session = readSession()
                ?: return@serialized MealCreationResult.Rejected(MealCreationRejection.AUTH_REQUIRED)
            submitVoiceMeal(session, command)
        }

    suspend fun saveVoiceMealDraft(command: VoiceMealCommand): VoiceMealDraftSaveResult =
        serialized(onFailure = { VoiceMealDraftSaveResult.STORAGE_ERROR }) {
            val session = readSession() ?: return@serialized VoiceMealDraftSaveResult.AUTH_REQUIRED
            if (!command.isValidVoiceMealDraft()) {
                return@serialized VoiceMealDraftSaveResult.INVALID_REQUEST
            }
            if (cache.saveVoiceMealDraft(session.scope(), command)) {
                VoiceMealDraftSaveResult.SAVED
            } else {
                VoiceMealDraftSaveResult.OPERATION_KEY_REUSED
            }
        }

    /** Returns the active account's local drafts in insertion order. */
    suspend fun voiceMealDrafts(): VoiceMealDraftsResult =
        serialized(onFailure = { VoiceMealDraftsResult.StorageError }) {
            val session = readSession() ?: return@serialized VoiceMealDraftsResult.AuthRequired
            VoiceMealDraftsResult.Loaded(cache.voiceMealDrafts(session.scope()))
        }

    /** Discards only the draft that still matches the supplied command. */
    suspend fun discardVoiceMealDraft(command: VoiceMealCommand): VoiceMealDraftDiscardResult =
        serialized(onFailure = { VoiceMealDraftDiscardResult.STORAGE_ERROR }) {
            val session = readSession() ?: return@serialized VoiceMealDraftDiscardResult.AUTH_REQUIRED
            if (cache.discardVoiceMealDraft(session.scope(), command)) {
                VoiceMealDraftDiscardResult.DISCARDED
            } else {
                VoiceMealDraftDiscardResult.NOT_FOUND
            }
        }

    /** Sends only the oldest draft for the active account and server. */
    suspend fun sendNextPendingVoiceMeal(): PendingVoiceMealResult =
        serialized(onFailure = { PendingVoiceMealResult.StorageError }) {
            val session = readSession() ?: return@serialized PendingVoiceMealResult.AuthRequired
            val scope = session.scope()
            val command = cache.nextVoiceMealDraft(scope) ?: return@serialized PendingVoiceMealResult.NoPending
            var removed = false
            val result = submitVoiceMeal(session, command) {
                try {
                    cache.discardVoiceMealDraft(scope, command)
                    removed = true
                } catch (cancelled: CancellationException) {
                    throw cancelled
                } catch (_: Exception) {
                    // The accepted receipt is usable even if the draft cannot be removed.
                }
            }
            PendingVoiceMealResult.Attempted(command, result, removed)
        }

    suspend fun enqueuePortionCorrection(command: PortionCorrectionCommand): PortionCorrectionEnqueueResult =
        enqueuePortionCorrection(command, transcript = null)

    suspend fun enqueueVoicePortionCorrection(
        command: PortionCorrectionCommand,
        transcript: String,
    ): PortionCorrectionEnqueueResult = enqueuePortionCorrection(command, transcript)

    private suspend fun enqueuePortionCorrection(
        command: PortionCorrectionCommand,
        transcript: String?,
    ): PortionCorrectionEnqueueResult =
        serialized(onFailure = { PortionCorrectionEnqueueResult.STORAGE_ERROR }) {
            val session = readSession() ?: return@serialized PortionCorrectionEnqueueResult.AUTH_REQUIRED
            val id = canonicalUuid(command.mealId)
            if (id == null || !isValidOperationKey(command.idempotencyKey) ||
                command.grams !in 1..MAX_PORTION_GRAMS || command.expectedRevision < 1 ||
                (transcript != null && !transcript.isValidVoiceTranscript())
            ) {
                return@serialized PortionCorrectionEnqueueResult.INVALID_REQUEST
            }
            if (cache.enqueuePortionCorrection(session.scope(), command.copy(mealId = id), transcript)) {
                PortionCorrectionEnqueueResult.SAVED
            } else {
                PortionCorrectionEnqueueResult.OPERATION_KEY_REUSED
            }
        }

    suspend fun correctPortion(command: PortionCorrectionCommand): PortionCorrectionResult =
        correctPortionOnline(command, transcript = null)

    /**
     * Submits an already confirmed correction with its original transcript. On an
     * [PortionCorrectionResult.Unconfirmed] result, retry with the same command and transcript.
     * Use [enqueueVoicePortionCorrection] to save a correction for offline delivery.
     */
    suspend fun correctPortionFromVoice(
        command: PortionCorrectionCommand,
        transcript: String,
    ): PortionCorrectionResult = correctPortionOnline(command, transcript)

    private suspend fun correctPortionOnline(
        command: PortionCorrectionCommand,
        transcript: String?,
    ): PortionCorrectionResult =
        serialized(onFailure = { PortionCorrectionResult.Unconfirmed }) {
            val session = readSession() ?: return@serialized PortionCorrectionResult.Rejected(
                PortionCorrectionRejection.AUTH_REQUIRED,
            )
            submitPortionCorrection(session, command, transcript)
        }

    /**
     * Attempts the oldest draft for the active account and server. Cancellation before a validated
     * receipt keeps the draft queued. Once received, the draft can be removed even if the subsequent
     * history refresh is interrupted.
     */
    suspend fun sendNextPendingPortionCorrection(): PendingPortionCorrectionResult =
        serialized(onFailure = { PendingPortionCorrectionResult.StorageError }) {
            val session = readSession() ?: return@serialized PendingPortionCorrectionResult.AuthRequired
            val queued = cache.nextPortionCorrection(session.scope())
                ?: return@serialized PendingPortionCorrectionResult.NoPending
            sendPendingPortionCorrection(session, queued)
        }

    /**
     * Resolves the draft from an earlier send attempt. A retry is persisted before sending so a
     * lost response or cancellation can be retried with the same new operation key.
     */
    suspend fun resolvePendingPortionConflict(
        conflict: PendingPortionConflict,
        choice: PendingPortionConflictChoice,
    ): PendingPortionConflictResolution =
        serialized(onFailure = { PendingPortionConflictResolution.StorageError }) {
            val session = readSession() ?: return@serialized PendingPortionConflictResolution.AuthRequired
            val scope = session.scope()
            if (scope != conflict.scope) return@serialized PendingPortionConflictResolution.StaleConflict
            val queued = conflict.queued
            currentCoroutineContext().ensureActive()
            when (choice) {
                PendingPortionConflictChoice.KEEP_SERVER -> {
                    if (!cache.removePortionCorrection(scope, queued)) {
                        return@serialized PendingPortionConflictResolution.StaleConflict
                    }
                    PendingPortionConflictResolution.KeptServer(synchronize(session))
                }
                PendingPortionConflictChoice.KEEP_DRAFT -> {
                    val replacement = queued.command.copy(
                        expectedRevision = conflict.current.revision,
                        idempotencyKey = Uuid.random().toString(),
                    )
                    if (!cache.replacePortionCorrection(scope, queued, replacement)) {
                        return@serialized PendingPortionConflictResolution.StaleConflict
                    }
                    PendingPortionConflictResolution.Retried(
                        sendPendingPortionCorrection(session, queued.copy(command = replacement)),
                    )
                }
            }
        }

    suspend fun signIn(baseUrl: String, credential: String): HistoryState = serialized {
        val oldSession = recoverableSession()
        val newSession = try {
            val origin = originFor(baseUrl, allowLocalHttp)
            require(credential.isNotBlank())
            val issued = api.signIn(origin, credential)
            check(issued.accountID.isNotBlank() && bearerToken.matches(issued.token))
            StoredSession(origin, issued.accountID, issued.token)
        } catch (cancelled: CancellationException) {
            throw cancelled
        } catch (failure: Exception) {
            return@serialized state(oldSession, failure.status())
        }
        val stored = try {
            vault.write(historyJson.encodeToString(newSession))
        } catch (cancelled: CancellationException) {
            throw cancelled
        } catch (_: Exception) {
            false
        }
        if (!stored) {
            revokeIfReachable(newSession)
            return@serialized state(oldSession, HistoryStatus.ERROR)
        }
        synchronize(newSession)
    }

    suspend fun signOut(): HistoryState = serialized {
        val session = recoverableSession()
        val removed = try {
            vault.remove()
        } catch (cancelled: CancellationException) {
            throw cancelled
        } catch (_: Exception) {
            false
        }
        if (!removed) return@serialized state(session, HistoryStatus.ERROR)
        if (session != null) {
            try {
                cache.clearSyncedHistory(session.scope())
            } finally {
                revokeIfReachable(session)
            }
        }
        signedOut()
    }

    private suspend fun submitVoiceMeal(
        session: StoredSession,
        command: VoiceMealCommand,
        onReceipt: () -> Unit = {},
    ): MealCreationResult {
        val receipt = try {
            api.createMealFromVoice(session, command)
        } catch (cancelled: CancellationException) {
            throw cancelled
        } catch (_: AuthenticationRequired) {
            return MealCreationResult.Rejected(MealCreationRejection.AUTH_REQUIRED)
        } catch (failure: MealCreationRejected) {
            return MealCreationResult.Rejected(failure.reason)
        } catch (_: Exception) {
            return MealCreationResult.Unconfirmed
        }
        currentCoroutineContext().ensureActive()
        onReceipt()
        return MealCreationResult.Accepted(receipt, synchronize(session))
    }

    private suspend fun sendPendingPortionCorrection(
        session: StoredSession,
        queued: QueuedPortionCorrection,
    ): PendingPortionCorrectionResult.Attempted {
        val scope = session.scope()
        val command = queued.command
        var removed = false
        val result = submitPortionCorrection(session, command, queued.transcript) { receipt ->
            check(
                receipt.grams == command.grams && receipt.revision > 0 &&
                    receipt.revision - 1 == command.expectedRevision,
            )
            try {
                cache.removePortionCorrection(scope, queued)
                removed = true
            } catch (cancelled: CancellationException) {
                throw cancelled
            } catch (_: Exception) {
                // Retry with the same operation key if the acknowledged command is still queued.
            }
        }
        // The old command must no longer be able to apply before replacing it with a new key.
        val conflict = if (result is PortionCorrectionResult.RevisionConflict &&
            result.current.revision > command.expectedRevision
        ) {
            PendingPortionConflict(scope, queued, result.current)
        } else {
            null
        }
        return PendingPortionCorrectionResult.Attempted(command, result, removed, conflict)
    }

    private suspend fun submitPortionCorrection(
        session: StoredSession,
        command: PortionCorrectionCommand,
        transcript: String? = null,
        onReceipt: (MealEntry) -> Unit = {},
    ): PortionCorrectionResult {
        val receipt = try {
            val acknowledged = api.correctPortion(session, command, transcript)
            currentCoroutineContext().ensureActive()
            onReceipt(acknowledged)
            acknowledged
        } catch (cancelled: CancellationException) {
            throw cancelled
        } catch (_: AuthenticationRequired) {
            return PortionCorrectionResult.Rejected(PortionCorrectionRejection.AUTH_REQUIRED)
        } catch (failure: CorrectionRejected) {
            return PortionCorrectionResult.Rejected(failure.reason)
        } catch (failure: CorrectionRevisionConflict) {
            return PortionCorrectionResult.RevisionConflict(failure.current)
        } catch (_: Exception) {
            return PortionCorrectionResult.Unconfirmed
        }
        return PortionCorrectionResult.Accepted(receipt, synchronize(session))
    }

    private suspend fun synchronize(session: StoredSession): HistoryState {
        try {
            val scope = session.scope()
            val initialCursor = cache.cursor(scope)
            if (initialCursor == null) {
                readSnapshot(session, scope, null)
            } else {
                var cursor: String = initialCursor
                while (true) {
                    val page = try {
                        api.changes(session, cursor)
                    } catch (_: SnapshotRequired) {
                        readSnapshot(session, scope, cursor)
                        break
                    }
                    page.validateAfter(cursor)
                    if (page.changes.isNotEmpty()) cache.apply(scope, cursor, page)
                    if (!page.hasMore) break
                    cursor = page.cursor
                }
            }
            return state(session, HistoryStatus.READY)
        } catch (cancelled: CancellationException) {
            throw cancelled
        } catch (failure: Exception) {
            return state(session, failure.status())
        }
    }

    private suspend fun readSnapshot(session: StoredSession, scope: CacheScope, expectedCursor: String?) {
        val snapshot = api.snapshot(session)
        snapshot.cursor.number()
        cache.replace(scope, expectedCursor, snapshot)
    }

    private fun state(session: StoredSession?, status: HistoryStatus): HistoryState = try {
        val history = session?.let { cache.history(it.scope()) }
        HistoryState(
            signedIn = session != null,
            meals = history?.meals.orEmpty(),
            status = status,
            pendingPortionCorrections = history?.pendingPortionCorrections.orEmpty(),
        )
    } catch (cancelled: CancellationException) {
        throw cancelled
    } catch (_: Exception) {
        HistoryState(signedIn = session != null, meals = emptyList(), status = HistoryStatus.ERROR)
    }

    private fun readSession(): StoredSession? = vault.read()?.let {
        historyJson.decodeFromString<StoredSession>(it).also { session ->
            check(originFor(session.origin, allowLocalHttp) == session.origin)
            check(session.accountID.isNotBlank() && bearerToken.matches(session.token))
        }
    }

    private fun recoverableSession(): StoredSession? = try {
        readSession()
    } catch (cancelled: CancellationException) {
        throw cancelled
    } catch (_: Exception) {
        // A malformed stored session must not prevent sign-in or sign-out.
        null
    }

    private suspend fun revokeIfReachable(session: StoredSession) {
        try {
            api.revoke(session)
        } catch (cancelled: CancellationException) {
            throw cancelled
        } catch (_: Exception) {
            // The local session is already gone. An unreachable server session expires normally.
        }
    }

    private suspend fun serialized(block: suspend () -> HistoryState): HistoryState =
        serialized(onFailure = { HistoryState(signedIn = false, meals = emptyList(), status = HistoryStatus.ERROR) }, block)

    private suspend fun <T> serialized(onFailure: () -> T, block: suspend () -> T): T =
        lock.withLock {
            withContext(Dispatchers.Default) {
                try {
                    block()
                } catch (cancelled: CancellationException) {
                    throw cancelled
                } catch (_: Exception) {
                    onFailure()
                }
            }
        }
}

internal fun historyClient(
    http: HttpClient,
    databasePath: String,
    vault: SessionVault,
    allowLocalHttp: Boolean,
    streamHabitGoalBody: Boolean = true,
): HistoryClient = HistoryClient(HistoryApi(http, streamHabitGoalBody), HistoryCache(databasePath), vault, allowLocalHttp)

private val bearerToken = Regex("[A-Za-z0-9_-]{43}")
private const val MAX_PORTION_GRAMS = 100_000
private const val MAX_VOICE_TRANSCRIPT_CODE_POINTS = 2_000
private const val MAX_MEAL_NAME_CODE_POINTS = 160
private const val MEAL_BODY_LIMIT_BYTES = 32 * 1024
private const val DIARY_DAY_TITLE_BODY_LIMIT_BYTES = 4096
private const val DIARY_ENTRY_BODY_LIMIT_BYTES = 32 * 1024
private const val DIARY_CLARIFICATION_BODY_LIMIT_BYTES = 4096
private const val MAX_WELLBEING_DAY_LIMIT = 100

private val mealDateFormat = Regex("[0-9]{4}-[0-9]{2}-[0-9]{2}")

private fun VoiceMealCommand.isValidVoiceMealDraft(): Boolean {
    if (!isValidOperationKey(idempotencyKey) || grams !in 1..MAX_PORTION_GRAMS || !date.isValidMealDate()) {
        return false
    }
    // Each UTF-16 code unit occupies at least one byte in the JSON representation.
    if (name.length > MEAL_BODY_LIMIT_BYTES ||
        !name.trim { it.isGoWhitespace() }.isValidConfirmedText(MAX_MEAL_NAME_CODE_POINTS) ||
        !transcript.isValidVoiceTranscript()
    ) {
        return false
    }
    return encodeVoiceMealRequest(this).encodeToByteArray().size <= MEAL_BODY_LIMIT_BYTES
}

private fun String.isValidMealDate(): Boolean {
    if (!mealDateFormat.matches(this)) return false
    val year = substring(0, 4).toInt()
    val month = substring(5, 7).toInt()
    val day = substring(8, 10).toInt()
    if (year == 0) return false
    val daysInMonth = when (month) {
        2 -> if (year % 4 == 0 && (year % 100 != 0 || year % 400 == 0)) 29 else 28
        4, 6, 9, 11 -> 30
        1, 3, 5, 7, 8, 10, 12 -> 31
        else -> return false
    }
    return day in 1..daysInMonth
}

private fun String.isValidVoiceTranscript(): Boolean = isValidConfirmedText(MAX_VOICE_TRANSCRIPT_CODE_POINTS)

private fun String.isValidConfirmedText(maxCodePoints: Int = Int.MAX_VALUE, allowBlank: Boolean = false): Boolean {
    var index = 0
    var codePoints = 0
    var hasText = allowBlank
    while (index < length) {
        if (++codePoints > maxCodePoints) return false
        when (val unit = this[index++]) {
            '\u0000', in '\uDC00'..'\uDFFF' -> return false
            in '\uD800'..'\uDBFF' -> {
                if (index == length || this[index] !in '\uDC00'..'\uDFFF') return false
                index++
                hasText = true
            }
            else -> hasText = hasText || !unit.isGoWhitespace()
        }
    }
    return hasText
}

// Go's strings.TrimSpace follows Unicode White_Space, which differs from Char.isWhitespace.
internal fun Char.isGoWhitespace(): Boolean = when (this) {
    in '\t'..'\r', ' ', '\u0085', '\u00A0', '\u1680', in '\u2000'..'\u200A',
    '\u2028', '\u2029', '\u202F', '\u205F', '\u3000' -> true
    else -> false
}

private fun signedOut(): HistoryState =
    HistoryState(signedIn = false, meals = emptyList(), status = HistoryStatus.SIGNED_OUT)

private fun Exception.status(): HistoryStatus = when (this) {
    is AuthenticationRequired -> HistoryStatus.AUTH_REQUIRED
    is IOException -> HistoryStatus.OFFLINE
    else -> HistoryStatus.ERROR
}

private fun String.number(): Long {
    val value = toLongOrNull()
    check(value != null && value >= 0 && value.toString() == this) { "Invalid synchronization cursor" }
    return value
}

private fun ChangePage.validateAfter(previous: String) {
    var last = previous.number()
    for (change in changes) {
        check(last < Long.MAX_VALUE && change.cursor == (last + 1).toString())
        check(change.mealID.isNotBlank())
        when (change.kind) {
            "upsert" -> check(change.meal?.id == change.mealID)
            "delete" -> check(change.meal == null)
            else -> error("Unexpected history change kind")
        }
        last++
    }
    check(cursor == last.toString() && (!hasMore || changes.isNotEmpty()))
}
