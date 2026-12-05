package app.history.android

import android.icu.lang.UCharacter
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import app.history.core.AccountWeightMeasurement
import app.history.core.AccountWeightResult
import app.history.core.CompoundHabitCreationCommand
import app.history.core.CompoundHabitCreationResult
import app.history.core.DiaryClarificationCommand
import app.history.core.DiaryClarificationPreparationResult
import app.history.core.DiaryClarificationResult
import app.history.core.DiaryDayEntry
import app.history.core.DiaryDayListItem
import app.history.core.DiaryDayResult
import app.history.core.DiaryDaysResult
import app.history.core.DiaryDayTitlePreparationResult
import app.history.core.DiaryDayTitleWriteResult
import app.history.core.DiaryEntryCommand
import app.history.core.DiaryEntryPreparationResult
import app.history.core.DiaryEntryWriteResult
import app.history.core.HabitCalendar
import app.history.core.HabitCalendarScale
import app.history.core.HabitCalendarWindow
import app.history.core.HabitCompletionMarkResult
import app.history.core.HabitDayParts
import app.history.core.HabitDayPartsResult
import app.history.core.HabitGoalUpdateResult
import app.history.core.HabitHistoryPeriod
import app.history.core.HabitHistoryResult
import app.history.core.HabitKind
import app.history.core.HabitListEntry
import app.history.core.HabitListResult
import app.history.core.HabitPartMarkResult
import app.history.core.HistoryClient
import app.history.core.HistoryState
import app.history.core.HistoryStatus
import app.history.core.SimpleHabitCreationCommand
import app.history.core.SimpleHabitCreationResult
import app.history.core.WellbeingDayResult
import app.history.core.WellbeingEntryCommand
import app.history.core.WellbeingEntryPreparationResult
import app.history.core.WellbeingEntryWriteResult
import java.time.LocalDate
import java.util.UUID
import kotlinx.coroutines.Job
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch

internal data class HistoryScreenState(
    val history: HistoryState? = null,
    val busy: Boolean = true,
    val diary: DiaryState? = null,
    val habits: HabitDemoState? = null,
    val wellbeing: WellbeingDemoState? = null,
    val weightOpen: Boolean = false,
    val accountWeight: AccountWeightState? = null,
    val mainSleepOpen: Boolean = false,
)

internal sealed interface AccountWeightState {
    data object Loading : AccountWeightState
    data class Loaded(val latest: AccountWeightMeasurement?) : AccountWeightState
    data object Offline : AccountWeightState
    data object Failed : AccountWeightState
}

internal data class HabitDemoState(
    val items: List<HabitListEntry> = emptyList(),
    val nextAfter: String? = null,
    val loading: Boolean = false,
    val loaded: Boolean = false,
    val error: Int? = null,
    val week: HabitWeekState? = null,
    val summaries: List<HabitSummaryState> = emptyList(),
    val creation: HabitCreationDraft? = null,
) {
    val summary: HabitSummaryState? get() = summaries.lastOrNull()
    val detailHabit: HabitListEntry? get() = week?.habit ?: summary?.habit
    val canLoad: Boolean get() = detailHabit == null && creation == null && !loading && (!loaded || nextAfter != null)
    val canStartCreation: Boolean get() = detailHabit == null && creation == null && loaded && !loading
}

internal data class HabitCreationDraft(
    val kind: HabitKind,
    val name: String = "",
    val parts: List<HabitCreationPart> = if (kind == HabitKind.COMPOUND) List(2) { HabitCreationPart() } else emptyList(),
    val pending: PendingHabitCreation? = null,
    val saving: Boolean = false,
    val error: Int? = null,
) {
    val canEdit: Boolean get() = pending == null
    val canSave: Boolean
        get() = canEdit && name.hasText() &&
            (kind != HabitKind.COMPOUND || (parts.size >= 2 && parts.all { it.name.hasText() }))

    private fun String.hasText(): Boolean = any { !UCharacter.isUWhiteSpace(it.code) }
}

internal data class HabitCreationPart(val id: String = UUID.randomUUID().toString(), val name: String = "")

internal sealed interface HabitCreationCommand {
    data class Simple(val request: SimpleHabitCreationCommand) : HabitCreationCommand
    data class Compound(val request: CompoundHabitCreationCommand) : HabitCreationCommand
}

internal data class PendingHabitCreation(val command: HabitCreationCommand, val generation: Long)

private sealed interface HabitCreationOutcome {
    data class Accepted(val item: HabitListEntry) : HabitCreationOutcome
    data object AuthRequired : HabitCreationOutcome
    data object Invalid : HabitCreationOutcome
    data object IdReused : HabitCreationOutcome
    data object Unconfirmed : HabitCreationOutcome
}

internal data class HabitWeekState(
    val habit: HabitListEntry,
    val window: HabitCalendarWindow?,
    val isCurrent: Boolean = true,
    val days: List<HabitHistoryPeriod> = emptyList(),
    val loading: Boolean = false,
    val error: Int? = null,
    val mark: HabitMarkState? = null,
    val parts: HabitPartsState? = null,
    val goalEditor: HabitGoalEditor? = null,
) {
    val canMark: Boolean get() = canChangeSimpleHabit && goalEditor == null

    val canOpenGoal: Boolean get() = canMark

    val canUseGoalEditor: Boolean get() = canChangeSimpleHabit && goalEditor?.requestRunning == false

    private val canChangeSimpleHabit: Boolean
        get() = isCurrent && habit.kind == HabitKind.SIMPLE && !loading && error == null && days.isNotEmpty() &&
            mark?.isPending != true

    val canOpenParts: Boolean
        get() = isCurrent && habit.kind == HabitKind.COMPOUND && parts == null &&
            !loading && error == null && days.isNotEmpty()

    val canOpenMonth: Boolean
        get() = isCurrent && mark?.isPending != true && parts?.mark?.pendingCommand == null
}

internal data class HabitGoalEditor(
    val date: LocalDate,
    val count: String,
    val phase: HabitGoalPhase = HabitGoalPhase.Editing,
) {
    val timesPerDay: Long?
        get() = count.takeIf { it.isNotEmpty() && it.all { digit -> digit in '0'..'9' } }
            ?.toLongOrNull()?.takeIf { it in 1..maxHabitGoal }

    val requestRunning: Boolean get() = phase == HabitGoalPhase.Saving || phase == HabitGoalPhase.Reading

    val canEdit: Boolean
        get() = phase == HabitGoalPhase.Editing || phase == HabitGoalPhase.Saved ||
            phase is HabitGoalPhase.Observed || phase is HabitGoalPhase.Rejected

    private companion object {
        const val maxHabitGoal = 9_007_199_254_740_991L
    }
}

internal sealed interface HabitGoalPhase {
    data object Editing : HabitGoalPhase
    data object Saving : HabitGoalPhase
    data object Reading : HabitGoalPhase
    data object Saved : HabitGoalPhase
    data object Unconfirmed : HabitGoalPhase
    data class ReadFailed(val writeConfirmed: Boolean) : HabitGoalPhase
    data class Observed(val count: String?) : HabitGoalPhase
    data class Rejected(val message: Int) : HabitGoalPhase
}

internal data class HabitSummaryState(
    val habit: HabitListEntry,
    val window: HabitCalendarWindow,
    val periods: List<HabitHistoryPeriod> = emptyList(),
    val loading: Boolean = false,
    val error: Int? = null,
)

internal data class HabitMarkCommand(
    val habitId: String,
    val completionId: String,
    val date: String,
    val window: HabitCalendarWindow,
    val generation: Long,
)

internal sealed interface HabitMarkState {
    data class Saving(val command: HabitMarkCommand) : HabitMarkState
    data class Unconfirmed(val command: HabitMarkCommand) : HabitMarkState
    data object Refreshing : HabitMarkState
    data object RefreshFailed : HabitMarkState
    data object Saved : HabitMarkState
    data class Rejected(val message: Int) : HabitMarkState

    val isPending: Boolean
        get() = when (this) {
            is Saving, is Unconfirmed, Refreshing, RefreshFailed -> true
            Saved, is Rejected -> false
        }
}

internal data class HabitPartsState(
    val date: String,
    val day: HabitDayParts? = null,
    val loading: Boolean = false,
    val error: Int? = null,
    val mark: HabitPartMarkState? = null,
) {
    val canMark: Boolean
        get() = !loading && error == null && day?.goal != null &&
            (mark == null || mark == HabitPartMarkState.Saved || mark is HabitPartMarkState.Rejected)
}

internal data class HabitPartMarkCommand(
    val habitId: String,
    val partId: String,
    val date: String,
    val window: HabitCalendarWindow,
    val generation: Long,
)

internal sealed interface HabitPartMarkState {
    data class Saving(val command: HabitPartMarkCommand) : HabitPartMarkState
    data class Unconfirmed(val command: HabitPartMarkCommand) : HabitPartMarkState
    data class Refreshing(val command: HabitPartMarkCommand) : HabitPartMarkState
    data class RefreshFailed(val command: HabitPartMarkCommand) : HabitPartMarkState
    data object Saved : HabitPartMarkState
    data class Rejected(val message: Int) : HabitPartMarkState

    val pendingCommand: HabitPartMarkCommand?
        get() = when (this) {
            is Saving -> command
            is Unconfirmed -> command
            is Refreshing -> command
            is RefreshFailed -> command
            Saved, is Rejected -> null
        }
}

