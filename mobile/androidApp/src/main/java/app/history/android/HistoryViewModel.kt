package app.history.android

import android.icu.lang.UCharacter
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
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
import app.history.core.HistoryClient
import app.history.core.HistoryState
import app.history.core.HistoryStatus
import java.util.UUID
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch

internal data class HistoryScreenState(
    val history: HistoryState? = null,
    val busy: Boolean = true,
    val diary: DiaryState? = null,
)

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

internal class HistoryViewModel(private val client: HistoryClient) : ViewModel() {
    private val mutableState = MutableStateFlow(HistoryScreenState())
    private var diaryGeneration = 0L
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

    fun signIn(server: String, credential: String) = perform {
        client.signIn(baseUrl = server, credential = credential)
    }

    fun signOut() = perform { client.signOut() }

    fun showCached() = perform { client.cached() }

    fun openDiary() {
        val screen = mutableState.value
        val history = screen.history ?: return
        if (!BuildConfig.DEBUG || screen.busy || screen.diary != null ||
            !history.signedIn || history.status == HistoryStatus.AUTH_REQUIRED
        ) return
        setDiary(DiaryState())
        loadDiaryDays()
    }

    fun loadDiaryDays() {
        val diary = mutableState.value.diary ?: return
        if (diary.detail != null || !diary.days.canLoad) return
        val generation = ++diaryGeneration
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
                    diaryAuthRequired()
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
        val generation = ++diaryGeneration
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
            DiaryDayResult.AuthRequired -> diaryAuthRequired()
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
        val generation = ++diaryGeneration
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
                        DiaryDayTitleWriteResult.AuthRequired, DiaryDayTitleWriteResult.StaleCommand -> diaryAuthRequired()
                        DiaryDayTitleWriteResult.InvalidRequest -> finishDiaryTitle(active, DiaryTitleFeedback.INVALID)
                        DiaryDayTitleWriteResult.Unavailable -> finishDiaryTitle(active, DiaryTitleFeedback.UNAVAILABLE)
                        DiaryDayTitleWriteResult.Unconfirmed -> finishDiaryTitle(active, DiaryTitleFeedback.UNCONFIRMED)
                    }
                }
                DiaryDayTitlePreparationResult.AuthRequired -> diaryAuthRequired()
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
        val generation = ++diaryGeneration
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
            diaryAuthRequired()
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
        val generation = ++diaryGeneration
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
                    diaryAuthRequired()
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
            DiaryEntryWriteResult.AuthRequired, DiaryEntryWriteResult.StaleCommand -> diaryAuthRequired()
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
        val generation = ++diaryGeneration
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
                    diaryAuthRequired()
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
            DiaryClarificationResult.AuthRequired, DiaryClarificationResult.StaleCommand -> diaryAuthRequired()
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
        val generation = ++diaryGeneration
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
                    diaryAuthRequired()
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
        ++diaryGeneration
        setDiary(if (diary.detail == null) null else diary.copy(detail = null))
    }

    private fun setDiary(diary: DiaryState?) {
        mutableState.value = mutableState.value.copy(diary = diary)
    }

    private fun currentDiary(generation: Long): DiaryState? =
        mutableState.value.diary.takeIf { generation == diaryGeneration }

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

    private fun diaryAuthRequired() {
        ++diaryGeneration
        val screen = mutableState.value
        mutableState.value = screen.copy(
            history = screen.history?.copy(status = HistoryStatus.AUTH_REQUIRED),
            diary = null,
        )
    }

    private fun perform(operation: suspend () -> HistoryState) {
        val previous = mutableState.value
        if (previous.busy) return
        // Clear diary UI before a session operation can wait behind an in-flight read.
        ++diaryGeneration
        mutableState.value = previous.copy(busy = true, diary = null)
        viewModelScope.launch {
            mutableState.value = HistoryScreenState(operation(), busy = false)
        }
    }

    private companion object {
        const val diaryPageSize = 2
    }
}
