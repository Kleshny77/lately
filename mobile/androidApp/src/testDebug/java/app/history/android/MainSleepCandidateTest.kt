package app.history.android

import androidx.health.connect.client.records.SleepSessionRecord
import androidx.health.connect.client.records.metadata.Metadata
import java.time.Duration
import java.time.Instant
import java.time.LocalDate
import java.time.LocalDateTime
import java.time.ZoneId
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class MainSleepCandidateTest {
    private val zone = ZoneId.of("Europe/Moscow")
    private val window = MainSleepWindow(LocalDate.parse("2026-11-24"), zone)
    private val noon = moment("2026-11-24T12:00")

    @Test
    fun keepsAsleepBoundariesInsteadOfTimeInBed() {
        val firstAsleep = "2026-11-23T23:00"
        val lastAsleepEnd = "2026-11-24T06:30"
        val session = record(
            "2026-11-23T22:15",
            "2026-11-24T08:00",
            listOf(
                stage("2026-11-23T22:15", firstAsleep, SleepSessionRecord.STAGE_TYPE_AWAKE_IN_BED),
                stage(firstAsleep, "2026-11-24T02:00", SleepSessionRecord.STAGE_TYPE_LIGHT),
                stage("2026-11-24T02:00", "2026-11-24T02:10", SleepSessionRecord.STAGE_TYPE_OUT_OF_BED),
                stage("2026-11-24T02:10", lastAsleepEnd, SleepSessionRecord.STAGE_TYPE_REM),
                stage(lastAsleepEnd, "2026-11-24T08:00", SleepSessionRecord.STAGE_TYPE_AWAKE),
            ),
        )
        val candidate = (session.assessMainSleep(window, noon) as MainSleepRecordResult.Candidate).night
        assertEquals(moment(firstAsleep), candidate.startsAt)
        assertEquals(moment(lastAsleepEnd), candidate.wakesAt)
    }

    @Test
    fun acceptsAnExplicitCompletedSessionWithoutStages() {
        val session = record("2026-11-23T23:30", "2026-11-24T07:00")
        val candidate = (session.assessMainSleep(window, noon) as MainSleepRecordResult.Candidate).night
        assertEquals(session.startTime, candidate.startsAt)
        assertEquals(session.endTime, candidate.wakesAt)
    }

    @Test
    fun rejectsDaytimeUnfinishedAndAwakeOnlySessions() {
        val daytime = record(
            "2026-11-23T14:00",
            "2026-11-23T19:00",
            listOf(stage("2026-11-23T15:00", "2026-11-23T16:00", SleepSessionRecord.STAGE_TYPE_LIGHT)),
        )
        val unfinished = record("2026-11-23T23:00", "2026-11-24T08:00")
        val awakeOnly = record(
            "2026-11-23T23:00",
            "2026-11-24T07:00",
            listOf(stage("2026-11-23T23:00", "2026-11-24T07:00", SleepSessionRecord.STAGE_TYPE_AWAKE)),
        )
        assertEquals(MainSleepRecordResult.Ignored, daytime.assessMainSleep(window, noon))
        assertEquals(MainSleepRecordResult.Ignored, unfinished.assessMainSleep(window, moment("2026-11-24T07:00")))
        assertTrue(unfinished.assessMainSleep(window, noon) is MainSleepRecordResult.Candidate)
        assertEquals(MainSleepRecordResult.Ignored, awakeOnly.assessMainSleep(window, noon))
    }

    @Test
    fun refusesSparseAndUnknownStagesInANightSession() {
        val sparse = record(
            "2026-11-23T23:00",
            "2026-11-24T07:00",
            listOf(stage("2026-11-24T03:00", "2026-11-24T04:00", SleepSessionRecord.STAGE_TYPE_LIGHT)),
        )
        val unknown = record(
            "2026-11-23T23:00",
            "2026-11-24T07:00",
            listOf(
                stage("2026-11-23T23:00", "2026-11-24T03:00", SleepSessionRecord.STAGE_TYPE_LIGHT),
                stage("2026-11-24T03:00", "2026-11-24T04:00", SleepSessionRecord.STAGE_TYPE_UNKNOWN),
                stage("2026-11-24T04:00", "2026-11-24T07:00", SleepSessionRecord.STAGE_TYPE_REM),
            ),
        )
        assertEquals(MainSleepRecordResult.IncompleteHistory, sparse.assessMainSleep(window, noon))
        assertEquals(MainSleepRecordResult.IncompleteHistory, unknown.assessMainSleep(window, noon))
    }

    @Test
    fun excludesReadBoundaryAndHistoryBeyondThirtyDays() {
        val touchesBoundary = record("2026-11-23T23:00", "2026-11-24T12:00")
        assertTrue(window.crossesReadBoundary(touchesBoundary))
        assertEquals(MainSleepRecordResult.IncompleteHistory, touchesBoundary.assessMainSleep(window, noon))
        val limit = window.start.plus(Duration.ofDays(30))
        assertTrue(window.withinDefaultHistory(limit))
        assertFalse(window.withinDefaultHistory(limit.plusMillis(1)))
    }

    private fun moment(value: String): Instant = LocalDateTime.parse(value).atZone(zone).toInstant()

    private fun record(
        from: String,
        until: String,
        stages: List<SleepSessionRecord.Stage> = emptyList(),
    ): SleepSessionRecord = SleepSessionRecord(
        startTime = moment(from),
        startZoneOffset = null,
        endTime = moment(until),
        endZoneOffset = null,
        metadata = Metadata.manualEntry(),
        stages = stages,
    )

    private fun stage(from: String, until: String, kind: Int): SleepSessionRecord.Stage =
        SleepSessionRecord.Stage(moment(from), moment(until), kind)
}
