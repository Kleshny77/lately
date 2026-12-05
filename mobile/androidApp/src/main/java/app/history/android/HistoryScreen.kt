package app.history.android

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.ListItem
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.ExperimentalComposeUiApi
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.testTagsAsResourceId
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import app.history.core.HistoryStatus
import app.history.core.MealEntry
import java.math.BigDecimal
import java.text.NumberFormat
import java.time.LocalDate
import java.time.format.DateTimeFormatter
import java.time.format.FormatStyle

@OptIn(ExperimentalMaterial3Api::class, ExperimentalComposeUiApi::class)
@Composable
internal fun HistoryScreen(presenter: HistoryViewModel) {
    val screen by presenter.state.collectAsStateWithLifecycle()
    val history = screen.history
    val diary = if (BuildConfig.DEBUG) screen.diary else null
    val habits = if (BuildConfig.DEBUG) screen.habits else null
    val wellbeing = if (BuildConfig.DEBUG) screen.wellbeing else null
    val weightOpen = BuildConfig.DEBUG && screen.weightOpen
    val accountWeight = if (BuildConfig.DEBUG) screen.accountWeight else null
    val mainSleepOpen = BuildConfig.DEBUG && screen.mainSleepOpen
    val detailHabit = habits?.detailHabit
    val meals = history?.meals.orEmpty()
    var selectedId by rememberSaveable { mutableStateOf<String?>(null) }
    var renewing by rememberSaveable { mutableStateOf(false) }

    LaunchedEffect(history?.status, screen.busy) {
        if (history?.status == HistoryStatus.READY && !screen.busy) renewing = false
    }
    val selected = meals.firstOrNull { it.id == selectedId }
    val showingHistory = history?.signedIn == true && !renewing
    val demoOpen = diary != null || habits != null || wellbeing != null || weightOpen ||
        accountWeight != null || mainSleepOpen
    val canGoBack = demoOpen || selected != null || renewing
    val backEnabled = demoOpen || selected != null || (renewing && !screen.busy)
    val back = {
        when {
            diary != null -> presenter.backFromDiary()
            habits != null -> presenter.backFromHabits()
            wellbeing != null -> presenter.backFromWellbeing()
            weightOpen -> presenter.backFromWeight()
            accountWeight != null -> presenter.backFromAccountWeight()
            mainSleepOpen -> presenter.backFromMainSleep()
            else -> {
                selectedId = null
                if (renewing) {
                    renewing = false
                    presenter.showCached()
                }
            }
        }
    }
    BackHandler(enabled = backEnabled, onBack = back)

    Scaffold(
        modifier = Modifier.semantics { testTagsAsResourceId = true },
        topBar = {
            TopAppBar(
                title = {
                    val title = when {
                        diary?.detail != null -> diary.detail.date
                        diary != null -> stringResource(R.string.diary_title)
                        detailHabit != null -> detailHabit.name
                        habits != null -> stringResource(R.string.habit_title)
                        wellbeing != null -> stringResource(R.string.wellbeing_title)
                        weightOpen -> stringResource(R.string.weight_title)
                        accountWeight != null -> stringResource(R.string.account_weight_title)
                        mainSleepOpen -> stringResource(R.string.main_sleep_title)
                        selected != null && showingHistory -> stringResource(R.string.meal_title)
                        showingHistory -> stringResource(R.string.history_title)
                        else -> stringResource(R.string.sign_in_title)
                    }
                    Text(title, modifier = if (diary?.detail != null) Modifier.testTag("diary_detail_date") else Modifier)
                },
                navigationIcon = {
                    if (canGoBack) {
                        TextButton(
                            onClick = back,
                            enabled = backEnabled,
                            modifier = when {
                                diary != null -> Modifier.testTag("diary_back")
                                habits != null -> Modifier.testTag("habit_back")
                                wellbeing != null -> Modifier.testTag("wellbeing_back")
                                weightOpen -> Modifier.testTag("weight_back")
                                accountWeight != null -> Modifier.testTag("account_weight_back")
                                else -> Modifier
                            },
                        ) {
                            Text(stringResource(R.string.back))
                        }
                    }
                },
                actions = {
                    if (diary != null) {
                        TextButton(onClick = presenter::signOut, modifier = Modifier.testTag("diary_sign_out")) {
                            Text(stringResource(R.string.sign_out))
                        }
                    } else if (habits != null) {
                        TextButton(onClick = presenter::signOut, modifier = Modifier.testTag("habit_sign_out")) {
                            Text(stringResource(R.string.sign_out))
                        }
                    } else if (wellbeing != null) {
                        TextButton(onClick = presenter::signOut, modifier = Modifier.testTag("wellbeing_sign_out")) {
                            Text(stringResource(R.string.sign_out))
                        }
                    } else if (weightOpen) {
                        TextButton(onClick = presenter::signOut, modifier = Modifier.testTag("weight_sign_out")) {
                            Text(stringResource(R.string.sign_out))
                        }
                    } else if (accountWeight != null) {
                        TextButton(
                            onClick = presenter::signOut,
                            modifier = Modifier.testTag("account_weight_sign_out"),
                        ) {
                            Text(stringResource(R.string.sign_out))
                        }
                    } else if (showingHistory && selected == null) {
                        if (BuildConfig.DEBUG && history?.status != HistoryStatus.AUTH_REQUIRED) {
                            TextButton(
                                onClick = presenter::openDiary,
                                enabled = !screen.busy,
                                modifier = Modifier.testTag("diary_open"),
                            ) {
                                Text(stringResource(R.string.diary_title))
                            }
                        }
                        TextButton(onClick = presenter::refresh, enabled = !screen.busy) {
                            Text(stringResource(R.string.refresh))
                        }
                        TextButton(
                            onClick = presenter::signOut,
                            enabled = !screen.busy,
                            modifier = Modifier.testTag("sign_out"),
                        ) {
                            Text(stringResource(R.string.sign_out))
                        }
                    }
                },
            )
        },
    ) { insets ->
        val content = Modifier.fillMaxSize().padding(insets)
        when {
            history == null -> Box(content, contentAlignment = Alignment.Center) {
                CircularProgressIndicator(Modifier.size(28.dp))
            }
            !showingHistory -> SignInForm(content, history.status, screen.busy, presenter::signIn)
            diary != null -> DiaryDemoScreen(content, diary, presenter)
            habits != null -> HabitDemoScreen(content, habits, presenter)
            wellbeing != null -> WellbeingDemoScreen(content, wellbeing, presenter)
            weightOpen -> WeightDemoScreen(content)
            accountWeight != null -> AccountWeightDemoScreen(content, accountWeight, presenter::retryAccountWeight)
            mainSleepOpen -> MainSleepDemoScreen(content, presenter.mainSleepClient, presenter::mainSleepAuthRequired)
            selected != null -> MealDetails(content, selected)
            else -> HistoryList(
                modifier = content,
                meals = meals,
                status = history.status,
                busy = screen.busy,
                onSelect = { selectedId = it },
                onRenew = { renewing = true },
                onOpenHabits = if (BuildConfig.DEBUG && history.status != HistoryStatus.AUTH_REQUIRED) {
                    presenter::openHabits
                } else {
                    null
                },
                onOpenWellbeing = if (BuildConfig.DEBUG && history.status != HistoryStatus.AUTH_REQUIRED) {
                    presenter::openWellbeing
                } else {
                    null
                },
                onOpenWeight = if (BuildConfig.DEBUG && history.status != HistoryStatus.AUTH_REQUIRED) {
                    presenter::openWeight
                } else {
                    null
                },
                onOpenAccountWeight = if (BuildConfig.DEBUG && history.status != HistoryStatus.AUTH_REQUIRED) {
                    presenter::openAccountWeight
                } else {
                    null
                },
                onOpenMainSleep = if (BuildConfig.DEBUG && history.status != HistoryStatus.AUTH_REQUIRED) {
                    presenter::openMainSleep
                } else {
                    null
                },
            )
        }
    }
}

