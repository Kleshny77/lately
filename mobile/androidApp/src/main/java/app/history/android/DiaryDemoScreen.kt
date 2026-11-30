package app.history.android

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.ListItem
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.key
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalFocusManager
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
        DiaryEntries(modifier, detail, presenter)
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
private fun DiaryEntries(modifier: Modifier, detail: DiaryDetailState, presenter: HistoryViewModel) {
    val visibleEntries = detail.visibleEntries
    LazyColumn(modifier.testTag("diary_detail")) {
        item {
            Row(Modifier.padding(horizontal = 16.dp), verticalAlignment = Alignment.CenterVertically) {
                Column(Modifier.weight(1f)) {
                    detail.title?.let { title ->
                        Text(
                            title,
                            Modifier.testTag("diary_detail_title"),
                            style = MaterialTheme.typography.titleMedium,
                        )
                    }
                }
                if (detail.titleEditor.draft == null) {
                    TextButton(
                        onClick = presenter::editDiaryTitle,
                        enabled = detail.canStartEditor,
                        modifier = Modifier.testTag("diary_title_edit"),
                    ) {
                        Text(stringResource(R.string.diary_title_edit))
                    }
                }
            }
        }
        if (detail.titleEditor.draft != null || detail.titleEditor.feedback != null) {
            item { DiaryTitleEdit(detail, presenter) }
        }
        if (detail.entryEditor.draft != null) {
            item { DiaryEntryEdit(detail, presenter) }
        } else {
            item {
                Column(Modifier.padding(horizontal = 16.dp)) {
                    TextButton(
                        onClick = presenter::addDiaryEntry,
                        enabled = detail.canStartEditor,
                        modifier = Modifier.testTag("diary_entry_add"),
                    ) {
                        Text(stringResource(R.string.diary_entry_add))
                    }
                    if (detail.entryEditor.feedback == DiaryEntryFeedback.SAVED) {
                        Text(stringResource(R.string.diary_entry_saved), Modifier.testTag("diary_entry_saved"))
                    }
                }
            }
        }
        items(visibleEntries, key = { it.id }) { entry ->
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
                DiaryClarificationControls(entry.id, detail, presenter)
            }
            HorizontalDivider()
        }
        item {
            DiaryPagination(
                detail.entries.copy(items = visibleEntries), R.string.diary_more_entries, R.string.diary_no_entries,
                "diary_more_entries", "diary_entries_loading", "diary_no_entries", presenter::loadDiaryEntries,
                enabled = detail.canPageEntries,
            )
        }
    }
}

@Composable
private fun DiaryClarificationControls(entryId: String, detail: DiaryDetailState, presenter: HistoryViewModel) {
    val editor = detail.clarificationEditor
    if (editor != null && editor.entryId == entryId) {
        DiaryClarificationEdit(editor, presenter, idle = !detail.operationInProgress)
    } else {
        val readback = detail.clarificationReadback
        if (readback != null && readback.entryId == entryId) {
            Text(stringResource(R.string.diary_clarification_saved), Modifier.testTag("diary_clarification_saved"))
            when (readback.phase) {
                DiaryClarificationReadPhase.READING ->
                    LinearProgressIndicator(Modifier.fillMaxWidth().testTag("diary_clarification_reading"))
                DiaryClarificationReadPhase.FAILED -> {
                    Text(
                        stringResource(R.string.diary_clarification_refresh_failed),
                        Modifier.testTag("diary_clarification_refresh_failed"),
                    )
                    TextButton(
                        onClick = { presenter.rereadDiaryClarification(entryId) },
                        enabled = !detail.operationInProgress,
                        modifier = Modifier.testTag("diary_clarification_reload"),
                    ) {
                        Text(stringResource(R.string.diary_clarification_reload))
                    }
                }
                DiaryClarificationReadPhase.LOADED -> Unit
            }
        }
        TextButton(
            onClick = { presenter.addDiaryClarification(entryId) },
            enabled = detail.canStartEditor,
            modifier = Modifier.testTag("diary_clarification_add_$entryId"),
        ) {
            Text(stringResource(R.string.diary_clarification_add))
        }
    }
}

@Composable
private fun DiaryClarificationEdit(editor: DiaryClarificationEditor, presenter: HistoryViewModel, idle: Boolean) {
    val focus = LocalFocusManager.current
    val save = {
        focus.clearFocus()
        presenter.saveDiaryClarification(editor.entryId)
    }
    OutlinedTextField(
        value = editor.draft,
        onValueChange = { presenter.changeDiaryClarification(editor.entryId, it) },
        modifier = Modifier.fillMaxWidth().testTag("diary_clarification_field"),
        label = { Text(stringResource(R.string.diary_clarification_label)) },
        enabled = idle && editor.command == null,
        minLines = 2,
        maxLines = 4,
    )
    when {
        editor.saving -> LinearProgressIndicator(Modifier.fillMaxWidth().testTag("diary_clarification_saving"))
        editor.command != null -> {
            Text(
                stringResource(R.string.diary_clarification_unconfirmed),
                Modifier.testTag("diary_clarification_unconfirmed"),
            )
            TextButton(
                onClick = save,
                enabled = idle && editor.canSubmit,
                modifier = Modifier.testTag("diary_clarification_retry"),
            ) {
                Text(stringResource(R.string.diary_clarification_retry))
            }
        }
        else -> {
            editor.error?.let { Text(stringResource(it)) }
            Row {
                TextButton(
                    onClick = save,
                    enabled = idle && editor.canSubmit,
                    modifier = Modifier.testTag("diary_clarification_save"),
                ) {
                    Text(stringResource(R.string.diary_clarification_save))
                }
                TextButton(
                    onClick = { presenter.cancelDiaryClarification(editor.entryId) },
                    enabled = idle,
                ) {
                    Text(stringResource(R.string.diary_entry_cancel))
                }
            }
        }
    }
}

