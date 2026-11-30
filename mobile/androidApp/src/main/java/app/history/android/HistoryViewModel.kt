package app.history.android

import android.icu.lang.UCharacter
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import app.history.core.DiaryDayEntry
import app.history.core.DiaryDayListItem
import app.history.core.DiaryDayResult
import app.history.core.DiaryDaysResult
import app.history.core.DiaryDayTitlePreparationResult
import app.history.core.DiaryDayTitleWriteResult
import app.history.core.HistoryClient
import app.history.core.HistoryState
import app.history.core.HistoryStatus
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
)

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
        if (!detail.entries.canLoad || detail.titleEditor.operation != null) return
        val generation = ++diaryGeneration
        setDiary(diary.copy(detail = detail.copy(entries = detail.entries.copy(loading = true, error = null))))
        viewModelScope.launch {
            val result = client.diaryDay(date = detail.date, after = detail.entries.next, limit = diaryPageSize)
            ensureActive()
            val current = currentDiary(generation) ?: return@launch
            val currentDetail = current.detail ?: return@launch
            val entries = currentDetail.entries.copy(loading = false)
            val updated = when (result) {
                is DiaryDayResult.Loaded -> currentDetail.copy(
                    title = result.page.title,
                    entries = entries.copy(
                        items = entries.items + result.page.entries,
                        next = result.page.nextAfter,
                        loaded = true,
                    ),
                )
                DiaryDayResult.AuthRequired -> {
                    diaryAuthRequired()
                    return@launch
                }
                DiaryDayResult.Offline -> currentDetail.copy(entries = entries.copy(error = R.string.diary_offline))
                else -> currentDetail.copy(entries = entries.copy(error = R.string.diary_entries_error))
            }
            if (result is DiaryDayResult.Loaded) {
                replaceDiaryTitle(current, updated, updated.title)
            } else {
                setDiary(current.copy(detail = updated))
            }
        }
    }

    fun editDiaryTitle() {
        val diary = mutableState.value.diary ?: return
        val detail = diary.detail ?: return
        if (!detail.entries.loaded || detail.entries.loading ||
            detail.titleEditor.draft != null || detail.titleEditor.operation != null
        ) return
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
        if (detail.entries.loading || !editor.canSave) return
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
        if (detail.entries.loading || editor.operation != null || editor.feedback != DiaryTitleFeedback.UNCONFIRMED) {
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
