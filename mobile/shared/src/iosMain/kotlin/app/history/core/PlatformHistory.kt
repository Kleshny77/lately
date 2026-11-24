package app.history.core

import io.ktor.client.HttpClient
import io.ktor.client.engine.darwin.Darwin

class PlatformHistory {
    fun create(databasePath: String, vault: SessionVault, allowLocalHttp: Boolean): HistoryClient {
        val http = HttpClient(Darwin) { configureHistoryHttp() }
        return historyClient(http, databasePath, vault, allowLocalHttp)
    }
}
