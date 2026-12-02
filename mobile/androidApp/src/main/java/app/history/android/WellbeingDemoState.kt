package app.history.android

import app.history.core.WellbeingEntry
import app.history.core.WellbeingEntryCommand
import java.time.LocalDate

internal data class WellbeingDemoState(
    val date: LocalDate,
    val entries: List<WellbeingEntry> = emptyList(),
    val confirmed: List<WellbeingEntry> = emptyList(),
    val nextAfter: String? = null,
    val loaded: Boolean = false,
    val loading: Boolean = false,
    val readError: Int? = null,
    val mood: Int? = null,
    val energy: Int? = null,
    val phase: WellbeingSavePhase = WellbeingSavePhase.Editing,
    val feedback: Int? = null,
) {
    val canEdit: Boolean get() = phase == WellbeingSavePhase.Editing
    val saving: Boolean get() = phase == WellbeingSavePhase.Preparing || phase is WellbeingSavePhase.Sending
    val canSave: Boolean get() = canEdit && !loading && (mood != null || energy != null)
    val visibleEntries: List<WellbeingEntry> get() = entries + confirmed

    fun afterClosing(): WellbeingDemoState = when (val current = phase) {
        is WellbeingSavePhase.Unconfirmed ->
            WellbeingDemoState(date, mood = mood, energy = energy, phase = current)
        is WellbeingSavePhase.Sending ->
            WellbeingDemoState(date, mood = mood, energy = energy, phase = WellbeingSavePhase.Unconfirmed(current.command))
        else -> WellbeingDemoState(date)
    }
}

internal sealed interface WellbeingSavePhase {
    data object Editing : WellbeingSavePhase
    data object Preparing : WellbeingSavePhase
    data class Sending(val command: WellbeingEntryCommand) : WellbeingSavePhase
    data class Unconfirmed(val command: WellbeingEntryCommand) : WellbeingSavePhase
}
