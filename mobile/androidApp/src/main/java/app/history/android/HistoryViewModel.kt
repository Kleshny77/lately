package app.history.android

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import app.history.core.DiaryDayEntry
import app.history.core.DiaryDayListItem
import app.history.core.DiaryDayResult
import app.history.core.DiaryDaysResult
import app.history.core.HistoryClient
import app.history.core.HistoryState
import app.history.core.HistoryStatus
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
)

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
        if (!detail.entries.canLoad) return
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
            setDiary(current.copy(detail = updated))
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