internal data class DiaryState(
    val days: DiaryPage<DiaryDayListItem> = DiaryPage(),
    val detail: DiaryDetailState? = null,
)

internal data class DiaryDetailState(
    val date: String,
    val title: String?,
    val entries: DiaryPage<DiaryDayEntry> = DiaryPage(),
    val titleEditor: DiaryTitleEditor = DiaryTitleEditor(),
    val entryEditor: DiaryEntryEditor = DiaryEntryEditor(),
    val acceptedEntries: List<DiaryDayEntry> = emptyList(),
    val clarificationEditor: DiaryClarificationEditor? = null,
    val clarificationReadback: DiaryClarificationReadback? = null,
) {
    val operationInProgress: Boolean
        get() = entries.loading || titleEditor.operation != null || entryEditor.saving ||
            clarificationEditor?.saving == true || clarificationReadback?.phase == DiaryClarificationReadPhase.READING

    private val clarificationPending: Boolean
        get() = clarificationEditor != null || clarificationReadback?.phase == DiaryClarificationReadPhase.FAILED

    val canPageEntries: Boolean get() = entries.canLoad && !operationInProgress && !clarificationPending

    val canStartEditor: Boolean
        get() = entries.loaded && !operationInProgress && !clarificationPending &&
            titleEditor.draft == null && entryEditor.draft == null

    val visibleEntries: List<DiaryDayEntry>
        get() {
            if (acceptedEntries.isEmpty()) return entries.items
            // A confirmed UUID may sort beyond the pages loaded so far.
            val loadedIds = entries.items.mapTo(mutableSetOf()) { it.id }
            return acceptedEntries.filterNot { it.id in loadedIds } + entries.items
        }
}

internal data class DiaryTitleEditor(
    val draft: String? = null,
    val operation: DiaryTitleOperation? = null,
    val feedback: DiaryTitleFeedback? = null,
    val readback: Boolean? = null,
) {
    val canSave: Boolean get() = operation == null && draft?.any { !UCharacter.isUWhiteSpace(it.code) } == true
}

internal enum class DiaryTitleOperation { SAVE, REREAD }

internal enum class DiaryTitleFeedback(val label: Int) {
    SAVED(R.string.diary_title_saved),
    UNCONFIRMED(R.string.diary_title_unconfirmed),
    INVALID(R.string.diary_title_invalid),
    UNAVAILABLE(R.string.diary_title_unavailable),
    PREPARATION_FAILED(R.string.diary_title_preparation_failed),
}

internal data class DiaryEntryEditor(
    val draft: String? = null,
    val command: DiaryEntryCommand? = null,
    val saving: Boolean = false,
    val feedback: DiaryEntryFeedback? = null,
) {
    val canSubmit: Boolean get() = !saving && draft?.any { !UCharacter.isUWhiteSpace(it.code) } == true
}

internal enum class DiaryEntryFeedback(val label: Int) {
    SAVED(R.string.diary_entry_saved),
    INVALID(R.string.diary_entry_invalid),
    REJECTED(R.string.diary_entry_rejected),
    PREPARATION_FAILED(R.string.diary_entry_preparation_failed),
}

internal data class DiaryClarificationEditor(
    val entryId: String,
    val draft: String = "",
    val command: DiaryClarificationCommand? = null,
    val saving: Boolean = false,
    val error: Int? = null,
) {
    val canSubmit: Boolean get() = !saving && draft.any { !UCharacter.isUWhiteSpace(it.code) }
}

internal data class DiaryClarificationReadback(
    val entryId: String,
    val phase: DiaryClarificationReadPhase = DiaryClarificationReadPhase.READING,
)

internal enum class DiaryClarificationReadPhase { READING, LOADED, FAILED }

internal data class DiaryPage<T>(
    val items: List<T> = emptyList(),
    val next: String? = null,
    val loaded: Boolean = false,
    val loading: Boolean = false,
    val error: Int? = null,
) {
    val canLoad: Boolean get() = !loading && (!loaded || next != null)
}

