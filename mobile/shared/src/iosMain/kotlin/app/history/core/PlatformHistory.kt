package app.history.core

import io.ktor.client.HttpClient
import io.ktor.client.engine.darwin.Darwin
import kotlin.experimental.ExperimentalNativeApi
import kotlin.native.Platform
import platform.Foundation.NSBundle
import platform.Foundation.NSURLAuthenticationChallenge
import platform.Foundation.NSURLCredential
import platform.Foundation.NSURLSessionAuthChallengeCancelAuthenticationChallenge
import platform.Foundation.NSURLSessionAuthChallengeUseCredential

class PlatformHistory {
    fun create(databasePath: String, vault: SessionVault, allowLocalHttp: Boolean): HistoryClient {
        val http = HttpClient(Darwin) { configureHistoryHttp() }
        return historyClient(http, databasePath, vault, allowLocalHttp)
    }

    @OptIn(ExperimentalNativeApi::class)
    fun createDeviceDemo(
        databasePath: String,
        vault: SessionVault,
        serverCredential: (NSURLAuthenticationChallenge) -> NSURLCredential?,
    ): HistoryClient? {
        if (!Platform.isDebugBinary || NSBundle.mainBundle.bundleIdentifier != "personal.lately.ios.demo") {
            return null
        }
        val http = HttpClient(Darwin) {
            configureHistoryHttp()
            engine {
                handleChallenge { _, _, challenge, complete ->
                    val credential = serverCredential(challenge)
                    val disposition = if (credential == null) {
                        NSURLSessionAuthChallengeCancelAuthenticationChallenge
                    } else {
                        NSURLSessionAuthChallengeUseCredential
                    }
                    complete(disposition, credential)
                }
            }
        }
        return historyClient(http, databasePath, vault, allowLocalHttp = false)
    }
}
