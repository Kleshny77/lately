package app.history.android

import android.os.Build
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.viewModels
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.dynamicDarkColorScheme
import androidx.compose.material3.dynamicLightColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.lifecycle.viewmodel.initializer
import androidx.lifecycle.viewmodel.viewModelFactory
import app.history.core.PlatformHistory
import java.time.LocalDate

private const val habitDemoTodayExtra = "app.history.android.HABIT_DEMO_TODAY"
private const val wellbeingDemoDateExtra = "lately.debug.wellbeing.date"

class MainActivity : ComponentActivity() {
    private val presenter by viewModels<HistoryViewModel> {
        viewModelFactory {
            initializer {
                val fixedHabitToday = debugDate(habitDemoTodayExtra)
                HistoryViewModel(
                    PlatformHistory().create(
                        databasePath = noBackupFilesDir.resolve("meal-history.sqlite").absolutePath,
                        vault = KeystoreSessionVault(applicationContext),
                        allowLocalHttp = BuildConfig.DEBUG,
                    ),
                    habitToday = { fixedHabitToday ?: LocalDate.now() },
                    wellbeingInitialDate = debugDate(wellbeingDemoDateExtra),
                )
            }
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        setContent {
            val dark = isSystemInDarkTheme()
            val colors = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
                if (dark) dynamicDarkColorScheme(this) else dynamicLightColorScheme(this)
            } else {
                if (dark) darkColorScheme() else lightColorScheme()
            }
            MaterialTheme(colorScheme = colors) {
                HistoryScreen(presenter)
            }
        }
    }

    private fun debugDate(extra: String): LocalDate? {
        if (!BuildConfig.DEBUG) return null
        val raw = intent.getStringExtra(extra) ?: return null
        if (raw.length != 10) return null
        return runCatching { LocalDate.parse(raw) }.getOrNull()?.takeIf { it.year in 1..9999 && it.toString() == raw }
    }
}
