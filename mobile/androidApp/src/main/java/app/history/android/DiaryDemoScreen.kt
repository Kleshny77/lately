package app.history.android

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.ListItem
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.key
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import app.history.core.DiaryDayListItem

@Composable
internal fun DiaryDemoScreen(modifier: Modifier, diary: DiaryState, presenter: HistoryViewModel) {
    val detail = diary.detail
    if (detail == null) {
        DiaryDays(modifier, diary.days, presenter::openDiaryDay, presenter::loadDiaryDays)
    } else {
        DiaryEntries(modifier, detail, presenter::loadDiaryEntries)
    }
}

@Composable
private fun DiaryDays(
    modifier: Modifier,
    page: DiaryPage<DiaryDayListItem>,
    onOpen: (String) -> Unit,
    onLoad: () -> Unit,
) {
    LazyColumn(modifier.testTag("diary_list")) {
        items(page.items, key = { it.date }) { day ->
            val title = day.title
            val supportingContent: (@Composable () -> Unit)? = if (title == null) {
                null
            } else {
                { Text(title) }
            }
            ListItem(
                modifier = Modifier
                    .testTag("diary_day_${day.date}")
                    .clickable(enabled = !page.loading) { onOpen(day.date) },
                headlineContent = { Text(day.date) },
                supportingContent = supportingContent,
            )
            HorizontalDivider()
        }
        item {
            DiaryPagination(
                page, R.string.diary_more_days, R.string.diary_empty,
                "diary_more_days", "diary_loading", "diary_empty", onLoad,
            )
        }
    }
}

@Composable
private fun DiaryEntries(modifier: Modifier, detail: DiaryDetailState, onLoad: () -> Unit) {
    LazyColumn(modifier.testTag("diary_detail")) {
        detail.title?.let { title ->
            item {
                Text(
                    title,
                    Modifier.padding(16.dp).testTag("diary_detail_title"),
                    style = MaterialTheme.typography.titleMedium,
                )
            }
        }
        items(detail.entries.items, key = { it.id }) { entry ->
            Column(Modifier.padding(16.dp)) {
                Text(entry.transcript, Modifier.testTag("diary_transcript_${entry.id}"))
                if (entry.events.isNotEmpty()) {
                    Text(
                        stringResource(R.string.diary_confirmed_events),
                        Modifier.padding(top = 8.dp),
                        style = MaterialTheme.typography.labelLarge,
                    )
                    entry.events.forEachIndexed { index, event ->
                        key(index) {
                            Text(event, Modifier.testTag("diary_event_${entry.id}_$index"))
                        }
                    }
                }
            }
            HorizontalDivider()
        }
        item {
            DiaryPagination(
                detail.entries, R.string.diary_more_entries, R.string.diary_no_entries,
                "diary_more_entries", "diary_entries_loading", "diary_no_entries", onLoad,
            )
        }
    }
}

@Composable
private fun DiaryPagination(
    page: DiaryPage<*>,
    more: Int,
    empty: Int,
    moreTag: String,
    loadingTag: String,
    emptyTag: String,
    onLoad: () -> Unit,
) {
    when {
        page.loading -> LinearProgressIndicator(Modifier.fillMaxWidth().testTag(loadingTag))
        page.error != null -> Column(Modifier.padding(16.dp)) {
            Text(stringResource(page.error))
            TextButton(onClick = onLoad) { Text(stringResource(R.string.diary_retry)) }
        }
        page.next != null -> TextButton(
            onClick = onLoad,
            modifier = Modifier.fillMaxWidth().testTag(moreTag),
        ) {
            Text(stringResource(more))
        }
        page.loaded && page.items.isEmpty() -> Text(
            stringResource(empty),
            Modifier.padding(16.dp).testTag(emptyTag),
        )
    }
}