internal class HistoryViewModel(
    private val client: HistoryClient,
    private val habitToday: () -> LocalDate = { LocalDate.now() },
    private val wellbeingInitialDate: LocalDate? = null,
) : ViewModel() {
    private val mutableState = MutableStateFlow(HistoryScreenState())
    private var demoGeneration = 0L
    private var habitDetailJob: Job? = null
    private var wellbeingJob: Job? = null
    private var accountWeightJob: Job? = null
    private var wellbeingOnReopen: WellbeingDemoState? = null
    val state = mutableState.asStateFlow()

    init {
        viewModelScope.launch {
            val cached = client.cached()
            mutableState.value = HistoryScreenState(cached, busy = cached.signedIn)
            if (cached.signedIn) {
                mutableState.value = HistoryScreenState(client.refresh(), busy = false)
            }
        }
    }

    fun refresh() = perform { client.refresh() }

    fun signIn(server: String, credential: String) = perform(resetWellbeing = true) {
        client.signIn(baseUrl = server, credential = credential)
    }

    fun signOut() = perform(resetWellbeing = true) { client.signOut() }

    fun showCached() = perform { client.cached() }

    fun openDiary() {
        if (!canOpenDemo()) return
        setDiary(DiaryState())
        loadDiaryDays()
    }

    fun openHabits() {
        if (!canOpenDemo()) return
        setHabits(HabitDemoState())
        loadHabitList()
    }

    fun openWellbeing() {
        if (!canOpenDemo()) return
        val today = LocalDate.now()
        val initialDate = wellbeingInitialDate?.takeUnless { it.isAfter(today) } ?: today
        setWellbeing(wellbeingOnReopen ?: WellbeingDemoState(initialDate))
        wellbeingOnReopen = null
        loadWellbeing()
    }

    fun openWeight() {
        if (!canOpenDemo()) return
        mutableState.value = mutableState.value.copy(weightOpen = true)
    }

    fun backFromWeight() {
        mutableState.value = mutableState.value.copy(weightOpen = false)
    }

    fun openAccountWeight() {
        if (canOpenDemo()) loadAccountWeight()
    }

    val mainSleepClient: HistoryClient get() = client

    fun openMainSleep() {
        if (canOpenDemo()) mutableState.value = mutableState.value.copy(mainSleepOpen = true)
    }

    fun backFromMainSleep() {
        mutableState.value = mutableState.value.copy(mainSleepOpen = false)
    }

    fun mainSleepAuthRequired() {
        if (mutableState.value.mainSleepOpen) demoAuthRequired()
    }

    fun retryAccountWeight() {
        val weight = mutableState.value.accountWeight
        if (weight == AccountWeightState.Offline || weight == AccountWeightState.Failed) loadAccountWeight()
    }

    fun backFromAccountWeight() {
        ++demoGeneration
        cancelAccountWeightJob()
        setAccountWeight(null)
    }

    private fun loadAccountWeight() {
        val generation = ++demoGeneration
        setAccountWeight(AccountWeightState.Loading)
        accountWeightJob = viewModelScope.launch {
            val result = client.latestAccountWeight()
            ensureActive()
            if (generation != demoGeneration) return@launch
            accountWeightJob = null
            when (result) {
                is AccountWeightResult.Loaded -> setAccountWeight(AccountWeightState.Loaded(result.latest))
                AccountWeightResult.AuthRequired -> demoAuthRequired()
                AccountWeightResult.Offline -> setAccountWeight(AccountWeightState.Offline)
                AccountWeightResult.Error -> setAccountWeight(AccountWeightState.Failed)
            }
        }
    }

    private fun setAccountWeight(weight: AccountWeightState?) {
        mutableState.value = mutableState.value.copy(accountWeight = weight)
    }

    private fun cancelAccountWeightJob() {
        accountWeightJob?.cancel()
        accountWeightJob = null
    }

    private fun canOpenDemo(): Boolean {
        val screen = mutableState.value
        val history = screen.history ?: return false
        return BuildConfig.DEBUG && !screen.busy && screen.diary == null && screen.habits == null &&
            screen.wellbeing == null && !screen.weightOpen && screen.accountWeight == null &&
            !screen.mainSleepOpen && history.signedIn &&
            history.status != HistoryStatus.AUTH_REQUIRED
    }

    fun selectWellbeingDate(date: LocalDate) {
        val current = mutableState.value.wellbeing ?: return
        if (!current.canEdit || current.date == date || date.year < 1 || date.isAfter(LocalDate.now())) return
        closeWellbeingRequest()
        setWellbeing(WellbeingDemoState(date))
        loadWellbeing()
    }

    fun selectWellbeingMood(mood: Int?) {
        val current = mutableState.value.wellbeing ?: return
        if (current.canEdit) {
            setWellbeing(current.copy(mood = mood, feedback = null))
        }
    }

    fun selectWellbeingEnergy(energy: Int?) {
        val current = mutableState.value.wellbeing ?: return
        if (current.canEdit) {
            setWellbeing(current.copy(energy = energy, feedback = null))
        }
    }

    fun loadWellbeing() {
        val current = mutableState.value.wellbeing ?: return
        if (current.loading || current.saving || (current.loaded && current.nextAfter == null)) return

        val generation = ++demoGeneration
        setWellbeing(current.copy(loading = true, readError = null))
        wellbeingJob = viewModelScope.launch {
            val result = client.wellbeingDay(current.date.toString(), current.nextAfter, limit = wellbeingPageSize)
            val day = currentWellbeing(generation)?.copy(loading = false) ?: return@launch
            wellbeingJob = null
            when (result) {
                is WellbeingDayResult.Loaded -> {
                    val loadedIds = day.entries.mapTo(mutableSetOf()) { it.id }
                    val page = result.page
                    if (page.entries.any { it.id in loadedIds }) {
                        setWellbeing(day.copy(readError = R.string.wellbeing_read_error))
                        return@launch
                    }
                    val pageIds = page.entries.mapTo(mutableSetOf()) { it.id }
                    setWellbeing(day.copy(
                        entries = day.entries + page.entries,
                        confirmed = day.confirmed.filterNot { it.id in pageIds },
                        loaded = true,
                        nextAfter = page.nextAfter,
                    ))
                }
                WellbeingDayResult.AuthRequired -> demoAuthRequired()
                WellbeingDayResult.Offline -> setWellbeing(day.copy(readError = R.string.wellbeing_offline))
                else -> setWellbeing(day.copy(readError = R.string.wellbeing_read_error))
            }
        }
    }

    fun saveWellbeing() {
        val current = mutableState.value.wellbeing ?: return
        if (!current.canSave) return

        val generation = ++demoGeneration
        val id = UUID.randomUUID().toString()
        setWellbeing(current.copy(phase = WellbeingSavePhase.Preparing, feedback = null))
        wellbeingJob = viewModelScope.launch {
            val result = client.prepareWellbeingEntry(current.date.toString(), id, current.mood, current.energy)
            val day = currentWellbeing(generation) ?: return@launch
            when (result) {
                is WellbeingEntryPreparationResult.Ready -> {
                    setWellbeing(day.copy(phase = WellbeingSavePhase.Sending(result.command)))
                    sendWellbeing(result.command, generation)
                }
                WellbeingEntryPreparationResult.AuthRequired -> demoAuthRequired()
                WellbeingEntryPreparationResult.InvalidRequest -> finishWellbeing(day, R.string.wellbeing_invalid)
                WellbeingEntryPreparationResult.Error -> finishWellbeing(day, R.string.wellbeing_save_error)
            }
        }
    }

    fun retryWellbeing() {
        val current = mutableState.value.wellbeing ?: return
        val command = (current.phase as? WellbeingSavePhase.Unconfirmed)?.command ?: return
        if (current.loading) return

        val generation = ++demoGeneration
        setWellbeing(current.copy(phase = WellbeingSavePhase.Sending(command)))
        wellbeingJob = viewModelScope.launch {
            sendWellbeing(command, generation)
        }
    }

    private suspend fun sendWellbeing(command: WellbeingEntryCommand, generation: Long) {
        if (currentWellbeing(generation) == null) return
        val result = client.sendWellbeingEntry(command)
        val day = currentWellbeing(generation) ?: return
        wellbeingJob = null
        when (result) {
            is WellbeingEntryWriteResult.Accepted -> {
                val confirmed = if (day.visibleEntries.any { it.id == result.entry.id }) {
                    day.confirmed
                } else {
                    // A later page of existing entries still goes before a newly accepted entry.
                    day.confirmed + result.entry
                }
                setWellbeing(day.copy(
                    confirmed = confirmed,
                    phase = WellbeingSavePhase.Editing,
                    mood = null,
                    energy = null,
                    feedback = R.string.wellbeing_saved,
                ))
            }
            WellbeingEntryWriteResult.AuthRequired, WellbeingEntryWriteResult.StaleCommand -> demoAuthRequired()
            WellbeingEntryWriteResult.InvalidRequest -> finishWellbeing(day, R.string.wellbeing_invalid)
            WellbeingEntryWriteResult.IdReused -> finishWellbeing(day, R.string.wellbeing_id_reused)
            WellbeingEntryWriteResult.Unconfirmed -> setWellbeing(day.copy(phase = WellbeingSavePhase.Unconfirmed(command)))
        }
    }

    fun backFromWellbeing() {
        val current = mutableState.value.wellbeing ?: return
        wellbeingOnReopen = current.afterClosing()
        closeWellbeingRequest()
        setWellbeing(null)
    }

    private fun finishWellbeing(day: WellbeingDemoState, feedback: Int) {
        wellbeingJob = null
        setWellbeing(day.copy(phase = WellbeingSavePhase.Editing, feedback = feedback))
    }

    private fun closeWellbeingRequest() {
        ++demoGeneration
        cancelWellbeingJob()
    }

    private fun cancelWellbeingJob() {
        wellbeingJob?.cancel()
        wellbeingJob = null
    }

    private fun setWellbeing(wellbeing: WellbeingDemoState?) {
        mutableState.value = mutableState.value.copy(wellbeing = wellbeing)
    }

    private fun currentWellbeing(generation: Long): WellbeingDemoState? =
        mutableState.value.wellbeing.takeIf { generation == demoGeneration }

    fun loadHabitList() {
        val habits = mutableState.value.habits ?: return
        if (!habits.canLoad) return
        val generation = ++demoGeneration
        setHabits(habits.copy(loading = true, error = null))
        viewModelScope.launch {
            if (currentHabits(generation) == null) return@launch
            val result = client.habitList(after = habits.nextAfter, limit = habitPageSize)
            val current = currentHabits(generation)?.copy(loading = false) ?: return@launch
            when (result) {
                is HabitListResult.Loaded -> {
                    // A confirmed habit can already be visible when its server page arrives.
                    val knownIds = current.items.mapTo(mutableSetOf()) { it.id }
                    setHabits(current.copy(
                        items = current.items + result.page.habits.filterNot { it.id in knownIds },
                        nextAfter = result.page.nextAfter,
                        loaded = true,
                    ))
                }
                HabitListResult.AuthRequired -> demoAuthRequired()
                HabitListResult.Offline -> setHabits(current.copy(error = R.string.habit_offline))
                else -> setHabits(current.copy(error = R.string.habit_list_error))
            }
        }
    }

    fun openHabitCreation(kind: HabitKind) {
        val habits = mutableState.value.habits ?: return
        if (!habits.canStartCreation) return
        setHabits(habits.copy(creation = HabitCreationDraft(kind)))
    }

    fun changeHabitCreationName(name: String) {
        val habits = mutableState.value.habits ?: return
        val draft = habits.creation ?: return
        if (!draft.canEdit) return
        setHabits(habits.copy(creation = draft.copy(name = name, error = null)))
    }

    fun addHabitCreationPart() {
        val habits = mutableState.value.habits ?: return
        val draft = habits.creation ?: return
        if (!draft.canEdit || draft.kind != HabitKind.COMPOUND) return
        setHabits(habits.copy(creation = draft.copy(parts = draft.parts + HabitCreationPart(), error = null)))
    }

    fun changeHabitCreationPart(partId: String, name: String) {
        val habits = mutableState.value.habits ?: return
        val draft = habits.creation ?: return
        if (!draft.canEdit || draft.parts.none { it.id == partId }) return
        val parts = draft.parts.map { if (it.id == partId) it.copy(name = name) else it }
        setHabits(habits.copy(creation = draft.copy(parts = parts, error = null)))
    }

    fun removeHabitCreationPart(partId: String) {
        val habits = mutableState.value.habits ?: return
        val draft = habits.creation ?: return
        if (!draft.canEdit || draft.parts.size <= 2 || draft.parts.none { it.id == partId }) return
        val parts = draft.parts.filterNot { it.id == partId }
        setHabits(habits.copy(creation = draft.copy(parts = parts, error = null)))
    }

    fun cancelHabitCreation() {
        val habits = mutableState.value.habits ?: return
        if (habits.creation?.canEdit != true) return
        ++demoGeneration
        cancelHabitDetailJob()
        setHabits(habits.copy(creation = null))
    }

    fun saveHabitCreation() {
        val habits = mutableState.value.habits ?: return
        val draft = habits.creation ?: return
        if (!draft.canSave) return
        val habitId = UUID.randomUUID().toString()
        val command = if (draft.kind == HabitKind.COMPOUND) {
            val date = habitToday().toString()
            if (HabitCalendar.currentWeek(date) == null) {
                setHabits(habits.copy(creation = draft.copy(error = R.string.habit_create_compound_invalid)))
                return
            }
            HabitCreationCommand.Compound(CompoundHabitCreationCommand(habitId, draft.name, date, draft.parts.map { it.name }))
        } else {
            HabitCreationCommand.Simple(SimpleHabitCreationCommand(habitId, draft.name))
        }
        submitHabitCreation(habits, draft, PendingHabitCreation(command, ++demoGeneration))
    }

    fun retryHabitCreation() {
        val habits = mutableState.value.habits ?: return
        val draft = habits.creation ?: return
        val pending = draft.pending ?: return
        if (draft.saving || pending.generation != demoGeneration) return
        submitHabitCreation(habits, draft, pending)
    }

    private fun submitHabitCreation(habits: HabitDemoState, draft: HabitCreationDraft, pending: PendingHabitCreation) {
        // Reserve the command before another tap can submit a new UUID.
        setHabits(habits.copy(creation = draft.copy(pending = pending, saving = true, error = null)))
        habitDetailJob = viewModelScope.launch { sendHabitCreation(pending) }
    }

    private suspend fun sendHabitCreation(pending: PendingHabitCreation) {
        if (currentHabits(pending.generation)?.creation?.pending != pending) return
        val result = createHabit(pending.command)
        val current = currentHabits(pending.generation) ?: return
        val draft = current.creation?.takeIf { it.pending == pending } ?: return
        when (result) {
            is HabitCreationOutcome.Accepted -> {
                val item = result.item
                val items = if (current.items.any { it.id == item.id }) {
                    current.items.map { if (it.id == item.id) item else it }
                } else {
                    listOf(item) + current.items
                }
                setHabits(current.copy(items = items, creation = null))
                openHabitWeek(item.id)
            }
            HabitCreationOutcome.AuthRequired -> demoAuthRequired()
            HabitCreationOutcome.Invalid -> {
                val error = if (draft.kind == HabitKind.COMPOUND) R.string.habit_create_compound_invalid
                else R.string.habit_create_invalid
                setHabits(current.copy(creation = draft.copy(pending = null, saving = false, error = error)))
            }
            HabitCreationOutcome.IdReused -> setHabits(current.copy(creation = draft.copy(
                pending = null, saving = false, error = R.string.habit_create_id_reused,
            )))
            HabitCreationOutcome.Unconfirmed -> setHabits(current.copy(creation = draft.copy(saving = false)))
        }
    }

    private suspend fun createHabit(command: HabitCreationCommand): HabitCreationOutcome = when (command) {
        is HabitCreationCommand.Simple -> when (val result = client.createSimpleHabit(command.request)) {
            is SimpleHabitCreationResult.Accepted ->
                HabitCreationOutcome.Accepted(HabitListEntry(result.habit.id, result.habit.name, HabitKind.SIMPLE))
            SimpleHabitCreationResult.AuthRequired -> HabitCreationOutcome.AuthRequired
            SimpleHabitCreationResult.InvalidRequest -> HabitCreationOutcome.Invalid
            SimpleHabitCreationResult.IdReused -> HabitCreationOutcome.IdReused
            SimpleHabitCreationResult.Unconfirmed -> HabitCreationOutcome.Unconfirmed
        }
        is HabitCreationCommand.Compound -> when (val result = client.createCompoundHabit(command.request)) {
            is CompoundHabitCreationResult.Accepted ->
                HabitCreationOutcome.Accepted(HabitListEntry(result.habit.id, result.habit.name, HabitKind.COMPOUND))
            CompoundHabitCreationResult.AuthRequired -> HabitCreationOutcome.AuthRequired
            CompoundHabitCreationResult.InvalidRequest -> HabitCreationOutcome.Invalid
            CompoundHabitCreationResult.IdReused -> HabitCreationOutcome.IdReused
            CompoundHabitCreationResult.Unconfirmed -> HabitCreationOutcome.Unconfirmed
        }
    }

    fun openHabitWeek(habitId: String) {
        val habits = mutableState.value.habits ?: return
        if (habits.loading || habits.detailHabit != null || habits.creation != null) return
        val habit = habits.items.firstOrNull { it.id == habitId } ?: return
        showCurrentHabitWeek(habits, habit)
    }

    private fun showCurrentHabitWeek(habits: HabitDemoState, habit: HabitListEntry) {
        val window = HabitCalendar.currentWeek(habitToday().toString())
        val week = HabitWeekState(habit, window, error = if (window == null) R.string.habit_week_error else null)
        setHabits(habits.copy(week = week, summaries = emptyList()))
        loadHabitWeek()
    }

    fun loadHabitWeek() {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        val window = week.window ?: return
        if (week.loading || week.mark != null || week.parts != null || week.goalEditor?.requestRunning == true) return
        val habitId = week.habit.id
        val generation = ++demoGeneration
        setHabits(habits.copy(week = week.copy(loading = true, error = null)))
        habitDetailJob = viewModelScope.launch { readHabitWeek(habitId, window, generation, afterMark = false) }
    }

    fun openHabitMonth() {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        if (!week.canOpenMonth) return
        val window = HabitCalendar.window(HabitCalendarScale.MONTH, habitToday().toString()) ?: return
        openHabitSummary(habits, week.habit, window)
    }

    fun openHabitYear() {
        val habits = mutableState.value.habits ?: return
        val month = habits.summary ?: return
        if (habits.week != null || habits.summaries.size != 1 ||
            month.window.scale != HabitCalendarScale.MONTH || month.loading
        ) return
        val window = HabitCalendar.window(HabitCalendarScale.YEAR, month.window.from) ?: return
        openHabitSummary(habits, month.habit, window)
    }

    fun openHabitYearMonth(firstDay: String) {
        val habits = mutableState.value.habits ?: return
        val year = habits.summary ?: return
        if (habits.week != null || year.window.scale != HabitCalendarScale.YEAR ||
            year.loading || year.error != null || year.periods.none { it.firstDay == firstDay }
        ) return
        val window = HabitCalendar.window(HabitCalendarScale.MONTH, firstDay) ?: return
        openHabitSummary(habits, year.habit, window)
    }

    private fun openHabitSummary(habits: HabitDemoState, habit: HabitListEntry, window: HabitCalendarWindow) {
        invalidateHabitDetail()
        setHabits(habits.copy(week = null, summaries = habits.summaries + HabitSummaryState(habit, window)))
        loadHabitSummary()
    }

    fun loadHabitSummary() {
        val habits = mutableState.value.habits ?: return
        val summary = habits.summary ?: return
        if (habits.week != null || summary.loading) return
        val habitId = summary.habit.id
        val window = summary.window
        val generation = ++demoGeneration
        val ancestors = habits.summaries.dropLast(1)
        setHabits(habits.copy(summaries = ancestors + summary.copy(loading = true, error = null)))
        habitDetailJob = viewModelScope.launch {
            if (currentHabits(generation, habitId) == null) return@launch
            val result = client.habitHistory(habitId, window.from, window.to, window.grouping)
            val current = currentHabits(generation, habitId) ?: return@launch
            if (result == HabitHistoryResult.AuthRequired) {
                demoAuthRequired()
                return@launch
            }
            val periods = (result as? HabitHistoryResult.Loaded)?.history?.periods
                ?.takeIf { matchesHabitSummary(it, window) }
            val updated = if (periods != null) {
                summary.copy(periods = periods, loading = false, error = null)
            } else {
                val year = window.scale == HabitCalendarScale.YEAR
                val error = when (result) {
                    HabitHistoryResult.Unavailable -> R.string.habit_week_unavailable
                    HabitHistoryResult.Offline -> if (year) R.string.habit_year_offline else R.string.habit_month_offline
                    else -> if (year) R.string.habit_year_error else R.string.habit_month_error
                }
                summary.copy(loading = false, error = error)
            }
            setHabits(current.copy(summaries = ancestors + updated))
        }
    }

    fun openHabitMonthWeek(firstDay: String) {
        val habits = mutableState.value.habits ?: return
        val month = habits.summary ?: return
        if (habits.week != null || month.window.scale != HabitCalendarScale.MONTH ||
            month.loading || month.error != null || month.periods.none { it.firstDay == firstDay }
        ) return
        val window = HabitCalendar.window(HabitCalendarScale.WEEK, firstDay) ?: return
        invalidateHabitDetail()
        setHabits(habits.copy(week = HabitWeekState(month.habit, window, isCurrent = false)))
        loadHabitWeek()
    }

    fun returnToCurrentHabitWeek() {
        val habits = mutableState.value.habits ?: return
        val summary = habits.summary ?: return
        invalidateHabitDetail()
        showCurrentHabitWeek(habits, summary.habit)
    }

    fun openHabitGoal() {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        if (!week.canOpenGoal) return
        val date = habitToday()
        val count = week.days.firstOrNull { it.firstDay == date.toString() }?.goalTotal.orEmpty()
        setHabitGoalEditor(habits, week, HabitGoalEditor(date, count))
    }

    fun closeHabitGoal() {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        if (week.goalEditor?.requestRunning != false) return
        setHabitGoalEditor(habits, week, null)
    }

    fun selectHabitGoalDate(date: LocalDate) {
        if (date.year !in 1..9999) return
        editHabitGoal { it.copy(date = date, phase = HabitGoalPhase.Editing) }
    }

    fun changeHabitGoalCount(count: String) = editHabitGoal { it.copy(count = count, phase = HabitGoalPhase.Editing) }

    private fun editHabitGoal(change: (HabitGoalEditor) -> HabitGoalEditor) {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        val editor = week.goalEditor?.takeIf { it.canEdit && week.canUseGoalEditor } ?: return
        setHabitGoalEditor(habits, week, change(editor))
    }

    fun updateHabitGoal(clear: Boolean) {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        val window = week.window ?: return
        val editor = week.goalEditor?.takeIf { it.canEdit && week.canUseGoalEditor } ?: return
        val count = if (clear) null else (editor.timesPerDay ?: return)
        val generation = ++demoGeneration
        val habitId = week.habit.id
        val date = editor.date.toString()
        val saving = editor.copy(phase = HabitGoalPhase.Saving)
        setHabitGoalEditor(habits, week, saving)
        habitDetailJob = viewModelScope.launch {
            if (currentHabits(generation, habitId) == null) return@launch
            val result = client.setHabitGoal(habitId, date, count)
            val current = currentHabits(generation, habitId) ?: return@launch
            val currentWeek = current.week ?: return@launch
            val phase = when (result) {
                HabitGoalUpdateResult.Accepted -> {
                    // The save is confirmed now. Updating the calendar is a separate read.
                    val reading = saving.copy(count = count?.toString().orEmpty(), phase = HabitGoalPhase.Reading)
                    setHabitGoalEditor(current, currentWeek, reading)
                    readAfterHabitGoal(habitId, window, generation, writeConfirmed = true)
                    return@launch
                }
                HabitGoalUpdateResult.AuthRequired -> {
                    demoAuthRequired()
                    return@launch
                }
                HabitGoalUpdateResult.Unavailable -> HabitGoalPhase.Rejected(R.string.habit_week_unavailable)
                HabitGoalUpdateResult.InvalidRequest -> HabitGoalPhase.Rejected(R.string.habit_goal_invalid)
                HabitGoalUpdateResult.DateConflict -> HabitGoalPhase.Rejected(R.string.habit_goal_date_conflict)
                HabitGoalUpdateResult.UsesParts -> HabitGoalPhase.Rejected(R.string.habit_goal_uses_parts)
                HabitGoalUpdateResult.Unconfirmed -> HabitGoalPhase.Unconfirmed
            }
            setHabitGoalEditor(current, currentWeek, saving.copy(phase = phase))
        }
    }

    fun checkHabitGoal() {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        val window = week.window ?: return
        val editor = week.goalEditor ?: return
        val writeConfirmed = when (val phase = editor.phase) {
            is HabitGoalPhase.ReadFailed -> phase.writeConfirmed
            HabitGoalPhase.Unconfirmed -> false
            else -> return
        }
        if (!week.canUseGoalEditor) return
        val generation = ++demoGeneration
        setHabitGoalEditor(habits, week, editor.copy(phase = HabitGoalPhase.Reading))
        habitDetailJob = viewModelScope.launch {
            readAfterHabitGoal(week.habit.id, window, generation, writeConfirmed)
        }
    }

    private suspend fun readAfterHabitGoal(
        habitId: String,
        window: HabitCalendarWindow,
        generation: Long,
        writeConfirmed: Boolean,
    ) {
        if (currentHabits(generation, habitId) == null) return
        val result = client.habitHistory(habitId, window.from, window.to, window.grouping)
        val current = currentHabits(generation, habitId) ?: return
        val week = current.week ?: return
        val editor = week.goalEditor ?: return
        if (result == HabitHistoryResult.AuthRequired) {
            demoAuthRequired()
            return
        }
        val days = loadedHabitDays(result, window)
        if (days == null) {
            setHabitGoalEditor(current, week, editor.copy(phase = HabitGoalPhase.ReadFailed(writeConfirmed)))
            return
        }
        val updated = week.copy(days = days, error = null)
        if (writeConfirmed) {
            setHabitGoalEditor(current, updated, editor.copy(phase = HabitGoalPhase.Saved))
            return
        }
        val date = editor.date.toString()
        val day = days.firstOrNull { it.firstDay == date }
        if (day != null) {
            setHabitGoalEditor(current, updated, editor.observing(day))
            return
        }

        setHabits(current.copy(week = updated))
        // A selected date in another week still needs its own readback after an uncertain save.
        val dayWindow = HabitCalendarWindow(HabitCalendarScale.WEEK, date, date)
        val selected = client.habitHistory(habitId, date, date, dayWindow.grouping)
        val latest = currentHabits(generation, habitId) ?: return
        val latestWeek = latest.week ?: return
        if (selected == HabitHistoryResult.AuthRequired) {
            demoAuthRequired()
            return
        }
        val matched = loadedHabitDays(selected, dayWindow)?.singleOrNull()
        val checked = if (matched == null) editor.copy(phase = HabitGoalPhase.ReadFailed(false)) else editor.observing(matched)
        setHabitGoalEditor(latest, latestWeek, checked)
    }

    private fun HabitGoalEditor.observing(day: HabitHistoryPeriod): HabitGoalEditor =
        copy(count = day.goalTotal.orEmpty(), phase = HabitGoalPhase.Observed(day.goalTotal))

    private fun setHabitGoalEditor(habits: HabitDemoState, week: HabitWeekState, editor: HabitGoalEditor?) {
        setHabits(habits.copy(week = week.copy(goalEditor = editor)))
    }

    fun markHabitToday(habitId: String) {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        if (week.habit.id != habitId || !week.canMark) return
        val date = habitToday().toString()
        val window = HabitCalendar.currentWeek(date) ?: return
        val command = HabitMarkCommand(habitId, UUID.randomUUID().toString(), date, window, ++demoGeneration)
        startHabitMark(habits, week, command)
    }

    fun retryHabitMark(habitId: String) {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        val command = (week.mark as? HabitMarkState.Unconfirmed)?.command ?: return
        if (command.generation != demoGeneration || command.habitId != habitId || week.habit.id != habitId) return
        startHabitMark(habits, week, command)
    }

    private fun startHabitMark(habits: HabitDemoState, week: HabitWeekState, command: HabitMarkCommand) {
        // Reserve the command before another tap can start a separate completion.
        setHabits(habits.copy(week = week.copy(mark = HabitMarkState.Saving(command))))
        habitDetailJob = viewModelScope.launch { sendHabitMark(command) }
    }

    private suspend fun sendHabitMark(command: HabitMarkCommand) {
        val habitId = command.habitId
        val generation = command.generation
        if (currentHabits(generation, habitId)?.week?.mark != HabitMarkState.Saving(command)) return
        val result = client.markHabitCompletion(habitId, command.completionId, command.date)
        val current = currentHabits(generation, habitId) ?: return
        val week = current.week ?: return
        if (result == HabitCompletionMarkResult.Accepted) {
            val days = if (week.window == command.window) week.days else emptyList()
            val refreshing = week.copy(window = command.window, days = days, mark = HabitMarkState.Refreshing)
            setHabits(current.copy(week = refreshing))
            readHabitWeek(habitId, command.window, generation, afterMark = true)
            return
        }
        val mark = when (result) {
            HabitCompletionMarkResult.AuthRequired -> {
                demoAuthRequired()
                return
            }
            HabitCompletionMarkResult.Unavailable -> HabitMarkState.Rejected(R.string.habit_week_unavailable)
            HabitCompletionMarkResult.UsesParts -> HabitMarkState.Rejected(R.string.habit_mark_uses_parts)
            HabitCompletionMarkResult.InvalidRequest, HabitCompletionMarkResult.CompletionIdReused ->
                HabitMarkState.Rejected(R.string.habit_mark_rejected)
            else -> HabitMarkState.Unconfirmed(command)
        }
        setHabits(current.copy(week = week.copy(mark = mark)))
    }

    fun reloadAfterHabitMark(habitId: String) {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        val window = week.window ?: return
        if (week.habit.id != habitId || week.mark != HabitMarkState.RefreshFailed || week.goalEditor?.requestRunning == true) return
        val generation = ++demoGeneration
        setHabits(habits.copy(week = week.copy(mark = HabitMarkState.Refreshing)))
        habitDetailJob = viewModelScope.launch { readHabitWeek(habitId, window, generation, afterMark = true) }
    }

    private suspend fun readHabitWeek(habitId: String, window: HabitCalendarWindow, generation: Long, afterMark: Boolean) {
        if (currentHabits(generation, habitId) == null) return
        val result = client.habitHistory(habitId, window.from, window.to, window.grouping)
        val current = currentHabits(generation, habitId) ?: return
        val week = current.week ?: return
        if (result == HabitHistoryResult.AuthRequired) {
            demoAuthRequired()
            return
        }
        val days = loadedHabitDays(result, window)
        val updated = when {
            days != null -> week.copy(
                days = days, loading = false, mark = if (afterMark) HabitMarkState.Saved else week.mark,
            )
            afterMark -> week.copy(mark = HabitMarkState.RefreshFailed)
            else -> {
                val error = when (result) {
                    HabitHistoryResult.Unavailable -> R.string.habit_week_unavailable
                    HabitHistoryResult.Offline -> R.string.habit_offline
                    else -> R.string.habit_week_error
                }
                week.copy(loading = false, error = error)
            }
        }
        setHabits(current.copy(week = updated))
    }

    fun openHabitParts(habitId: String) {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        if (week.habit.id != habitId || !week.canOpenParts) return
        val date = habitToday().toString()
        if (HabitCalendar.currentWeek(date) == null) return
        startHabitPartsRead(habits, week, date)
    }

    fun reloadHabitParts(habitId: String) {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        val parts = week.parts ?: return
        if (week.habit.id != habitId || parts.loading || parts.error == null) return
        startHabitPartsRead(habits, week, parts.date)
    }

    private fun startHabitPartsRead(habits: HabitDemoState, week: HabitWeekState, date: String) {
        val habitId = week.habit.id
        val generation = ++demoGeneration
        setHabits(habits.copy(week = week.copy(parts = HabitPartsState(date, loading = true))))
        habitDetailJob = viewModelScope.launch {
            if (currentHabitParts(generation, habitId, date) == null) return@launch
            val result = client.habitDayParts(habitId, date)
            val current = currentHabitParts(generation, habitId, date) ?: return@launch
            val selected = current.week ?: return@launch
            val parts = selected.parts?.copy(loading = false) ?: return@launch
            val updated = when (result) {
                is HabitDayPartsResult.Loaded -> {
                    if (validHabitParts(result.day, date)) parts.copy(day = result.day)
                    else parts.copy(error = R.string.habit_parts_error)
                }
                HabitDayPartsResult.AuthRequired -> {
                    demoAuthRequired()
                    return@launch
                }
                HabitDayPartsResult.Offline -> parts.copy(error = R.string.habit_parts_offline)
                HabitDayPartsResult.Unavailable, HabitDayPartsResult.NoParts ->
                    parts.copy(error = R.string.habit_parts_unavailable)
                else -> parts.copy(error = R.string.habit_parts_error)
            }
            setHabits(current.copy(week = selected.copy(parts = updated)))
        }
    }

    fun closeHabitParts(habitId: String) {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        val parts = week.parts ?: return
        if (week.habit.id != habitId) return
        val generation = ++demoGeneration
        cancelHabitDetailJob()
        val command = parts.mark?.pendingCommand
        if (command == null) {
            setHabits(habits.copy(week = week.copy(parts = null)))
            return
        }
        // A dismissed write may have reached the server. Observe the week under a new generation.
        val window = command.window
        val days = if (week.window == window) week.days else emptyList()
        val updated = week.copy(window = window, days = days, loading = true, error = null, parts = null)
        setHabits(habits.copy(week = updated))
        habitDetailJob = viewModelScope.launch { readHabitWeek(habitId, window, generation, afterMark = false) }
    }

    fun markHabitPart(habitId: String, partId: String) {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        val parts = week.parts ?: return
        val day = parts.day ?: return
        if (week.habit.id != habitId || !parts.canMark ||
            day.parts.none { it.id == partId && !it.completed }
        ) return
        val date = habitToday().toString()
        val window = HabitCalendar.currentWeek(date) ?: return
        if (date != parts.date) {
            // The previously loaded flags describe another day.
            startHabitPartsRead(habits, week, date)
            return
        }
        val command = HabitPartMarkCommand(habitId, partId, date, window, ++demoGeneration)
        startHabitPartMark(habits, week, parts, command)
    }

    fun retryHabitPartMark(habitId: String) {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        val parts = week.parts ?: return
        val command = (parts.mark as? HabitPartMarkState.Unconfirmed)?.command ?: return
        if (week.habit.id != habitId || command.generation != demoGeneration) return
        startHabitPartMark(habits, week, parts, command)
    }

    private fun startHabitPartMark(
        habits: HabitDemoState, week: HabitWeekState, parts: HabitPartsState, command: HabitPartMarkCommand,
    ) {
        setHabits(habits.copy(week = week.copy(parts = parts.copy(mark = HabitPartMarkState.Saving(command)))))
        habitDetailJob = viewModelScope.launch { sendHabitPartMark(command) }
    }

    private suspend fun sendHabitPartMark(command: HabitPartMarkCommand) {
        val (habitId, partId, date, _, generation) = command
        if (currentHabitParts(generation, habitId, date)?.week?.parts?.mark != HabitPartMarkState.Saving(command)) return
        val result = client.markHabitPart(habitId, partId, date)
        val current = currentHabitParts(generation, habitId, date) ?: return
        val week = current.week ?: return
        val parts = week.parts ?: return
        val mark = when (result) {
            HabitPartMarkResult.Accepted -> HabitPartMarkState.Refreshing(command)
            HabitPartMarkResult.AuthRequired -> {
                demoAuthRequired()
                return
            }
            HabitPartMarkResult.Unavailable -> HabitPartMarkState.Rejected(R.string.habit_part_mark_unavailable)
            HabitPartMarkResult.NotStarted -> HabitPartMarkState.Rejected(R.string.habit_parts_not_started)
            HabitPartMarkResult.InvalidRequest -> HabitPartMarkState.Rejected(R.string.habit_mark_rejected)
            HabitPartMarkResult.Unconfirmed -> HabitPartMarkState.Unconfirmed(command)
        }
        setHabits(current.copy(week = week.copy(parts = parts.copy(mark = mark))))
        if (result == HabitPartMarkResult.Accepted) readAfterHabitPartMark(command)
    }

    fun reloadAfterHabitPartMark(habitId: String) {
        val habits = mutableState.value.habits ?: return
        val week = habits.week ?: return
        val parts = week.parts ?: return
        val command = (parts.mark as? HabitPartMarkState.RefreshFailed)?.command ?: return
        if (week.habit.id != habitId || command.generation != demoGeneration) return
        setHabits(habits.copy(week = week.copy(parts = parts.copy(mark = HabitPartMarkState.Refreshing(command)))))
        habitDetailJob = viewModelScope.launch { readAfterHabitPartMark(command) }
    }

    private suspend fun readAfterHabitPartMark(command: HabitPartMarkCommand) {
        val (habitId, partId, date, window, generation) = command
        if (currentHabitParts(generation, habitId, date) == null) return
        val result = client.habitDayParts(habitId, date)
        val current = currentHabitParts(generation, habitId, date) ?: return
        if (result == HabitDayPartsResult.AuthRequired) {
            demoAuthRequired()
            return
        }
        val day = (result as? HabitDayPartsResult.Loaded)?.day
        if (day == null || !validHabitParts(day, date) || day.parts.none { it.id == partId && it.completed }) {
            failHabitPartRead(current, command)
            return
        }

        val history = client.habitHistory(habitId, window.from, window.to, window.grouping)
        val observed = currentHabitParts(generation, habitId, date) ?: return
        if (history == HabitHistoryResult.AuthRequired) {
            demoAuthRequired()
            return
        }
        val days = loadedHabitDays(history, window)
        val period = days?.firstOrNull { it.firstDay == date }
        if (days == null || period == null || period.completedCount != day.completedCount ||
            period.goalTotal != day.goal?.toString()
        ) {
            failHabitPartRead(observed, command)
            return
        }
        val week = observed.week ?: return
        val parts = week.parts?.copy(day = day, mark = HabitPartMarkState.Saved) ?: return
        // Publish the verified pair together, keeping the previous values until both reads match.
        setHabits(observed.copy(week = week.copy(window = window, days = days, parts = parts)))
    }

    private fun failHabitPartRead(current: HabitDemoState, command: HabitPartMarkCommand) {
        val week = current.week ?: return
        val parts = week.parts?.copy(mark = HabitPartMarkState.RefreshFailed(command)) ?: return
        setHabits(current.copy(week = week.copy(parts = parts)))
    }

    private suspend fun currentHabitParts(generation: Long, habitId: String, date: String): HabitDemoState? =
        currentHabits(generation, habitId)?.takeIf { it.week?.parts?.date == date }

    private fun validHabitParts(day: HabitDayParts, date: String): Boolean {
        val ids = day.parts.map { it.id }
        if (day.date != date || ids.toSet().size != ids.size ||
            ids.any { id -> runCatching { UUID.fromString(id).toString() }.getOrNull() != id } ||
            day.completedCount != day.parts.count { it.completed }.toLong()
        ) return false
        return if (day.goal == null) day.completedCount == 0L else day.goal == day.parts.size
    }

    private fun loadedHabitDays(result: HabitHistoryResult, window: HabitCalendarWindow): List<HabitHistoryPeriod>? =
        (result as? HabitHistoryResult.Loaded)?.history?.periods?.takeIf { matchesHabitWeek(it, window) }

    fun backFromHabits() {
        val habits = mutableState.value.habits ?: return
        val summary = habits.summary
        invalidateHabitDetail()
        when {
            habits.week != null -> setHabits(habits.copy(week = null))
            habits.summaries.size > 1 -> setHabits(habits.copy(summaries = habits.summaries.dropLast(1)))
            summary != null -> showCurrentHabitWeek(habits, summary.habit)
            else -> setHabits(null)
        }
    }

    private fun invalidateHabitDetail() {
        ++demoGeneration
        cancelHabitDetailJob()
    }

    private fun cancelHabitDetailJob() {
        habitDetailJob?.cancel()
        habitDetailJob = null
    }

    private fun setHabits(habits: HabitDemoState?) {
        mutableState.value = mutableState.value.copy(habits = habits)
    }

    private suspend fun currentHabits(generation: Long, habitId: String? = null): HabitDemoState? {
        currentCoroutineContext().ensureActive()
        return mutableState.value.habits?.takeIf { generation == demoGeneration && it.detailHabit?.id == habitId }
    }

    private fun matchesHabitWeek(periods: List<HabitHistoryPeriod>, window: HabitCalendarWindow): Boolean {
        var expected = LocalDate.parse(window.from)
        val last = LocalDate.parse(window.to)
        for (period in periods) {
            val date = expected.toString()
            if (expected > last || period.firstDay != date || period.lastDay != date ||
                period.periodStart != date || period.completedCount < 0
            ) return false
            expected = expected.plusDays(1)
        }
        return expected == last.plusDays(1)
    }

    private fun matchesHabitSummary(periods: List<HabitHistoryPeriod>, window: HabitCalendarWindow): Boolean {
        val periodScale = when (window.scale) {
            HabitCalendarScale.YEAR -> HabitCalendarScale.MONTH
            HabitCalendarScale.MONTH -> HabitCalendarScale.WEEK
            HabitCalendarScale.WEEK -> return false
        }
        var first = LocalDate.parse(window.from)
        val last = LocalDate.parse(window.to)
        for (period in periods) {
            if (first > last) return false
            val fullPeriod = HabitCalendar.window(periodScale, first.toString()) ?: return false
            val clippedLast = minOf(last, LocalDate.parse(fullPeriod.to))
            val days = clippedLast.dayOfMonth - first.dayOfMonth + 1
            if (period.periodStart != fullPeriod.from || period.firstDay != first.toString() ||
                period.lastDay != clippedLast.toString() || period.completedCount < 0 ||
                period.daysWithGoal !in 0..days || period.daysMeetingGoal !in 0..period.daysWithGoal ||
                (period.goalTotal == null) != (period.daysWithGoal == 0)
            ) return false
            first = clippedLast.plusDays(1)
        }
        return first == last.plusDays(1)
    }

    fun loadDiaryDays() {
        val diary = mutableState.value.diary ?: return
        if (diary.detail != null || !diary.days.canLoad) return
        val generation = ++demoGeneration
        setDiary(diary.copy(days = diary.days.copy(loading = true, error = null)))
        viewModelScope.launch {
            val result = client.diaryDays(before = diary.days.next, limit = diaryPageSize)
            ensureActive()
            val current = currentDiary(generation) ?: return@launch
            val days = current.days.copy(loading = false)
            val updated = when (result) {
                is DiaryDaysResult.Loaded -> days.copy(
                    items = days.items + result.page.days,
                    next = result.page.nextBefore,
                    loaded = true,
                )
                DiaryDaysResult.AuthRequired -> {
                    demoAuthRequired()
                    return@launch
                }
                DiaryDaysResult.Offline -> days.copy(error = R.string.diary_offline)
                else -> days.copy(error = R.string.diary_days_error)
            }
            setDiary(current.copy(days = updated))
        }
    }

    fun openDiaryDay(date: String) {
        val diary = mutableState.value.diary ?: return
        if (diary.detail != null || diary.days.loading) return
        val day = diary.days.items.firstOrNull { it.date == date } ?: return
        setDiary(diary.copy(detail = DiaryDetailState(date = day.date, title = day.title)))
        loadDiaryEntries()
    }

    fun loadDiaryEntries() {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        if (!detail.canPageEntries) return
        val generation = ++demoGeneration
        setDiary(diary.copy(detail = detail.copy(entries = detail.entries.copy(loading = true, error = null))))
        viewModelScope.launch { readDiaryEntries(generation, detail.date) }
    }

    private suspend fun readDiaryEntries(generation: Long, date: String) {
        val page = currentDiaryDetail(generation, date)?.detail?.entries ?: return
        val result = client.diaryDay(date = date, after = page.next, limit = diaryPageSize)
        val current = currentDiaryDetail(generation, date) ?: return
        val detail = current.detail ?: return
        val entries = detail.entries.copy(loading = false)
        when (result) {
            is DiaryDayResult.Loaded -> {
                val items = if (entries.loaded) entries.items + result.page.entries else result.page.entries
                val updated = entries.copy(items = items, next = result.page.nextAfter, loaded = true)
                replaceDiaryTitle(current, detail.copy(entries = updated), result.page.title)
            }
            DiaryDayResult.AuthRequired -> demoAuthRequired()
            else -> {
                val error = if (result == DiaryDayResult.Offline) R.string.diary_offline else R.string.diary_entries_error
                setDiary(current.copy(detail = detail.copy(entries = entries.copy(error = error))))
            }
        }
    }

    fun editDiaryTitle() {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        if (!detail.canStartEditor) return
        setDiary(diary.copy(detail = detail.copy(titleEditor = DiaryTitleEditor(draft = detail.title.orEmpty()))))
    }

    fun changeDiaryTitle(draft: String) {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        val editor = detail.titleEditor
        if (editor.draft == null || editor.operation != null) return
        setDiary(diary.copy(detail = detail.copy(titleEditor = editor.copy(draft = draft))))
    }

    fun saveDiaryTitle() {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        val editor = detail.titleEditor
        val draft = editor.draft ?: return
        if (detail.operationInProgress || !editor.canSave) return
        val date = detail.date
        val generation = ++demoGeneration
        setDiary(diary.copy(detail = detail.copy(
            titleEditor = editor.copy(operation = DiaryTitleOperation.SAVE, readback = null),
        )))
        viewModelScope.launch {
            if (currentDiaryDetail(generation, date) == null) return@launch
            val prepared = client.prepareDiaryDayTitle(date, draft)
            val current = currentDiaryDetail(generation, date) ?: return@launch
            when (prepared) {
                is DiaryDayTitlePreparationResult.Ready -> {
                    val result = client.sendDiaryDayTitle(prepared.command)
                    val active = currentDiaryDetail(generation, date) ?: return@launch
                    when (result) {
                        is DiaryDayTitleWriteResult.Accepted -> readDiaryTitle(generation, date, result.title)
                        DiaryDayTitleWriteResult.AuthRequired, DiaryDayTitleWriteResult.StaleCommand -> demoAuthRequired()
                        DiaryDayTitleWriteResult.InvalidRequest -> finishDiaryTitle(active, DiaryTitleFeedback.INVALID)
                        DiaryDayTitleWriteResult.Unavailable -> finishDiaryTitle(active, DiaryTitleFeedback.UNAVAILABLE)
                        DiaryDayTitleWriteResult.Unconfirmed -> finishDiaryTitle(active, DiaryTitleFeedback.UNCONFIRMED)
                    }
                }
                DiaryDayTitlePreparationResult.AuthRequired -> demoAuthRequired()
                DiaryDayTitlePreparationResult.InvalidRequest -> finishDiaryTitle(current, DiaryTitleFeedback.INVALID)
                DiaryDayTitlePreparationResult.Error -> finishDiaryTitle(current, DiaryTitleFeedback.PREPARATION_FAILED)
            }
        }
    }

    fun rereadDiaryTitle() {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        val editor = detail.titleEditor
        if (detail.operationInProgress || editor.feedback != DiaryTitleFeedback.UNCONFIRMED) {
            return
        }
        val generation = ++demoGeneration
        setDiary(diary.copy(detail = detail.copy(
            titleEditor = editor.copy(operation = DiaryTitleOperation.REREAD, readback = null),
        )))
        viewModelScope.launch { readDiaryTitle(generation, detail.date) }
    }

    private suspend fun readDiaryTitle(generation: Long, date: String, acceptedTitle: String? = null) {
        if (currentDiaryDetail(generation, date) == null) return
        val result = client.diaryDay(date, limit = diaryPageSize)
        val diary = currentDiaryDetail(generation, date) ?: return
        val detail = diary.detail ?: return
        if (result == DiaryDayResult.AuthRequired) {
            demoAuthRequired()
            return
        }
        val editor = if (acceptedTitle != null) {
            DiaryTitleEditor(
                feedback = DiaryTitleFeedback.SAVED,
                readback = if (result is DiaryDayResult.Loaded) null else false,
            )
        } else {
            detail.titleEditor.copy(operation = null, readback = result is DiaryDayResult.Loaded)
        }
        val title = if (result is DiaryDayResult.Loaded) result.page.title else acceptedTitle ?: detail.title
        // This GET observes the title only. The entry pager keeps its original position.
        replaceDiaryTitle(diary, detail.copy(titleEditor = editor), title)
    }

    fun addDiaryEntry() {
        val diary = mutableState.value.diary ?: return
        if (diary.detail?.canStartEditor != true) return
        setDiaryEntryEditor(diary, DiaryEntryEditor(draft = ""))
    }

    fun changeDiaryEntry(draft: String) {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        val editor = detail.entryEditor
        if (detail.operationInProgress || editor.draft == null || editor.command != null) return
        setDiaryEntryEditor(diary, editor.copy(draft = draft, feedback = null))
    }

    fun cancelDiaryEntry() {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        val editor = detail.entryEditor
        if (detail.operationInProgress || editor.draft == null || editor.command != null) return
        setDiaryEntryEditor(diary, DiaryEntryEditor())
    }

    fun saveDiaryEntry() {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        val editor = detail.entryEditor
        val draft = editor.draft ?: return
        if (detail.operationInProgress || !editor.canSubmit) return
        val generation = ++demoGeneration
        setDiaryEntryEditor(diary, editor.copy(saving = true, feedback = null))
        viewModelScope.launch { sendDiaryEntry(generation, detail.date, draft, editor.command) }
    }

    private suspend fun sendDiaryEntry(generation: Long, date: String, draft: String, retry: DiaryEntryCommand?) {
        if (currentDiaryDetail(generation, date) == null) return
        val command = if (retry != null) {
            retry
        } else {
            val prepared = client.prepareDiaryEntry(date, UUID.randomUUID().toString(), draft, emptyList())
            val current = currentDiaryDetail(generation, date) ?: return
            when (prepared) {
                is DiaryEntryPreparationResult.Ready -> prepared.command
                DiaryEntryPreparationResult.AuthRequired -> {
                    demoAuthRequired()
                    return
                }
                DiaryEntryPreparationResult.InvalidRequest, DiaryEntryPreparationResult.Error -> {
                    val feedback = if (prepared == DiaryEntryPreparationResult.InvalidRequest) {
                        DiaryEntryFeedback.INVALID
                    } else {
                        DiaryEntryFeedback.PREPARATION_FAILED
                    }
                    setDiaryEntryEditor(current, DiaryEntryEditor(draft = draft, feedback = feedback))
                    return
                }
            }
        }

        val result = client.sendDiaryEntry(command)
        val current = currentDiaryDetail(generation, date) ?: return
        when (result) {
            is DiaryEntryWriteResult.Accepted -> {
                val detail = current.detail ?: return
                // Keep showing known entries while refreshing the first page and its cursor.
                val entries = detail.entries.copy(next = null, loaded = false, loading = true, error = null)
                val updated = detail.copy(
                    entries = entries,
                    entryEditor = DiaryEntryEditor(feedback = DiaryEntryFeedback.SAVED),
                    acceptedEntries = listOf(result.entry) + detail.acceptedEntries.filterNot { it.id == result.entry.id },
                )
                setDiary(current.copy(detail = updated))
                readDiaryEntries(generation, date)
            }
            DiaryEntryWriteResult.AuthRequired, DiaryEntryWriteResult.StaleCommand -> demoAuthRequired()
            DiaryEntryWriteResult.InvalidRequest, DiaryEntryWriteResult.IdReused ->
                setDiaryEntryEditor(current, DiaryEntryEditor(draft = draft, feedback = DiaryEntryFeedback.REJECTED))
            DiaryEntryWriteResult.Unconfirmed ->
                setDiaryEntryEditor(current, DiaryEntryEditor(draft = draft, command = command))
        }
    }

    fun addDiaryClarification(entryId: String) {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        if (!detail.canStartEditor || detail.visibleEntries.none { it.id == entryId }) return
        setDiary(diary.copy(detail = detail.copy(
            clarificationEditor = DiaryClarificationEditor(entryId),
            clarificationReadback = null,
        )))
    }

    fun changeDiaryClarification(entryId: String, draft: String) {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        val editor = detail.clarificationEditor ?: return
        if (detail.operationInProgress || editor.entryId != entryId || editor.command != null) return
        setDiaryClarificationEditor(diary, editor.copy(draft = draft, error = null))
    }

    fun cancelDiaryClarification(entryId: String) {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        val editor = detail.clarificationEditor ?: return
        if (detail.operationInProgress || editor.entryId != entryId || editor.command != null) return
        setDiaryClarificationEditor(diary, null)
    }

    fun saveDiaryClarification(entryId: String) {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        val editor = detail.clarificationEditor ?: return
        if (detail.operationInProgress || editor.entryId != entryId || !editor.canSubmit) return
        val generation = ++demoGeneration
        setDiaryClarificationEditor(diary, editor.copy(saving = true, error = null))
        viewModelScope.launch { sendDiaryClarification(generation, detail.date, editor) }
    }

    private suspend fun sendDiaryClarification(generation: Long, date: String, editor: DiaryClarificationEditor) {
        val entryId = editor.entryId
        suspend fun currentEditor(): DiaryState? =
            currentDiaryDetail(generation, date)?.takeIf { it.detail?.clarificationEditor?.entryId == entryId }

        if (currentEditor() == null) return
        val command = editor.command ?: run {
            val prepared = client.prepareDiaryClarification(date, entryId, UUID.randomUUID().toString(), editor.draft)
            val current = currentEditor() ?: return
            when (prepared) {
                is DiaryClarificationPreparationResult.Ready -> prepared.command
                DiaryClarificationPreparationResult.AuthRequired -> {
                    demoAuthRequired()
                    return
                }
                DiaryClarificationPreparationResult.InvalidRequest, DiaryClarificationPreparationResult.Error -> {
                    setDiaryClarificationEditor(
                        current, editor.copy(error = R.string.diary_clarification_preparation_failed),
                    )
                    return
                }
            }
        }

        val result = client.sendDiaryClarification(command)
        val current = currentEditor() ?: return
        when (result) {
            DiaryClarificationResult.Accepted -> {
                val detail = current.detail ?: return
                setDiary(current.copy(detail = detail.copy(
                    clarificationEditor = null,
                    clarificationReadback = DiaryClarificationReadback(entryId),
                )))
                readDiaryClarification(generation, date, entryId)
            }
            DiaryClarificationResult.AuthRequired, DiaryClarificationResult.StaleCommand -> demoAuthRequired()
            DiaryClarificationResult.Unavailable -> setDiaryClarificationEditor(
                current, editor.copy(command = null, error = R.string.diary_clarification_unavailable),
            )
            DiaryClarificationResult.InvalidRequest, DiaryClarificationResult.IdReused -> setDiaryClarificationEditor(
                current, editor.copy(command = null, error = R.string.diary_clarification_rejected),
            )
            DiaryClarificationResult.Unconfirmed ->
                setDiaryClarificationEditor(current, editor.copy(command = command))
        }
    }

    fun rereadDiaryClarification(entryId: String) {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        val readback = detail.clarificationReadback ?: return
        if (detail.operationInProgress ||
            readback.entryId != entryId || readback.phase != DiaryClarificationReadPhase.FAILED
        ) return
        val generation = ++demoGeneration
        val reading = readback.copy(phase = DiaryClarificationReadPhase.READING)
        setDiary(diary.copy(detail = detail.copy(clarificationReadback = reading)))
        viewModelScope.launch { readDiaryClarification(generation, detail.date, entryId) }
    }

    private suspend fun readDiaryClarification(generation: Long, date: String, entryId: String) {
        val initial = currentDiaryDetail(generation, date)?.detail ?: return
        if (initial.clarificationReadback?.entryId != entryId) return
        // Start just before the target, keeping both the loaded pages and their cursor.
        var after = initial.visibleEntries.asSequence().map { it.id }.filter { it < entryId }.maxOrNull()
        while (true) {
            val result = client.diaryDay(date = date, after = after, limit = diaryPageSize)
            val current = currentDiaryDetail(generation, date) ?: return
            val detail = current.detail ?: return
            val readback = detail.clarificationReadback ?: return
            if (readback.entryId != entryId || readback.phase != DiaryClarificationReadPhase.READING) return
            when (result) {
                DiaryDayResult.AuthRequired -> {
                    demoAuthRequired()
                    return
                }
                is DiaryDayResult.Loaded -> {
                    val target = result.page.entries.firstOrNull { it.id == entryId }
                    if (target != null) {
                        val entries = detail.entries.copy(
                            items = detail.entries.items.map { if (it.id == entryId) target else it },
                        )
                        val updated = detail.copy(
                            entries = entries,
                            acceptedEntries = detail.acceptedEntries.map { if (it.id == entryId) target else it },
                            clarificationReadback = readback.copy(phase = DiaryClarificationReadPhase.LOADED),
                        )
                        replaceDiaryTitle(current, updated, result.page.title)
                        return
                    }
                    val next = result.page.nextAfter
                    if (next != null && next < entryId) {
                        after = next
                        continue
                    }
                }
                else -> Unit
            }
            val failed = readback.copy(phase = DiaryClarificationReadPhase.FAILED)
            setDiary(current.copy(detail = detail.copy(clarificationReadback = failed)))
            return
        }
    }

    fun backFromDiary() {
        val diary = mutableState.value.diary ?: return
        ++demoGeneration
        setDiary(if (diary.detail == null) null else diary.copy(detail = null))
    }

    private fun setDiary(diary: DiaryState?) {
        mutableState.value = mutableState.value.copy(diary = diary)
    }

    private fun currentDiary(generation: Long): DiaryState? =
        mutableState.value.diary.takeIf { generation == demoGeneration }

    private suspend fun currentDiaryDetail(generation: Long, date: String): DiaryState? {
        currentCoroutineContext().ensureActive()
        return currentDiary(generation)?.takeIf { it.detail?.date == date }
    }

    private fun finishDiaryTitle(diary: DiaryState, feedback: DiaryTitleFeedback) {
        val detail = diary.detail ?: return
        val editor = detail.titleEditor.copy(operation = null, feedback = feedback)
        setDiary(diary.copy(detail = detail.copy(titleEditor = editor)))
    }

    private fun setDiaryEntryEditor(diary: DiaryState, editor: DiaryEntryEditor) {
        val detail = diary.detail ?: return
        setDiary(diary.copy(detail = detail.copy(entryEditor = editor)))
    }

    private fun setDiaryClarificationEditor(diary: DiaryState, editor: DiaryClarificationEditor?) {
        val detail = diary.detail ?: return
        setDiary(diary.copy(detail = detail.copy(clarificationEditor = editor)))
    }

    private fun replaceDiaryTitle(diary: DiaryState, detail: DiaryDetailState, title: String?) {
        val items = diary.days.items.map { day ->
            if (day.date == detail.date && day.title != title) day.copy(title = title) else day
        }
        setDiary(diary.copy(days = diary.days.copy(items = items), detail = detail.copy(title = title)))
    }

    private fun demoAuthRequired() {
        ++demoGeneration
        cancelHabitDetailJob()
        cancelWellbeingJob()
        cancelAccountWeightJob()
        wellbeingOnReopen = null
        val screen = mutableState.value
        mutableState.value = screen.copy(
            history = screen.history?.copy(status = HistoryStatus.AUTH_REQUIRED),
            diary = null,
            habits = null,
            wellbeing = null,
            weightOpen = false,
            accountWeight = null,
            mainSleepOpen = false,
        )
    }

    private fun perform(resetWellbeing: Boolean = false, operation: suspend () -> HistoryState) {
        val previous = mutableState.value
        if (previous.busy) return
        // Clear demo UI before a session operation can wait behind an in-flight read.
        ++demoGeneration
        cancelHabitDetailJob()
        cancelWellbeingJob()
        cancelAccountWeightJob()
        if (resetWellbeing) wellbeingOnReopen = null
        mutableState.value = previous.copy(
            busy = true,
            diary = null,
            habits = null,
            wellbeing = null,
            weightOpen = false,
            accountWeight = null,
            mainSleepOpen = false,
        )
        viewModelScope.launch {
            val history = operation()
            if (history.status == HistoryStatus.AUTH_REQUIRED) wellbeingOnReopen = null
            mutableState.value = HistoryScreenState(history, busy = false)
        }
    }

    private companion object {
        const val diaryPageSize = 2
        const val habitPageSize = 2
        const val wellbeingPageSize = 20
    }
}
