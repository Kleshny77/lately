package test.lately.weightfixture;

import android.app.Activity;
import android.health.connect.HealthConnectException;
import android.health.connect.HealthConnectManager;
import android.health.connect.RecordIdFilter;
import android.health.connect.datatypes.Metadata;
import android.health.connect.datatypes.WeightRecord;
import android.health.connect.datatypes.units.Mass;
import android.os.Bundle;
import android.os.OutcomeReceiver;
import android.util.Log;
import java.time.DayOfWeek;
import java.time.Instant;
import java.time.LocalDate;
import java.time.ZoneId;
import java.time.temporal.ChronoUnit;
import java.time.temporal.TemporalAdjusters;
import java.util.ArrayList;
import java.util.List;

public final class WeightFixtureActivity extends Activity {
    private static final String LOG = "LatelyWeightFixture";
    private static final String OLDER = "older";
    private static final String BOUNDARY = "boundary";
    private static final String MORNING = "morning";
    private static final String EVENING = "evening";
    private static final String FUTURE = "future";

    @Override
    protected void onCreate(Bundle state) {
        super.onCreate(state);
        String phase = getIntent().getStringExtra("phase");
        String run = getIntent().getStringExtra("run");
        if (phase == null || run == null || !run.matches("[a-f0-9]{12}")) {
            finish();
            return;
        }

        try {
            HealthConnectManager health = getSystemService(HealthConnectManager.class);
            ZoneId zone = ZoneId.systemDefault();
            LocalDate previousMonday = LocalDate.now(zone)
                    .with(TemporalAdjusters.previousOrSame(DayOfWeek.MONDAY)).minusWeeks(1);
            Instant start = previousMonday.atStartOfDay(zone).toInstant();
            Instant morning = previousMonday.plusDays(1).atTime(8, 5, 6).atZone(zone).toInstant();
            Instant evening = previousMonday.plusDays(1).atTime(20, 32, 18).atZone(zone).toInstant();

            switch (phase) {
                case "past" -> health.insertRecords(List.of(
                        weight("ancient", Instant.now().minus(45, ChronoUnit.DAYS), 68.5, 1),
                        weight(OLDER, start.minusSeconds(1), 69.25, 1)), getMainExecutor(), callback(run));
                case "seed" -> health.insertRecords(List.of(
                        weight(BOUNDARY, start, 70.125, 1), weight(MORNING, morning, 71.375, 1),
                        weight(EVENING, evening, 72.625, 1),
                        weight(FUTURE, Instant.now().plusSeconds(3600), 99, 1)), getMainExecutor(), callback(run));
                case "correct" -> health.insertRecords(List.of(
                        weight(EVENING, evening, 73.875, 2)), getMainExecutor(), callback(run));
                case "delete" -> remove(health, run, EVENING);
                case "clear-window" -> remove(health, run, BOUNDARY, MORNING, FUTURE);
                case "cutoff" -> remove(health, run, OLDER);
                default -> report(run, "unknown phase");
            }
        } catch (RuntimeException error) {
            report(run, error.toString());
        }
    }

    private void remove(HealthConnectManager health, String run, String... ids) {
        List<RecordIdFilter> filters = new ArrayList<>();
        for (String id : ids) {
            filters.add(RecordIdFilter.fromClientRecordId(WeightRecord.class, id));
        }
        health.deleteRecords(filters, getMainExecutor(), callback(run));
    }

    private static WeightRecord weight(String id, Instant time, double kilograms, long version) {
        Metadata metadata = new Metadata.Builder()
                .setRecordingMethod(Metadata.RECORDING_METHOD_MANUAL_ENTRY)
                .setClientRecordId(id).setClientRecordVersion(version).build();
        return new WeightRecord.Builder(metadata, time, Mass.fromGrams(kilograms * 1000)).build();
    }

    private <T> OutcomeReceiver<T, HealthConnectException> callback(String run) {
        return new OutcomeReceiver<>() {
            @Override
            public void onResult(T result) {
                report(run, "OK");
            }

            @Override
            public void onError(HealthConnectException error) {
                report(run, error.toString());
            }
        };
    }

    private void report(String run, String result) {
        finish();
        Log.i(LOG, run + " " + result);
    }
}
