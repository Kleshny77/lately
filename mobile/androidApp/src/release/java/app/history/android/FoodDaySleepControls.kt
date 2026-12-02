package app.history.android

import androidx.compose.runtime.Composable
import app.history.core.FoodDayContext

@Composable
internal fun FoodDaySleepControls(
    day: FoodDayDemoState,
    saveSettings: (FoodDayContext, String, String?) -> Unit,
    saveBoundary: (FoodDayContext, String?) -> Unit,
) = Unit
