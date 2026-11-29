package app.history.android

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import app.history.core.HistoryClient
import app.history.core.HistoryState
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch

internal data class HistoryScreenState(
    val history: HistoryState? = null,
    val busy: Boolean = true,
)

internal class HistoryViewModel(private val client: HistoryClient) : ViewModel() {
    private val mutableState = MutableStateFlow(HistoryScreenState())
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

    private fun perform(operation: suspend () -> HistoryState) {
        val previous = mutableState.value
        if (previous.busy) return
        mutableState.value = previous.copy(busy = true)
        viewModelScope.launch {
            mutableState.value = HistoryScreenState(operation(), busy = false)
        }
    }
}