@Composable
private fun SignInForm(
    modifier: Modifier,
    status: HistoryStatus,
    busy: Boolean,
    onSignIn: (String, String) -> Unit,
) {
    var address by remember { mutableStateOf(if (BuildConfig.DEBUG) "http://10.0.2.2:18740" else "") }
    var credential by remember { mutableStateOf("") }
    val focus = LocalFocusManager.current
    val canSubmit = !busy && address.isNotBlank() && credential.isNotBlank()
    val submit = {
        if (canSubmit) {
            val submitted = credential.trim()
            credential = ""
            focus.clearFocus()
            onSignIn(address.trim(), submitted)
        }
    }

    Column(
        modifier.imePadding().verticalScroll(rememberScrollState()).padding(24.dp),
        verticalArrangement = Arrangement.spacedBy(14.dp),
    ) {
        OutlinedTextField(
            value = address,
            onValueChange = { address = it },
            modifier = Modifier.fillMaxWidth().testTag("server_address"),
            label = { Text(stringResource(R.string.server_address)) },
            singleLine = true,
            enabled = !busy,
            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri, imeAction = ImeAction.Next),
        )
        OutlinedTextField(
            value = credential,
            onValueChange = { credential = it },
            modifier = Modifier.fillMaxWidth().testTag("credential"),
            label = {
                Text(stringResource(if (BuildConfig.DEBUG) R.string.development_credential else R.string.credential))
            },
            singleLine = true,
            enabled = !busy,
            visualTransformation = PasswordVisualTransformation(),
            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Password, imeAction = ImeAction.Done),
            keyboardActions = KeyboardActions(onDone = { submit() }),
        )
        val message = when (status) {
            HistoryStatus.AUTH_REQUIRED -> R.string.credential_invalid
            HistoryStatus.OFFLINE -> R.string.sign_in_offline
            HistoryStatus.ERROR -> R.string.sign_in_error
            else -> null
        }
        if (message != null && !busy) {
            Text(
                stringResource(message),
                modifier = Modifier.testTag("sign_in_message"),
                color = MaterialTheme.colorScheme.error,
            )
        }
        Button(onClick = submit, enabled = canSubmit, modifier = Modifier.testTag("sign_in")) {
            Text(stringResource(R.string.sign_in))
        }
        if (busy) {
            LinearProgressIndicator(Modifier.fillMaxWidth())
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun HistoryList(
    modifier: Modifier,
    meals: List<MealEntry>,
    status: HistoryStatus,
    busy: Boolean,
    onSelect: (String) -> Unit,
    onRenew: () -> Unit,
    onOpenHabits: (() -> Unit)?,
    onOpenWellbeing: (() -> Unit)?,
    onOpenWeight: (() -> Unit)?,
    onOpenAccountWeight: (() -> Unit)?,
    onOpenMainSleep: (() -> Unit)?,
) {
    Column(modifier) {
        if (busy) {
            LinearProgressIndicator(Modifier.fillMaxWidth())
        }
        val message = when (status) {
            HistoryStatus.OFFLINE -> if (meals.isEmpty()) R.string.offline_empty else R.string.offline_history
            HistoryStatus.AUTH_REQUIRED -> R.string.session_invalid
            HistoryStatus.ERROR -> R.string.history_error
            else -> null
        }
        if (message != null) {
            Surface(color = MaterialTheme.colorScheme.surfaceContainer) {
                Row(
                    Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 10.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        stringResource(message),
                        modifier = Modifier.weight(1f).testTag("history_status"),
                        style = MaterialTheme.typography.bodyMedium,
                    )
                    if (status == HistoryStatus.AUTH_REQUIRED) {
                        TextButton(onClick = onRenew, enabled = !busy) {
                            Text(stringResource(R.string.sign_in))
                        }
                    }
                }
            }
        }
        if (onOpenHabits != null || onOpenWellbeing != null || onOpenWeight != null ||
            onOpenAccountWeight != null || onOpenMainSleep != null
        ) {
            FlowRow(Modifier.padding(horizontal = 16.dp)) {
                if (onOpenHabits != null) {
                    TextButton(onClick = onOpenHabits, enabled = !busy, modifier = Modifier.testTag("habit_open")) {
                        Text(stringResource(R.string.habit_title))
                    }
                }
                if (onOpenWellbeing != null) {
                    TextButton(
                        onClick = onOpenWellbeing,
                        enabled = !busy,
                        modifier = Modifier.testTag("wellbeing_open"),
                    ) {
                        Text(stringResource(R.string.wellbeing_title))
                    }
                }
                if (onOpenWeight != null) {
                    TextButton(onClick = onOpenWeight, enabled = !busy, modifier = Modifier.testTag("weight_open")) {
                        Text(stringResource(R.string.weight_title))
                    }
                }
                if (onOpenAccountWeight != null) {
                    TextButton(
                        onClick = onOpenAccountWeight,
                        enabled = !busy,
                        modifier = Modifier.testTag("account_weight_open"),
                    ) {
                        Text(stringResource(R.string.account_weight_title))
                    }
                }
                if (onOpenMainSleep != null) {
                    TextButton(onClick = onOpenMainSleep, enabled = !busy, modifier = Modifier.testTag("main_sleep_open")) {
                        Text(stringResource(R.string.main_sleep_title))
                    }
                }
            }
        }
        if (meals.isEmpty() && !busy && message == null) {
            Text(stringResource(R.string.no_history), Modifier.padding(24.dp))
        }
        LazyColumn {
            items(meals, key = { it.id }) { meal ->
                ListItem(
                    modifier = Modifier.testTag("meal_${meal.id}_v${meal.revision}").clickable { onSelect(meal.id) },
                    headlineContent = { Text(meal.name) },
                    supportingContent = { Text(displayDate(meal.date)) },
                    trailingContent = { Text(displayPortion(meal.grams)) },
                )
                HorizontalDivider()
            }
        }
    }
}

