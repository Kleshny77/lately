package test.lately.sleepfixture;

import android.app.Activity;
import android.health.connect.HealthConnectException;
import android.health.connect.HealthConnectManager;
import android.health.connect.InsertRecordsResponse;
import android.health.connect.ReadRecordsRequestUsingFilters;
import android.health.connect.ReadRecordsResponse;
import android.health.connect.TimeInstantRangeFilter;
import android.health.connect.datatypes.DataOrigin;
import android.health.connect.datatypes.Metadata;
import android.health.connect.datatypes.SleepSessionRecord;
import android.os.Bundle;
import android.os.OutcomeReceiver;
import android.util.Log;
import java.time.Instant;
import java.time.LocalDate;
import java.time.ZoneId;
import java.util.ArrayList;
import java.util.List;
import java.util.Objects;


public final class SleepFixtureActivity extends Activity {
    private static final String LOG = "LatelySleepFixture";
    private static final ZoneId ACCOUNT_ZONE = ZoneId.of("Europe/Moscow");

    @Override
    protected void onCreate(Bundle state) {
        super.onCreate(state);
        String run = getIntent().getStringExtra("run");
        String phase = getIntent().getStringExtra("phase");
        if (run == null || !run.matches("[a-f0-9]{12}")) {
            finish();
            return;
        }
        Log.i(LOG, run + " START " + phase);
        try {
            LocalDate date = LocalDate.parse(getIntent().getStringExtra("date"));
            LocalDate today = LocalDate.now(ACCOUNT_ZONE);
            if (!date.isBefore(today)) throw new IllegalArgumentException("Expected a past date");
            HealthConnectManager health = getSystemService(HealthConnectManager.class);
            if ("partial".equals(phase)) {
                if (date.isBefore(today.minusDays(32)) || date.isAfter(today.minusDays(28))) {
                    throw new IllegalArgumentException("Expected the historical grant window");
                }
                Instant first = Instant.parse(Objects.requireNonNull(getIntent().getStringExtra("earlier")));
                Instant firstEnd = Instant.parse(Objects.requireNonNull(getIntent().getStringExtra("earlier_end")));
                Instant second = Instant.parse(Objects.requireNonNull(getIntent().getStringExtra("later")));
                Instant secondEnd = Instant.parse(Objects.requireNonNull(getIntent().getStringExtra("later_end")));
                Instant windowStart = date.minusDays(1).atTime(12, 0).atZone(ACCOUNT_ZONE).toInstant();
                Instant windowEnd = date.atTime(12, 0).atZone(ACCOUNT_ZONE).toInstant();
                if (first.isBefore(windowStart) || firstEnd.isBefore(first.plusSeconds(7200)) ||
                        !firstEnd.isBefore(second) || secondEnd.isBefore(second.plusSeconds(7200)) ||
                        !secondEnd.isBefore(windowEnd)) {
                    throw new IllegalArgumentException("Expected separated records of at least two hours");
                }
                insert(health, run, List.of(
                        sleep("synthetic-before-grant-cutoff", first, firstEnd, 1),
                        sleep("synthetic-after-grant-cutoff", second, secondEnd, 1)),
                        true, windowStart, windowEnd);
                return;
            }
            if (date.isBefore(today.minusDays(4))) throw new IllegalArgumentException("Expected a recent date");
            if ("nap".equals(phase)) {
                Instant start = date.minusDays(1).atTime(15, 0).atZone(ACCOUNT_ZONE).toInstant();
                insert(health, run, List.of(sleep("synthetic-daytime-nap", start, start.plusSeconds(1200), 1)),
                        false, null, null);
                return;
            }
            if (!("confirm".equals(phase) || "correct".equals(phase))) {
                throw new IllegalArgumentException("Unknown phase");
            }
            boolean first = "confirm".equals(phase);
            Instant start = date.atTime(first ? 0 : 1, first ? 45 : 15).atZone(ACCOUNT_ZONE).toInstant();
            Instant end = date.atTime(8, 0).atZone(ACCOUNT_ZONE).toInstant();
            insert(health, run, List.of(sleep("synthetic-main-night-" + date, start, end, first ? 1 : 2)),
                    false, null, null);
        } catch (RuntimeException | LinkageError error) {
            reportError(run, error);
        }
    }

    private static SleepSessionRecord sleep(String id, Instant start, Instant end, int version) {
        Metadata metadata = new Metadata.Builder()
                .setRecordingMethod(Metadata.RECORDING_METHOD_MANUAL_ENTRY)
                .setClientRecordId(id).setClientRecordVersion(version).build();
        return new SleepSessionRecord.Builder(metadata, start, end)
                .setStartZoneOffset(ACCOUNT_ZONE.getRules().getOffset(start))
                .setEndZoneOffset(ACCOUNT_ZONE.getRules().getOffset(end))
                .setStages(List.of(new SleepSessionRecord.Stage(start, end,
                        SleepSessionRecord.StageType.STAGE_TYPE_SLEEPING)))
                .build();
    }

    private void insert(HealthConnectManager health, String run, List<SleepSessionRecord> records,
                        boolean verifyOwnRecords, Instant windowStart, Instant windowEnd) {
        Log.i(LOG, run + " INSERT " + records.size());
        health.insertRecords(new ArrayList<>(records), getMainExecutor(),
                new OutcomeReceiver<InsertRecordsResponse, HealthConnectException>() {
            @Override
            public void onResult(InsertRecordsResponse response) {
                try {
                    if (response.getRecords().size() != records.size()) {
                        report(run, "Unexpected insert count");
                    } else if (verifyOwnRecords) {
                        verifyPair(health, run, records, windowStart, windowEnd);
                    } else {
                        report(run, "OK");
                    }
                } catch (RuntimeException | LinkageError error) {
                    reportError(run, error);
                }
            }

            @Override
            public void onError(HealthConnectException error) {
                reportError(run, error);
            }
        });
    }

    private void verifyPair(HealthConnectManager health, String run, List<SleepSessionRecord> records,
                            Instant windowStart, Instant windowEnd) {
        var request = new ReadRecordsRequestUsingFilters.Builder<>(SleepSessionRecord.class)
                .addDataOrigins(new DataOrigin.Builder().setPackageName(getPackageName()).build())
                .setTimeRangeFilter(new TimeInstantRangeFilter.Builder()
                        .setStartTime(windowStart).setEndTime(windowEnd).build())
                .build();
        Log.i(LOG, run + " READ_OWN");
        health.readRecords(request, getMainExecutor(),
                new OutcomeReceiver<ReadRecordsResponse<SleepSessionRecord>, HealthConnectException>() {
            @Override
            public void onResult(ReadRecordsResponse<SleepSessionRecord> response) {
                try {
                    List<Instant> actual = sortedStarts(response.getRecords());
                    List<Instant> expected = sortedStarts(records);
                    report(run, actual.equals(expected) ? "OK " + actual : "Unexpected own-record read " + actual);
                } catch (RuntimeException | LinkageError error) {
                    reportError(run, error);
                }
            }

            @Override
            public void onError(HealthConnectException error) {
                reportError(run, error);
            }
        });
    }

    private static List<Instant> sortedStarts(List<SleepSessionRecord> records) {
        List<Instant> starts = new ArrayList<>();
        for (SleepSessionRecord record : records) starts.add(record.getStartTime());
        starts.sort(Instant::compareTo);
        return starts;
    }

    private void reportError(String run, Throwable error) {
        Log.e(LOG, run + " ERROR", error);
        report(run, error.toString());
    }

    private void report(String run, String result) {
        Log.i(LOG, run + " RESULT " + result);
        finish();
    }
}