@Composable
private fun DiaryEntryEdit(detail: DiaryDetailState, presenter: HistoryViewModel) {
    val editor = detail.entryEditor
    val draft = editor.draft ?: return
    val focus = LocalFocusManager.current
    val idle = !detail.operationInProgress
    val save = {
        focus.clearFocus()
        presenter.saveDiaryEntry()
    }
    Column(Modifier.padding(horizontal = 16.dp, vertical = 8.dp)) {
        OutlinedTextField(
            value = draft,
            onValueChange = presenter::changeDiaryEntry,
            modifier = Modifier.fillMaxWidth().testTag("diary_entry_field"),
            label = { Text(stringResource(R.string.diary_entry_label)) },
            enabled = idle && editor.command == null,
            minLines = 2,
            maxLines = 4,
        )
        when {
            editor.saving -> LinearProgressIndicator(Modifier.fillMaxWidth().testTag("diary_entry_saving"))
            editor.command != null -> {
                Text(stringResource(R.string.diary_entry_unconfirmed), Modifier.testTag("diary_entry_unconfirmed"))
                TextButton(
                    onClick = save,
                    enabled = idle && editor.canSubmit,
                    modifier = Modifier.testTag("diary_entry_retry"),
                ) {
                    Text(stringResource(R.string.diary_entry_retry))
                }
            }
            else -> {
                editor.feedback?.let { Text(stringResource(it.label)) }
                Row {
                    TextButton(
                        onClick = save,
                        enabled = idle && editor.canSubmit,
                        modifier = Modifier.testTag("diary_entry_save"),
                    ) {
                        Text(stringResource(R.string.diary_entry_save))
                    }
                    TextButton(
                        onClick = presenter::cancelDiaryEntry,
                        enabled = idle,
                    ) {
                        Text(stringResource(R.string.diary_entry_cancel))
                    }
                }
            }
        }
    }
}

@Composable
private fun DiaryTitleEdit(detail: DiaryDetailState, presenter: HistoryViewModel) {
    val editor = detail.titleEditor
    val focus = LocalFocusManager.current
    val idle = !detail.operationInProgress
    Column(Modifier.padding(horizontal = 16.dp, vertical = 8.dp)) {
        editor.draft?.let { draft ->
            OutlinedTextField(
                value = draft,
                onValueChange = presenter::changeDiaryTitle,
                modifier = Modifier.fillMaxWidth().testTag("diary_title_field"),
                label = { Text(stringResource(R.string.diary_title_label)) },
                enabled = idle,
                maxLines = 3,
            )
            TextButton(
                onClick = {
                    focus.clearFocus()
                    presenter.saveDiaryTitle()
                },
                enabled = idle && editor.canSave,
                modifier = Modifier.testTag("diary_title_save"),
            ) {
                Text(stringResource(R.string.diary_title_save))
            }
        }
        when (editor.operation) {
            DiaryTitleOperation.SAVE ->
                LinearProgressIndicator(Modifier.fillMaxWidth().testTag("diary_title_saving"))
            DiaryTitleOperation.REREAD -> LinearProgressIndicator(Modifier.fillMaxWidth())
            null -> Unit
        }
        val feedback = editor.feedback
        if (editor.operation != DiaryTitleOperation.SAVE && feedback != null) {
            val tag = when (feedback) {
                DiaryTitleFeedback.SAVED -> Modifier.testTag("diary_title_saved")
                DiaryTitleFeedback.UNCONFIRMED -> Modifier.testTag("diary_title_unconfirmed")
                else -> Modifier
            }
            Text(stringResource(feedback.label), tag)
            if (feedback == DiaryTitleFeedback.UNCONFIRMED) {
                TextButton(
                    onClick = {
                        focus.clearFocus()
                        presenter.rereadDiaryTitle()
                    },
                    enabled = idle,
                    modifier = Modifier.testTag("diary_title_reload"),
                ) {
                    Text(stringResource(R.string.diary_title_reread))
                }
            }
        }
        when (editor.readback) {
            true -> Text(stringResource(R.string.diary_title_observed), Modifier.testTag("diary_title_observed"))
            false -> Text(stringResource(R.string.diary_title_reread_error))
            null -> Unit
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
    enabled: Boolean = true,
) {
    when {
        page.loading -> LinearProgressIndicator(Modifier.fillMaxWidth().testTag(loadingTag))
        page.error != null -> Column(Modifier.padding(16.dp)) {
            Text(stringResource(page.error))
            TextButton(onClick = onLoad, enabled = enabled) { Text(stringResource(R.string.diary_retry)) }
        }
        page.next != null -> TextButton(
            onClick = onLoad,
            enabled = enabled,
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