@Composable
private fun MealDetails(modifier: Modifier, meal: MealEntry) {
    Column(
        modifier.verticalScroll(rememberScrollState()).padding(24.dp),
        verticalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        Text(
            meal.name,
            modifier = Modifier.testTag("detail_${meal.id}_v${meal.revision}"),
            style = MaterialTheme.typography.headlineSmall,
        )
        Text(displayDate(meal.date), color = MaterialTheme.colorScheme.onSurfaceVariant)
        DetailValue(
            stringResource(R.string.portion_label),
            displayPortion(meal.grams),
            valueModifier = Modifier.testTag("meal_portion"),
        )
        DetailValue(
            stringResource(R.string.protein_label),
            meal.proteinMg?.let { stringResource(R.string.grams_value, displayNumber(it, scale = 3)) }
                ?: stringResource(R.string.protein_unknown),
        )
    }
}

@Composable
private fun DetailValue(label: String, value: String, valueModifier: Modifier = Modifier) {
    Column(Modifier.padding(top = 10.dp), verticalArrangement = Arrangement.spacedBy(2.dp)) {
        Text(label, style = MaterialTheme.typography.labelLarge, color = MaterialTheme.colorScheme.onSurfaceVariant)
        Text(value, modifier = valueModifier, style = MaterialTheme.typography.bodyLarge)
    }
}

@Composable
private fun displayPortion(grams: Int?): String =
    if (grams == null) stringResource(R.string.portion_unknown)
    else stringResource(R.string.grams_value, displayNumber(grams))

@Composable
private fun displayDate(date: String): String {
    val locale = LocalConfiguration.current.locales[0]
    return remember(date, locale) {
        runCatching { LocalDate.parse(date).format(DateTimeFormatter.ofLocalizedDate(FormatStyle.LONG).withLocale(locale)) }
            .getOrDefault(date)
    }
}

@Composable
private fun displayNumber(value: Int, scale: Int = 0): String {
    val locale = LocalConfiguration.current.locales[0]
    return remember(value, scale, locale) {
        NumberFormat.getNumberInstance(locale).apply { maximumFractionDigits = scale }
            .format(BigDecimal.valueOf(value.toLong(), scale))
    }
}
