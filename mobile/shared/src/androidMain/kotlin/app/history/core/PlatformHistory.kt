package app.history.core

import android.util.Log
import io.ktor.client.HttpClient
import io.ktor.client.engine.okhttp.OkHttp
import io.ktor.client.plugins.HttpResponseValidator
import io.ktor.http.encodedPath
import okhttp3.RequestBody
import okio.BufferedSink

class PlatformHistory {
    fun create(databasePath: String, vault: SessionVault, allowLocalHttp: Boolean): HistoryClient {
        val http = HttpClient(OkHttp) {
            configureHistoryHttp()
            if (allowLocalHttp) {
                HttpResponseValidator {
                    handleResponseExceptionWithRequest { cause, request ->
                        if (isHabitGoalWrite(request.method.value, request.url.encodedPath)) {
                            val failureTypes = generateSequence(cause) { it.cause }
                                .take(8).joinToString(" <- ") { it.javaClass.name }
                            Log.d("LatelyHabitGoal", failureTypes)
                        }
                    }
                }
            }
            engine {
                config {
                    followRedirects(false)
                    followSslRedirects(false)
                    addInterceptor { chain ->
                        val request = chain.request()
                        val body = request.body
                        if (body != null && isHabitGoalWrite(request.method, request.url.encodedPath)) {
                            chain.proceed(request.newBuilder().put(OneShotHabitGoalBody(body)).build())
                        } else {
                            chain.proceed(request)
                        }
                    }
                }
            }
        }
        return historyClient(http, databasePath, vault, allowLocalHttp, streamHabitGoalBody = false)
    }
}

private class OneShotHabitGoalBody(private val body: RequestBody) : RequestBody() {
    override fun contentType() = body.contentType()
    override fun contentLength() = body.contentLength()
    override fun writeTo(sink: BufferedSink) = body.writeTo(sink)

    // A replay could replace a goal saved later for the same date.
    override fun isOneShot() = true
}
