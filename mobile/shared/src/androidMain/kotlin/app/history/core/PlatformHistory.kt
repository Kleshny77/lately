package app.history.core

import io.ktor.client.HttpClient
import io.ktor.client.engine.okhttp.OkHttp

class PlatformHistory {
    fun create(databasePath: String, vault: SessionVault, allowLocalHttp: Boolean): HistoryClient {
        val http = HttpClient(OkHttp) {
            configureHistoryHttp()
            engine {
                config {
                    followRedirects(false)
                    followSslRedirects(false)
                }
            }
        }
        return historyClient(http, databasePath, vault, allowLocalHttp)
    }
}
